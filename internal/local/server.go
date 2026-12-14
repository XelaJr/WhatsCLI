// Package local multiplexes commands onto an explicitly shared WhatsApp
// connection. No TCP, HTTP, pairing secrets or profile-management operations.
package local

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

var (
	ErrSocket   = errors.New("no se pudo abrir el canal privado de WhatsCLI")
	ErrClosed   = errors.New("la sesión compartida ha terminado, vuelve a abrir el cliente")
	ErrLongPath = errors.New("ruta demasiado larga para el socket local, elige un directorio de sesión más corto")
)

const (
	version        = 1
	requestLimit   = 128 << 10
	requestTimeout = 45 * time.Second
)

type request struct {
	Version    int
	Generation string
	Method     string
	ID         string
	Chats      model.ChatQuery
	Messages   model.MessageQuery
	Send       model.SendRequest
	Deadline   int64
}

type response struct {
	Code       string          `json:",omitempty"`
	Generation string          `json:",omitempty"`
	Write      bool            `json:",omitempty"`
	Status     *model.Status   `json:",omitempty"`
	Chat       *model.Chat     `json:",omitempty"`
	Chats      *model.Chats    `json:",omitempty"`
	Messages   *model.Messages `json:",omitempty"`
	Message    *model.Message  `json:",omitempty"`
}

type Server struct {
	api        model.Access
	write      bool
	generation string
	listener   net.Listener
	cancel     context.CancelFunc
	wg         sync.WaitGroup
}

// Listen requires the caller to hold the profile lock.
func Listen(ctx context.Context, path string, api model.Access, write bool) (*Server, error) {
	ln, err := listen(path)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	var id [16]byte
	rand.Read(id[:])
	s := &Server{api: api, write: write, generation: hex.EncodeToString(id[:]), listener: ln, cancel: cancel}
	s.wg.Go(func() {
		slots := make(chan struct{}, 32)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if !sameUser(conn, true) {
				conn.Close()
				continue
			}
			select {
			case slots <- struct{}{}:
				s.wg.Go(func() {
					defer func() { <-slots }()
					defer conn.Close()
					s.handle(ctx, conn)
				})
			default:
				conn.Close()
			}
		}
	})
	return s, nil
}

func (s *Server) Close() {
	s.cancel()
	s.listener.Close()
	s.wg.Wait()
}

func (s *Server) handle(parent context.Context, conn net.Conn) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(parent, func() { conn.Close() })
	defer stop()
	conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	dec := json.NewDecoder(io.LimitReader(conn, requestLimit))
	dec.DisallowUnknownFields()
	out := json.NewEncoder(conn)
	var r request
	if err := dec.Decode(&r); err != nil || r.Version != version {
		_ = out.Encode(response{Code: "invalid_input"})
		return
	}
	conn.SetReadDeadline(time.Time{})
	conn.SetWriteDeadline(time.Now().Add(requestTimeout + 5*time.Second))
	if r.Method == "hello" {
		_ = out.Encode(response{Generation: s.generation, Write: s.write})
		return
	}
	if r.Generation != s.generation {
		_ = out.Encode(response{Code: "closed"})
		return
	}
	// The protocol has one request per connection. A disconnect cancels
	// work, including long-lived subscriptions and queued sends.
	if r.Method == "subscribe" || r.Method == "send" {
		go func() {
			var buf [1]byte
			_, _ = conn.Read(buf[:])
			cancel()
		}()
	}
	if r.Method == "subscribe" {
		events := s.api.Subscribe(ctx)
		for {
			conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
			if out.Encode(response{}) != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case _, ok := <-events:
				if !ok {
					return
				}
			}
		}
	}
	deadline := time.Now().Add(requestTimeout)
	if r.Deadline > 0 && time.UnixMilli(r.Deadline).Before(deadline) {
		deadline = time.UnixMilli(r.Deadline)
	}
	op, done := context.WithDeadline(ctx, deadline)
	defer done()
	result, err := s.dispatch(op, r)
	if err != nil {
		result = response{Code: model.Code(err)}
	}
	_ = out.Encode(result)
}

func (s *Server) dispatch(ctx context.Context, r request) (response, error) {
	switch r.Method {
	case "status":
		st, err := s.api.Status(ctx)
		st.QR = ""
		return response{Status: &st}, err
	case "chat":
		c, err := s.api.Chat(ctx, r.ID)
		return response{Chat: &c}, err
	case "chats":
		items, err := s.api.Chats(ctx, r.Chats)
		return response{Chats: &items}, err
	case "messages":
		items, err := s.api.Messages(ctx, r.Messages)
		return response{Messages: &items}, err
	case "send":
		if !s.write {
			return response{}, model.ErrForbidden
		}
		m, err := s.api.Send(ctx, r.Send)
		return response{Message: &m}, err
	case "mark_read":
		if !s.write {
			return response{}, model.ErrForbidden
		}
		return response{}, s.api.MarkRead(ctx, r.ID)
	default:
		return response{}, model.ErrInvalid
	}
}
