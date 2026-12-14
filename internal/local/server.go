// Package local multiplexes commands onto an explicitly shared WhatsApp
// connection. No TCP, HTTP, pairing secrets or profile-management operations.
package local

import (
	"bufio"
	"bytes"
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
	idleTimeout    = 30 * time.Second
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
	Demo       bool            `json:",omitempty"`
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
		slots := make(chan struct{}, 64)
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

func readBoundedLine(br *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(buf)+len(frag) > limit {
			return nil, io.ErrShortBuffer
		}
		if err == nil {
			if len(buf) == 0 {
				return frag, nil
			}
			return append(buf, frag...), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			buf = append(buf, frag...)
			continue
		}
		if len(buf) > 0 || len(frag) > 0 {
			buf = append(buf, frag...)
			if errors.Is(err, io.EOF) {
				return buf, nil
			}
		}
		return nil, err
	}
}

func (s *Server) handle(parent context.Context, conn net.Conn) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(parent, func() { conn.Close() })
	defer stop()

	br := bufio.NewReaderSize(conn, 8192)
	bw := bufio.NewWriterSize(conn, 16384)
	out := json.NewEncoder(bw)
	writeResp := func(resp response) bool {
		if out.Encode(resp) != nil || bw.Flush() != nil {
			return false
		}
		return true
	}

	first := true
	for {
		if first {
			conn.SetReadDeadline(time.Now().Add(4 * time.Second))
		} else {
			conn.SetReadDeadline(time.Now().Add(idleTimeout))
		}
		line, err := readBoundedLine(br, requestLimit)
		if err != nil {
			if first && !errors.Is(err, io.EOF) {
				conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
				_ = writeResp(response{Code: "invalid_input"})
			}
			return
		}
		first = false
		var r request
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&r); err != nil || r.Version != version {
			conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_ = writeResp(response{Code: "invalid_input"})
			return
		}
		conn.SetReadDeadline(time.Time{})
		conn.SetWriteDeadline(time.Now().Add(requestTimeout + 5*time.Second))
		if r.Method == "hello" {
			op, done := context.WithTimeout(ctx, 4*time.Second)
			st, err := s.api.Status(op)
			done()
			if err != nil {
				if !writeResp(response{Code: model.Code(err)}) {
					return
				}
				continue
			}
			if !writeResp(response{Generation: s.generation, Write: s.write, Demo: st.Demo}) {
				return
			}
			continue
		}
		if r.Generation != s.generation {
			_ = writeResp(response{Code: "closed"})
			return
		}
		// Long-lived subscriptions and sends run one-per-connection so a
		// client disconnect immediately cancels in-flight work.
		if r.Method == "subscribe" || r.Method == "send" {
			go func() {
				_, _ = br.ReadByte()
				cancel()
			}()
		}
		if r.Method == "subscribe" {
			events := s.api.Subscribe(ctx)
			for {
				conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
				if !writeResp(response{}) {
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
		result, err := s.dispatch(op, r)
		done()
		if err != nil {
			result = response{Code: model.Code(err)}
		}
		if !writeResp(result) {
			return
		}
		if r.Method == "send" {
			return
		}
	}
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
