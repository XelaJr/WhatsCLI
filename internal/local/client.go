package local

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"sync/atomic"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

type pooledConn struct {
	conn net.Conn
	br   *bufio.Reader
	bw   *bufio.Writer
}

func newPooledConn(conn net.Conn) *pooledConn {
	return &pooledConn{
		conn: conn,
		br:   bufio.NewReaderSize(conn, 16384),
		bw:   bufio.NewWriterSize(conn, 4096),
	}
}

// Each client pins a generation. A running agent cannot accidentally keep
// reading from a new account if another process replaces the server.
type Client struct {
	path       string
	generation string
	Writable   bool
	Demo       bool
	pool       chan *pooledConn
	closed     atomic.Bool
}

var _ model.Access = (*Client)(nil)

func Connect(ctx context.Context, path string) (*Client, error) {
	c := &Client{path: path, pool: make(chan *pooledConn, 8)}
	resp, err := c.call(ctx, request{Method: "hello"})
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	if len(resp.Generation) != 32 {
		_ = c.Close()
		return nil, ErrSocket
	}
	c.generation = resp.Generation
	c.Writable = resp.Write
	c.Demo = resp.Demo
	return c, nil
}

func (c *Client) Close() error {
	c.closed.Store(true)
	for {
		select {
		case pc := <-c.pool:
			_ = pc.conn.Close()
		default:
			return nil
		}
	}
}

func (c *Client) dial(ctx context.Context) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, err := dial(ctx, c.path)
	if err != nil {
		if err == ErrSocket {
			return nil, err
		}
		return nil, ErrClosed
	}
	if !sameUser(conn, false) {
		conn.Close()
		return nil, ErrSocket
	}
	return conn, nil
}

func (c *Client) getPooled() *pooledConn {
	if c.pool == nil || c.closed.Load() {
		return nil
	}
	select {
	case pc := <-c.pool:
		return pc
	default:
		return nil
	}
}

func (c *Client) putPooled(pc *pooledConn) {
	if c.pool == nil || c.closed.Load() {
		_ = pc.conn.Close()
		return
	}
	_ = pc.conn.SetDeadline(time.Time{})
	select {
	case c.pool <- pc:
	default:
		_ = pc.conn.Close()
	}
}

func (c *Client) roundTrip(ctx context.Context, pc *pooledConn, r request) (response, error) {
	stop := context.AfterFunc(ctx, func() { _ = pc.conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	_ = pc.conn.SetDeadline(deadline)
	r.Version = version
	r.Generation = c.generation
	r.Deadline = deadline.UnixMilli()
	var out response
	err := json.NewEncoder(pc.bw).Encode(r)
	if err == nil {
		err = pc.bw.Flush()
	}
	if err == nil {
		line, rerr := readBoundedLine(pc.br, 32<<20)
		if rerr != nil {
			err = rerr
		} else {
			err = json.Unmarshal(line, &out)
		}
	}
	return out, err
}

func (c *Client) call(ctx context.Context, r request) (response, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout+time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return response{}, err
	}
	reusable := r.Method != "send"
	var out response
	var err error

	if reusable {
		if pc := c.getPooled(); pc != nil {
			out, err = c.roundTrip(ctx, pc, r)
			if err == nil {
				if out.Code == "closed" {
					_ = pc.conn.Close()
					return response{}, ErrClosed
				}
				c.putPooled(pc)
				if out.Code != "" {
					return response{}, model.FromCode(out.Code)
				}
				return out, nil
			}
			_ = pc.conn.Close()
			if ctx.Err() != nil {
				return response{}, ctx.Err()
			}
			// Stale pooled connection (e.g. idle timeout or server restart);
			// fall through once to establish a fresh connection.
		}
	}

	conn, err := c.dial(ctx)
	if err != nil {
		return response{}, err
	}
	pc := newPooledConn(conn)
	out, err = c.roundTrip(ctx, pc, r)
	if err != nil {
		_ = pc.conn.Close()
		if r.Method == "send" {
			return response{}, model.ErrUnknown
		}
		if ctx.Err() != nil {
			return response{}, ctx.Err()
		}
		return response{}, ErrClosed
	}
	if out.Code == "closed" {
		_ = pc.conn.Close()
		return response{}, ErrClosed
	}
	if reusable {
		c.putPooled(pc)
	} else {
		_ = pc.conn.Close()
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
