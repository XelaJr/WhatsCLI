package service

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

func asciiDigits(s string, minLen, maxLen int) bool {
	if len(s) < minLen || len(s) > maxLen {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func ValidChatID(id string) bool {
	at := strings.IndexByte(id, '@')
	if at <= 0 || at+1 >= len(id) {
		return false
	}
	user, server := id[:at], id[at+1:]
	switch server {
	case "s.whatsapp.net", "lid":
		return user[0] >= '1' && user[0] <= '9' && asciiDigits(user, 1, 20)
	case "g.us":
		a, b, compound := strings.Cut(user, "-")
		return asciiDigits(a, 1, 20) && (!compound || asciiDigits(b, 1, 20))
	default:
		return false
	}
}

func validKey(key string) bool {
	if len(key) == 0 || len(key) > 128 {
		return false
	}
	for i := range len(key) {
		c := key[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == ':' || c == '-') {
			return false
		}
	}
	return true
}

func ValidateSend(r model.SendRequest) error {
	return validateSend(r, false)
}

func validateSend(r model.SendRequest, photo bool) error {
	if !ValidChatID(r.ChatID) || (r.Key != "" && !validKey(r.Key)) || len(r.ReplyTo) > 256 ||
		len(r.Text) > model.MaxTextBytes || !utf8.ValidString(r.Text) || (!photo && strings.TrimSpace(r.Text) == "") {
		return model.ErrInvalid
	}
	for i := 0; i < len(r.Text); {
		b := r.Text[i]
		if b < utf8.RuneSelf {
			if (b < ' ' && b != '\n' && b != '\t') || b == 0x7f {
				return model.ErrInvalid
			}
			i++
			continue
		}
		c, sz := utf8.DecodeRuneInString(r.Text[i:])
		if unicode.IsControl(c) || unicode.Is(unicode.Bidi_Control, c) {
			return model.ErrInvalid
		}
		i += sz
	}
	for i := range len(r.ReplyTo) {
		if r.ReplyTo[i] < '!' || r.ReplyTo[i] > '~' {
			return model.ErrInvalid
		}
	}
	return nil
}

func (s *Service) Send(ctx context.Context, r model.SendRequest) (model.Message, error) {
	return s.send(ctx, r, nil)
}

func (s *Service) send(ctx context.Context, r model.SendRequest, data []byte) (model.Message, error) {
	if err := validateSend(r, data != nil); err != nil {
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
	var photos imageTransport
	var upload model.ImageUpload
	if data != nil {
		var ok bool
		if photos, ok = s.transport.(imageTransport); !ok {
			return model.Message{}, model.ErrForbidden
		}
		if upload, err = prepareUpload(&m, data); err != nil {
			return model.Message{}, err
		}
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

	var timestamp int64
	var sendErr error
	if photos != nil {
		timestamp, sendErr = s.dispatchImage(ctx, photos, m, reply, ttl, upload)
		m.Media = nil
	} else {
		sendCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
		timestamp, sendErr = s.transport.Send(sendCtx, m, reply, ttl)
		cancel()
	}
	// Network failure may mean an acknowledgement was lost. Never retry
	// blindly. Commit the final state even if the request context expired.
	commitCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer done()
	if sendErr != nil {
		m.Status = "unknown"
		outcome := model.ErrUnknown
		for _, rejection := range []error{model.ErrNotFound, model.ErrForbidden, model.ErrInvalid, model.ErrOffline, model.ErrSyncing, model.ErrUpload} {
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
