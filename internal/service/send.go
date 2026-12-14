package service

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

var (
	chatPattern = regexp.MustCompile(`^([1-9][0-9]{0,19}@(s\.whatsapp\.net|lid)|[0-9]{1,20}(-[0-9]{1,20})?@g\.us)$`)
	keyPattern  = regexp.MustCompile(`^[a-zA-Z0-9._:-]{1,128}$`)
)

func ValidChatID(id string) bool { return chatPattern.MatchString(id) }

func ValidateSend(r model.SendRequest) error {
	if !ValidChatID(r.ChatID) || (r.Key != "" && !keyPattern.MatchString(r.Key)) || len(r.ReplyTo) > 256 ||
		len(r.Text) > model.MaxTextBytes || !utf8.ValidString(r.Text) || strings.TrimSpace(r.Text) == "" {
		return model.ErrInvalid
	}
	for _, c := range r.Text {
		if (unicode.IsControl(c) && c != '\n' && c != '\t') || unicode.Is(unicode.Bidi_Control, c) {
			return model.ErrInvalid
		}
	}
	for _, c := range r.ReplyTo {
		if c < '!' || c > '~' {
			return model.ErrInvalid
		}
	}
	return nil
}

func (s *Service) Send(ctx context.Context, r model.SendRequest) (model.Message, error) {
	if err := ValidateSend(r); err != nil {
		return model.Message{}, err
	}
	// The transport is serial. Do not reserve a message for a request that
	// was canceled while waiting for the previous network operation.
	select {
	case s.sendSlot <- struct{}{}:
		defer func() { <-s.sendSlot }()
	case <-ctx.Done():
		return model.Message{}, ctx.Err()
	}
	chat, err := s.Chat(ctx, r.ChatID)
	if err != nil {
		return model.Message{}, err
	}
	if chat.ID != r.ChatID {
		return model.Message{}, model.ErrNotFound
	}
	st, err := s.Status(ctx)
	if err != nil {
		return model.Message{}, err
	}
	if !st.Online || s.transport == nil {
		return model.Message{}, model.ErrOffline
	}
	if !st.Synced {
		return model.Message{}, model.ErrSyncing
	}
	var reply *model.Message
	if r.ReplyTo != "" {
		m, err := s.index.Message(ctx, chat.ID, r.ReplyTo)
		if err != nil {
			return model.Message{}, err
		}
		if m.ChatID != chat.ID || m.Kind == "deleted" || (m.ExpiresAt > 0 && m.ExpiresAt <= time.Now().Unix()) {
			return model.Message{}, model.ErrNotFound
		}
		reply = &m
	}
	m := model.Message{
		ID: s.transport.NewMessageID(), ChatID: chat.ID, Text: r.Text,
		FromMe: true, Timestamp: time.Now().Unix(), Kind: "text", Status: "pending", ReplyTo: r.ReplyTo,
	}
	if chat.Expiration != nil && *chat.Expiration > 0 {
		m.ExpiresAt = m.Timestamp + int64(*chat.Expiration)
	}
	m, created, err := s.index.Reserve(ctx, r.Key, m)
	if err != nil {
		return model.Message{}, err
	}
	if !created {
		switch m.Status {
		case "sent", "delivered", "read":
			return m, nil
		case "failed":
			return m, model.ErrRejected
		default:
			return m, model.ErrUnknown
		}
	}
	var ttl uint32
	if m.ExpiresAt > m.Timestamp {
		ttl = uint32(m.ExpiresAt - m.Timestamp)
		signal(s.expiry)
	}
	s.notify()

	sendCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	timestamp, sendErr := s.transport.Send(sendCtx, m, reply, ttl)
	cancel()
	// Network failure may mean an acknowledgement was lost. Never retry
	// blindly. Commit the final state even if the request context expired.
	commitCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer done()
	if sendErr != nil {
		m.Status = "unknown"
		outcome := model.ErrUnknown
		for _, rejection := range []error{model.ErrNotFound, model.ErrForbidden, model.ErrInvalid, model.ErrOffline, model.ErrSyncing} {
			if errors.Is(sendErr, rejection) {
				m.Status = "failed"
				outcome = rejection
				break
			}
		}
		_ = s.Apply(commitCtx, model.Batch{Receipts: []model.Receipt{{ChatID: m.ChatID, IDs: []string{m.ID}, Status: m.Status}}})
		return m, outcome
	}
	m.Status = "sent"
	if timestamp > 0 {
		m.Timestamp = timestamp
	}
	if err = s.Apply(commitCtx, model.Batch{Messages: []model.Message{m}}); err != nil {
		return m, model.ErrUnknown
	}
	return m, nil
}
