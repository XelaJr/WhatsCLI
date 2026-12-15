// Package service coordinates a single WhatsApp connection. All user surfaces
// go through these checks, including the optional local socket and MCP.
package service

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

type Index interface {
	model.Reader
	Chat(context.Context, string) (model.Chat, error)
	Message(context.Context, string, string) (model.Message, error)
	Media(context.Context, model.Message) (model.Media, error)
	RestoreMedia(context.Context, []model.Message) error
	Apply(context.Context, model.Batch) error
	Reserve(context.Context, string, model.Message) (model.Message, bool, error)
	MarkRead(context.Context, string) error
	PurgeExpired(context.Context) (int64, error)
	NextExpiry(context.Context) (int64, error)
}

type Transport interface {
	NewMessageID() string
	Send(ctx context.Context, m model.Message, quoted *model.Message, expiration uint32) (int64, error)
}

type Service struct {
	index     Index
	transport Transport
	mu        sync.Mutex
	state     model.Status
	cur       atomic.Pointer[model.Status]
	subs      map[chan struct{}]struct{}
	expiry    chan struct{}
	sendSlot  chan struct{}
}

var _ model.Access = (*Service)(nil)
var _ model.Sink = (*Service)(nil)

func New(index Index) *Service {
	initial := model.Status{State: "offline"}
	s := &Service{
		index:    index,
		state:    initial,
		subs:     make(map[chan struct{}]struct{}),
		expiry:   make(chan struct{}, 1),
		sendSlot: make(chan struct{}, 1),
	}
	s.cur.Store(&initial)
	return s
}

// Attach must be called before starting the connection or serving requests.
func (s *Service) Attach(t Transport, initial model.Status) {
	s.transport = t
	s.SetStatus(initial)
}

func (s *Service) Status(ctx context.Context) (model.Status, error) {
	return *s.cur.Load(), ctx.Err()
}

func (s *Service) SetStatus(st model.Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Revocation is terminal for this instance. A late event must not
	// re-expose the cache after a logout.
	if s.state.State == "logged_out" || st == s.state {
		return
	}
	if st.State != "pairing" || st.Linked {
		st.QR = ""
	}
	s.state = st
	snap := st
	s.cur.Store(&snap)
	s.notifyLocked()
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
func (s *Service) notifyLocked() {
	for ch := range s.subs {
		signal(ch)
	}
}
func (s *Service) notify() {
	s.mu.Lock()
	s.notifyLocked()
	s.mu.Unlock()
}

func (s *Service) Subscribe(ctx context.Context) <-chan struct{} {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	context.AfterFunc(ctx, func() {
		s.mu.Lock()
		delete(s.subs, ch)
		close(ch)
		s.mu.Unlock()
	})
	return ch
}

func (s *Service) Apply(ctx context.Context, b model.Batch) error {
	if st, _ := s.Status(ctx); st.State == "logged_out" {
		return model.ErrUnlinked
	}
	if err := s.index.Apply(ctx, b); err != nil {
		return err
	}
	if len(b.Messages) > 0 {
		signal(s.expiry)
	}
	s.notify()
	return nil
}

// RunExpiry schedules the next real expiry. An inbox without disappearing
// messages sleeps until a write introduces one. Queries also filter by time.
func (s *Service) RunExpiry(ctx context.Context) {
	for ctx.Err() == nil {
		next, err := s.index.NextExpiry(ctx)
		if next == 0 && err == nil {
			select {
			case <-ctx.Done():
				return
			case <-s.expiry:
				continue
			}
		}
		wait := time.Until(time.Unix(next, 0))
		if err != nil {
			wait = 30 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-s.expiry:
			continue
		case <-time.After(wait):
			rows, err := s.index.PurgeExpired(ctx)
			if err != nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(5 * time.Second):
				}
			} else if rows > 0 {
				s.notify()
			}
		}
	}
}

func (s *Service) requireLinked(ctx context.Context) error {
	st, err := s.Status(ctx)
	if err != nil {
		return err
	}
	if !st.Linked {
		return model.ErrUnlinked
	}
	return nil
}
func (s *Service) Chats(ctx context.Context, q model.ChatQuery) (model.Chats, error) {
	if err := s.requireLinked(ctx); err != nil {
		return model.Chats{}, err
	}
	page, err := s.index.Chats(ctx, q)
	if e := s.requireLinked(ctx); e != nil {
		return model.Chats{}, e
	}
	return page, err
}
func (s *Service) Chat(ctx context.Context, id string) (model.Chat, error) {
	if err := s.requireLinked(ctx); err != nil {
		return model.Chat{}, err
	}
	if !ValidChatID(id) {
		return model.Chat{}, model.ErrInvalid
	}
	c, err := s.index.Chat(ctx, id)
	if e := s.requireLinked(ctx); e != nil {
		return model.Chat{}, e
	}
	return c, err
}
func (s *Service) Messages(ctx context.Context, q model.MessageQuery) (model.Messages, error) {
	if err := s.requireLinked(ctx); err != nil {
		return model.Messages{}, err
	}
	if q.ChatID != "" && !ValidChatID(q.ChatID) {
		return model.Messages{}, model.ErrInvalid
	}
	if q.Query == "" && q.ChatID == "" {
		return model.Messages{}, model.ErrInvalid
	}
	page, err := s.index.Messages(ctx, q)
	if e := s.requireLinked(ctx); e != nil {
		return model.Messages{}, e
	}
	return page, err
}

func (s *Service) MarkRead(ctx context.Context, id string) error {
	c, err := s.Chat(ctx, id)
	if err != nil {
		return err
	}
	if c.Unread == 0 {
		return nil
	}
	if err = s.index.MarkRead(ctx, c.ID); err != nil {
		return err
	}
	s.notify()
	return nil
}

// WaitReady takes the fast path on a synchronized session. After subscribing
// it rechecks the state to avoid losing an event between the poll and wait.
func WaitReady(ctx context.Context, api model.API, synced bool) error {
	st, err := api.Status(ctx)
	if err != nil {
		return err
	}
	if st.Online && (!synced || st.Synced) {
		return nil
	}
	if st.State == "logged_out" || (!st.Linked && st.State == "offline") {
		return model.ErrUnlinked
	}
	if st.State == "error" || st.State == "offline" {
		return model.ErrOffline
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	updates := api.Subscribe(ctx)
	if updates == nil {
		return model.ErrOffline
	}
	for {
		st, err := api.Status(ctx)
		if err != nil {
			return err
		}
		if st.Online && (!synced || st.Synced) {
			return nil
		}
		if st.State == "logged_out" || (!st.Linked && st.State == "offline") {
			return model.ErrUnlinked
		}
		if st.State == "error" || st.State == "offline" {
			return model.ErrOffline
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case _, ok := <-updates:
			if !ok {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return model.ErrOffline
			}
		}
	}
}
