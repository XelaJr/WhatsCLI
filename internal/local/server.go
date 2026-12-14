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
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

var (
	ErrSocket   = errors.New("no se pudo abrir el socket privado de WhatsCLI")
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
	listener   *net.UnixListener
	cancel     context.CancelFunc
	wg         sync.WaitGroup
}

func sameUser(conn *net.UnixConn) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	var ok bool
	err = raw.Control(func(fd uintptr) {
		uid, e := peerUID(int(fd))
		ok = e == nil && int(uid) == os.Geteuid()
	})
	return err == nil && ok
}

func validSocket(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm()&0077 != 0 || int(fi.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return ErrSocket
	}
	return nil
}

// Listen requires that the caller owns the profile lock. A stale socket can
// then safely be removed. Never replace arbitrary files or symlinks.
func Listen(ctx context.Context, path string, api model.Access, write bool) (*Server, error) {
	if len(path) >= 104 {
		return nil, ErrLongPath
	}
	if err := validSocket(path); err == nil {
		if err = os.Remove(path); err != nil {
			return nil, ErrSocket
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, ErrSocket
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, ErrSocket
	}
	if os.Chmod(path, 0600) != nil {
		ln.Close()
		return nil, ErrSocket
	}
	ctx, cancel := context.WithCancel(ctx)
	var id [16]byte
	rand.Read(id[:])
	s := &Server{api: api, write: write, generation: hex.EncodeToString(id[:]), listener: ln, cancel: cancel}
	s.wg.Go(func() {
		slots := make(chan struct{}, 32)
		for {
			conn, err := ln.AcceptUnix()
			if err != nil {
				return
			}
			if !sameUser(conn) {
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

func (s *Server) handle(parent context.Context, conn *net.UnixConn) {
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
