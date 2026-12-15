package service

import (
	"context"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

type imageDownloader interface {
	DownloadImage(context.Context, []byte) ([]byte, error)
}

var _ model.ImageSource = (*Service)(nil)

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
	data, err := s.index.Media(ctx, m)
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
		return model.ImageData{Bytes: data.Thumbnail, Size: model.PreviewSize}, nil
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
	// Locks, revocation and expiry may have arrived during the network call.
	current, err := s.index.Message(ctx, m.ChatID, m.ID)
	if err != nil {
		return model.ImageData{}, err
	}
	if current.ChatID != m.ChatID || current.Kind != m.Kind || current.Timestamp != m.Timestamp ||
		current.SenderID != m.SenderID || current.FromMe != m.FromMe || current.ExpiresAt != m.ExpiresAt {
		return model.ImageData{}, model.ErrNotFound
	}
	if err := s.requireLinked(ctx); err != nil {
		return model.ImageData{}, err
	}
	return model.ImageData{Bytes: img, Size: model.FullSize}, nil
}
