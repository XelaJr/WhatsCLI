package service

import (
	"context"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

type previewDownloader interface {
	DownloadPreview(context.Context, []byte) ([]byte, error)
}

func (s *Service) Preview(ctx context.Context, m model.Message) ([]byte, error) {
	if !ValidChatID(m.ChatID) || m.ID == "" || (m.Kind != "image" && m.Kind != "sticker") {
		return nil, model.ErrInvalid
	}
	if err := s.requireLinked(ctx); err != nil {
		return nil, err
	}
	data, err := s.index.Media(ctx, m)
	if err != nil {
		return nil, err
	}
	st, err := s.Status(ctx)
	if err != nil {
		return nil, err
	}
	switch {
	case !st.Linked:
		return nil, model.ErrUnlinked
	case len(data.Thumbnail) > 0:
		return data.Thumbnail, nil
	case len(data.Download) == 0:
		return nil, model.ErrNotFound
	case !st.Online:
		return nil, model.ErrOffline
	case !st.Synced:
		return nil, model.ErrSyncing
	}
	source, ok := s.transport.(previewDownloader)
	if !ok {
		return nil, model.ErrNotFound
	}
	if m.ExpiresAt > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Unix(m.ExpiresAt, 0))
		defer cancel()
	}
	img, err := source.DownloadPreview(ctx, data.Download)
	if err != nil {
		return nil, err
	}
	// Locks, revocation and expiry may have arrived during the network call.
	current, err := s.index.Message(ctx, m.ChatID, m.ID)
	if err != nil {
		return nil, err
	}
	if current.ChatID != m.ChatID || current.Kind != m.Kind || current.Timestamp != m.Timestamp ||
		current.SenderID != m.SenderID || current.FromMe != m.FromMe {
		return nil, model.ErrNotFound
	}
	if err := s.requireLinked(ctx); err != nil {
		return nil, err
	}
	return img, nil
}
