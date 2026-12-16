package service

import (
	"context"
	"errors"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

type imageDownloader interface {
	DownloadImage(context.Context, []byte) ([]byte, error)
}

type mediaRequester interface {
	RequestMedia(context.Context, []model.Message) (map[string]*model.Media, error)
}

type mediaWarmer interface {
	WarmMedia(context.Context)
}

type batchMessageStore interface {
	MessagesByID(context.Context, string, []string) ([]model.Message, error)
}

type downloadOnlyMediaStore interface {
	MediaDownload(context.Context, model.Message) ([]byte, error)
}

var _ model.ImageSource = (*Service)(nil)
var _ model.MediaRecovery = (*Service)(nil)

// WarmMedia pre-warms the transport's media connection token when the session
// is linked, online, and synced. Only invoke when media viewing is enabled.
func (s *Service) WarmMedia(ctx context.Context) {
	st, err := s.Status(ctx)
	if err != nil || !st.Linked || !st.Online || !st.Synced || st.Demo {
		return
	}
	if warmer, ok := s.transport.(mediaWarmer); ok {
		warmer.WarmMedia(ctx)
	}
}

// RecoverMedia refreshes metadata for a small set of visible messages in
// one chat. Only the normal preview loader may then download an attachment.
func (s *Service) RecoverMedia(ctx context.Context, visible []model.Message) error {
	if len(visible) == 0 || len(visible) > model.MaxMediaRecovery || !ValidChatID(visible[0].ChatID) {
		return model.ErrInvalid
	}
	st, err := s.Status(ctx)
	switch {
	case err != nil:
		return err
	case !st.Linked:
		return model.ErrUnlinked
	case !st.Online || st.Demo:
		return model.ErrOffline
	case !st.Synced:
		return model.ErrSyncing
	}
	source, ok := s.transport.(mediaRequester)
	if !ok {
		return model.ErrNotFound
	}
	chat, err := s.Chat(ctx, visible[0].ChatID)
	if err != nil {
		return err
	}
	pending := make([]model.Message, 0, len(visible))
	for _, m := range visible {
		if !m.MissingImage() || m.ChatID != chat.ID || m.ID == "" {
			return model.ErrInvalid
		}
	}
	if bm, ok := s.index.(batchMessageStore); ok {
		ids := make([]string, len(visible))
		for i, m := range visible {
			ids[i] = m.ID
		}
		currents, err := bm.MessagesByID(ctx, chat.ID, ids)
		if err != nil {
			return err
		}
		byID := make(map[string]model.Message, len(currents))
		for _, current := range currents {
			byID[current.ID] = current
		}
		for _, m := range visible {
			current, ok := byID[m.ID]
			if !ok {
				continue
			}
			if current.MissingImage() && current.SameAttachment(m) {
				pending = append(pending, current)
			}
		}
	} else {
		for _, m := range visible {
			current, err := s.index.Message(ctx, m.ChatID, m.ID)
			if errors.Is(err, model.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if current.MissingImage() && current.SameAttachment(m) {
				pending = append(pending, current)
			}
		}
	}
	if len(pending) == 0 {
		return nil // already synchronized, changed or no longer in the index
	}
	if err := s.requireLinked(ctx); err != nil {
		return err
	}
	data, err := source.RequestMedia(ctx, pending)
	if err != nil {
		return err
	}
	if err := s.requireLinked(ctx); err != nil {
		return err
	}
	found := pending[:0]
	for _, m := range pending {
		if m.Media = data[m.ID]; m.Media != nil {
			found = append(found, m)
		}
	}
	if len(found) == 0 {
		return model.ErrNotFound
	}
	if err := s.index.RestoreMedia(ctx, found); err != nil {
		return err
	}
	s.notify()
	return nil
}

// LoadImage returns the actual size class so the terminal can reuse a file
// it already downloaded for a message that had no embedded thumbnail.
func (s *Service) LoadImage(ctx context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
	if size != model.PreviewSize && size != model.FullSize {
		return model.ImageData{}, model.ErrInvalid
	}
	if !ValidChatID(m.ChatID) || m.ID == "" || (m.Kind != "image" && m.Kind != "sticker") {
		return model.ImageData{}, model.ErrInvalid
	}
	if err := s.requireLinked(ctx); err != nil {
		return model.ImageData{}, err
	}
	var data model.Media
	var err error
	if size == model.FullSize {
		if dm, ok := s.index.(downloadOnlyMediaStore); ok {
			data.Download, err = dm.MediaDownload(ctx, m)
		} else {
			data, err = s.index.Media(ctx, m)
		}
	} else {
		data, err = s.index.Media(ctx, m)
	}
	if err != nil {
		return model.ImageData{}, err
	}
	st, err := s.Status(ctx)
	if err != nil {
		return model.ImageData{}, err
	}
	switch {
	case !st.Linked:
		return model.ImageData{}, model.ErrUnlinked
	case size == model.PreviewSize && len(data.Thumbnail) > 0:
		return model.ImageData{Bytes: data.Thumbnail, Size: model.PreviewSize, CanDownload: len(data.Download) > 0}, nil
	case len(data.Download) == 0:
		return model.ImageData{}, model.ErrNotFound
	case !st.Online:
		return model.ImageData{}, model.ErrOffline
	case !st.Synced:
		return model.ImageData{}, model.ErrSyncing
	}
	source, ok := s.transport.(imageDownloader)
	if !ok {
		return model.ImageData{}, model.ErrNotFound
	}
	if m.ExpiresAt > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Unix(m.ExpiresAt, 0))
		defer cancel()
	}
	img, err := source.DownloadImage(ctx, data.Download)
	if err != nil {
		return model.ImageData{}, err
	}
	if err := s.CheckImage(ctx, m); err != nil {
		return model.ImageData{}, err
	}
	return model.ImageData{Bytes: img, Size: model.FullSize}, nil
}

// CheckImage revalidates a downloaded or cached attachment before exposing
// its pixels. Locks, revocations and expiry may have arrived in the meantime.
func (s *Service) CheckImage(ctx context.Context, m model.Message) error {
	if !ValidChatID(m.ChatID) || m.ID == "" || (m.Kind != "image" && m.Kind != "sticker") {
		return model.ErrInvalid
	}
	if err := s.requireLinked(ctx); err != nil {
		return err
	}
	current, err := s.index.Message(ctx, m.ChatID, m.ID)
	if err != nil {
		return err
	}
	if !current.SameAttachment(m) {
		return model.ErrNotFound
	}
	return s.requireLinked(ctx)
}
