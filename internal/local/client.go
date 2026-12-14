package local

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

// Each client pins a generation. A running agent cannot accidentally keep
// reading from a new account if another process replaces the socket.
type Client struct {
	path       string
	generation string
	Writable   bool
}

var _ model.Access = (*Client)(nil)

func Connect(ctx context.Context, path string) (*Client, error) {
	c := &Client{path: path}
	resp, err := c.call(ctx, request{Method: "hello"})
	if err != nil {
		return nil, err
	}
	if len(resp.Generation) != 32 {
		return nil, ErrSocket
	}
	c.generation = resp.Generation
	c.Writable = resp.Write
	return c, nil
}

func (c *Client) dial(ctx context.Context) (*net.UnixConn, error) {
	if validSocket(c.path) != nil {
		return nil, ErrSocket
	}
	dialer := net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", c.path)
	if err != nil {
		return nil, ErrClosed
	}
	unixConn := conn.(*net.UnixConn)
	if !sameUser(unixConn) {
		conn.Close()
		return nil, ErrSocket
	}
	return unixConn, nil
}

func (c *Client) call(ctx context.Context, r request) (response, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout+time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return response{}, err
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return response{}, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	r.Version = version
	r.Generation = c.generation
	r.Deadline = deadline.UnixMilli()
	var out response
	err = json.NewEncoder(conn).Encode(r)
	if err == nil {
		err = json.NewDecoder(io.LimitReader(conn, 32<<20)).Decode(&out)
	}
	if err != nil {
		if r.Method == "send" {
			return response{}, model.ErrUnknown
		}
		if ctx.Err() != nil {
			return response{}, ctx.Err()
		}
		return response{}, ErrClosed
	}
	if out.Code == "closed" {
		return response{}, ErrClosed
	}
	if out.Code != "" {
		return response{}, model.FromCode(out.Code)
	}
	return out, nil
}

func value[T any](out *T, err error) (T, error) {
	var zero T
	if err != nil {
		return zero, err
	}
	if out == nil {
		return zero, ErrSocket
	}
	return *out, nil
}

func (c *Client) Status(ctx context.Context) (model.Status, error) {
	r, err := c.call(ctx, request{Method: "status"})
	return value(r.Status, err)
}
func (c *Client) Chat(ctx context.Context, id string) (model.Chat, error) {
	r, err := c.call(ctx, request{Method: "chat", ID: id})
	return value(r.Chat, err)
}
func (c *Client) Chats(ctx context.Context, q model.ChatQuery) (model.Chats, error) {
	r, err := c.call(ctx, request{Method: "chats", Chats: q})
	return value(r.Chats, err)
}
func (c *Client) Messages(ctx context.Context, q model.MessageQuery) (model.Messages, error) {
	r, err := c.call(ctx, request{Method: "messages", Messages: q})
	return value(r.Messages, err)
}
func (c *Client) MarkRead(ctx context.Context, id string) error {
	_, err := c.call(ctx, request{Method: "mark_read", ID: id})
	return err
}
func (c *Client) Send(ctx context.Context, q model.SendRequest) (model.Message, error) {
	r, err := c.call(ctx, request{Method: "send", Send: q})
	return value(r.Message, err)
}

func (c *Client) Subscribe(ctx context.Context) <-chan struct{} {
	ch := make(chan struct{}, 1)
	go func() {
		defer close(ch)
		conn, err := c.dial(ctx)
		if err != nil {
			return
		}
		defer conn.Close()
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		defer stop()
		if json.NewEncoder(conn).Encode(request{Method: "subscribe", Version: version, Generation: c.generation}) != nil {
			return
		}
		dec := json.NewDecoder(conn)
		for {
			var resp response
			if dec.Decode(&resp) != nil || resp.Code != "" {
				return
			}
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}()
	return ch
}
