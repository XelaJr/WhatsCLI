package tui

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

type mediaKey struct{ chat, id string }

type mediaAttempt struct {
	until time.Time
	label string
	note  string
	noteW int
}

// Keep phone lookups independent of preview decoding. A slow or offline
// phone must not delay thumbnails, F4, or typing in the current chat.
type mediaRecovery struct {
	items  []model.Message
	after  <-chan time.Time
	done   <-chan error
	cancel context.CancelFunc
	recent map[mediaKey]mediaAttempt
}

func (r *mediaRecovery) stop() {
	if r.cancel != nil {
		r.cancel()
	}
	r.items, r.after, r.done, r.cancel = nil, nil, nil, nil
}

func (a *app) canRecoverMedia() bool {
	_, supported := a.api.(model.MediaRecovery)
	return supported && a.previews.source != nil && a.display.ShowMedia && !a.opts.ReadOnly &&
		a.interactive() && !a.status.Demo && a.status.Online && a.status.Synced &&
		a.chatActive() && !a.layout.tooSmall && a.layout.mainWidth > 0 && !a.history.loading
}

func (a *app) missingMediaNote(m model.Message, now time.Time) (string, int) {
	if _, ok := a.api.(model.MediaRecovery); !ok || !m.MissingImage() || a.status.Demo {
		return " · Solo texto", 13
	}
	if attempt := a.recovery.recent[mediaKey{m.ChatID, m.ID}]; now.Before(attempt.until) {
		return attempt.note, attempt.noteW
	}
	if !a.status.Online {
		return " · Sin conexión", 15
	}
	if !a.status.Synced {
		return " · Sincronizando…", 17
	}
	if !a.canRecoverMedia() {
		return " · Pendiente", 12
	}
	return " · Consultando móvil…", 21
}

// Only inspect the actual rows in the last chat frame. A date separator
// alone is not visibility. Several wrapped lines still identify one message.
func (a *app) visibleMissing(now time.Time) []model.Message {
	if !a.canRecoverMedia() {
		return nil
	}
	h := &a.history
	end := len(h.rows) - h.scroll
	var items []model.Message
	var last int32 = -1
	nowUnix := now.Unix()
	for i := end - 1; i >= max(0, end-a.layout.bodyRows); i-- {
		row := h.rows[i]
		if row.start < 0 || last == row.item {
			continue
		}
		last = row.item
		m := h.items[row.item]
		if m.ChatID != a.selected.ID || !m.MissingImage() || (m.ExpiresAt > 0 && m.ExpiresAt <= nowUnix) ||
			now.Before(a.recovery.recent[mediaKey{m.ChatID, m.ID}].until) {
			continue
		}
		items = append(items, m)
		if len(items) == model.MaxMediaRecovery {
			break
		}
	}
	return items
}

func (a *app) scheduleRecovery(now time.Time) {
	r := &a.recovery
	if !a.interactive() {
		r.recent = nil
	}
	items := a.visibleMissing(now)
	if len(items) == 0 {
		r.stop()
		return
	}
	if r.done != nil {
		// Once sent, keep a batch alive while it still covers visible
		// messages. Only visible attachments can enter the download queue.
		for _, m := range items {
			if slices.ContainsFunc(r.items, m.SameAttachment) {
				return
			}
		}
		r.stop()
	}
	if !slices.EqualFunc(items, r.items, model.Message.SameAttachment) {
		// Wait for scrolling or a quick change of selection to settle.
		r.items, r.after = items, time.After(350*time.Millisecond)
	}
}

func (a *app) startRecovery() {
	r := &a.recovery
	items := a.visibleMissing(time.Now())
	if len(items) == 0 || !slices.EqualFunc(items, r.items, model.Message.SameAttachment) {
		r.stop()
		return
	}
	source := a.api.(model.MediaRecovery)
	ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	done := make(chan error, 1)
	r.after, r.cancel, r.done = nil, cancel, done
	a.wg.Go(func() {
		defer cancel()
		done <- source.RecoverMedia(ctx, items)
	})
}

func (a *app) finishRecovery(err error) {
	r := &a.recovery
	// Remember unavailable replies across repaints and short round trips
	// between chats, without retaining captions or any image data.
	if r.recent == nil || len(r.recent) >= 256 {
		r.recent = make(map[mediaKey]mediaAttempt)
	}
	attempt := mediaAttempt{until: time.Now().Add(2 * time.Minute), label: "Sin copia", note: " · Sin copia", noteW: 12}
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		attempt.label = "Móvil sin respuesta"
		attempt.note = " · Móvil sin respuesta"
		attempt.noteW = 22
	}
	for _, m := range r.items {
		r.recent[mediaKey{m.ChatID, m.ID}] = attempt
	}
	r.stop()
	a.want |= messages
}
