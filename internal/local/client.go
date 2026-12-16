package local

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"sync"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

const (
	maxPoolSize = 8
	maxIdleAge  = idleTimeout - 2*time.Second
)

var (
	clientReaderPool = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, 64<<10) }}
	clientWriterPool = sync.Pool{New: func() any { return bufio.NewWriterSize(nil, 4<<10) }}
)

type pooledConn struct {
	conn     net.Conn
	br       *bufio.Reader
	bw       *bufio.Writer
	enc      *json.Encoder
	lastUsed time.Time
}

func newPooledConn(conn net.Conn) *pooledConn {
	br := clientReaderPool.Get().(*bufio.Reader)
	br.Reset(conn)
	bw := clientWriterPool.Get().(*bufio.Writer)
	bw.Reset(conn)
	return &pooledConn{
		conn: conn,
		br:   br,
		bw:   bw,
		enc:  json.NewEncoder(bw),
	}
}

func (pc *pooledConn) close() {
	_ = pc.conn.Close()
	pc.br.Reset(nil)
	clientReaderPool.Put(pc.br)
	pc.bw.Reset(nil)
	clientWriterPool.Put(pc.bw)
	pc.br = nil
	pc.bw = nil
	pc.enc = nil
}

// Each client pins a generation. A running agent cannot accidentally keep
// reading from a new account if another process replaces the server.
type Client struct {
	endpoint     string
	mu           sync.Mutex
	generation   string
	pendingHello bool
	expectDemo   bool
	Writable     bool
	Demo         bool
	pool         []*pooledConn
	closed       bool
}

var _ model.Access = (*Client)(nil)

func Connect(ctx context.Context, path string) (*Client, error) {
	ep, err := resolveEndpoint(path)
	if err != nil {
		return nil, err
	}
	c := &Client{endpoint: ep, pool: make([]*pooledConn, 0, maxPoolSize)}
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

// ConnectOneShot dials the shared host without sending a separate hello
// round-trip. The first read-only method call piggybacks hello + demo
// verification so one-shot CLI commands complete in 1 IPC round-trip.
func ConnectOneShot(ctx context.Context, path string, expectDemo bool) (*Client, error) {
	ep, err := resolveEndpoint(path)
	if err != nil {
		return nil, err
	}
	c := &Client{
		endpoint:     ep,
		pendingHello: true,
		expectDemo:   expectDemo,
		Demo:         expectDemo,
		pool:         make([]*pooledConn, 0, maxPoolSize),
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	c.putPooled(newPooledConn(conn))
	return c, nil
}

func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	conns := c.pool
	c.pool = nil
	c.mu.Unlock()
	for _, pc := range conns {
		pc.close()
	}
	return nil
}

func (c *Client) dial(ctx context.Context) (net.Conn, error) {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return nil, ErrClosed
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, err := dialEndpoint(ctx, c.endpoint)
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
	now := time.Now()
	var stale []*pooledConn
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	var got *pooledConn
	for n := len(c.pool); n > 0; n = len(c.pool) {
		pc := c.pool[n-1]
		c.pool[n-1] = nil
		c.pool = c.pool[:n-1]
		if !pc.lastUsed.IsZero() && now.Sub(pc.lastUsed) >= maxIdleAge {
			stale = append(stale, pc)
			continue
		}
		got = pc
		break
	}
	c.mu.Unlock()
	for _, pc := range stale {
		pc.close()
	}
	return got
}

func (c *Client) putPooled(pc *pooledConn) {
	_ = pc.conn.SetDeadline(time.Time{})
	pc.lastUsed = time.Now()
	c.mu.Lock()
	if c.closed || len(c.pool) >= maxPoolSize {
		c.mu.Unlock()
		pc.close()
		return
	}
	c.pool = append(c.pool, pc)
	c.mu.Unlock()
}

func (c *Client) ensureHello(ctx context.Context) error {
	c.mu.Lock()
	pending := c.pendingHello
	expectDemo := c.expectDemo
	c.mu.Unlock()
	if !pending {
		return nil
	}
	resp, err := c.call(ctx, request{Method: "hello"})
	if err != nil {
		return err
	}
	return c.finishOneShot(resp, expectDemo)
}

func (c *Client) roundTrip(ctx context.Context, pc *pooledConn, r request) (response, error) {
	stop := context.AfterFunc(ctx, func() { _ = pc.conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	_ = pc.conn.SetDeadline(deadline)
	r.Version = version
	r.Deadline = deadline.UnixMilli()
	var out response
	err := pc.enc.Encode(r)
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

func (c *Client) finishOneShot(out response, expectDemo bool) error {
	if len(out.Generation) != 32 {
		return ErrSocket
	}
	if out.Demo != expectDemo {
		return model.ErrForbidden
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.pendingHello && c.generation != out.Generation {
		// Concurrent first calls must agree on the same host.
		return ErrClosed
	}
	if c.pendingHello {
		c.generation = out.Generation
		c.Writable = out.Write
		c.Demo = out.Demo
		c.pendingHello = false
	}
	return nil
}

func (c *Client) call(ctx context.Context, r request) (response, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout+time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return response{}, err
	}
	oneShot := false
	var expectDemo bool
	if r.Method != "hello" {
		c.mu.Lock()
		gen := c.generation
		pending := c.pendingHello
		expectDemo = c.expectDemo
		c.mu.Unlock()
		if pending {
			switch r.Method {
			case "status", "chat", "chats", "messages":
				r.Hello = true
				r.Demo = &expectDemo
				oneShot = true
			default:
				if err := c.ensureHello(ctx); err != nil {
					return response{}, err
				}
				c.mu.Lock()
				gen = c.generation
				c.mu.Unlock()
			}
		}
		r.Generation = gen
	}

	reusable := r.Method != "send"
	var pc *pooledConn
	if reusable {
		pc = c.getPooled()
	}
	var out response
	if pc != nil {
		var err error
		out, err = c.roundTrip(ctx, pc, r)
		if err != nil {
			pc.close()
			if ctx.Err() != nil {
				return response{}, ctx.Err()
			}
			// Retry a stale pooled connection once. Sends always use
			// their own connection and never enter this path.
			pc = nil
		}
	}
	if pc == nil {
		conn, err := c.dial(ctx)
		if err != nil {
			return response{}, err
		}
		pc = newPooledConn(conn)
		out, err = c.roundTrip(ctx, pc, r)
		if err != nil {
			pc.close()
			if r.Method == "send" {
				return response{}, model.ErrUnknown
			}
			if ctx.Err() != nil {
				return response{}, ctx.Err()
			}
			return response{}, ErrClosed
		}
	}
	if out.Code == "closed" {
		pc.close()
		return response{}, ErrClosed
	}
	if oneShot && out.Code == "invalid_input" && out.Generation == "" {
		// Older hosts reject the combined hello before dispatch and
		// disconnect. Retry this read once with a separate handshake.
		// Current hosts include a generation even for invalid queries.
		pc.close()
		if err := c.ensureHello(ctx); err != nil {
			return response{}, err
		}
		r.Hello, r.Demo = false, nil
		return c.call(ctx, r)
	}
	if oneShot && out.Code != "forbidden" {
		if ferr := c.finishOneShot(out, expectDemo); ferr != nil {
			pc.close()
			return response{}, ferr
		}
	}
	if reusable {
		c.putPooled(pc)
	} else {
		pc.close()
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
		if err := c.ensureHello(ctx); err != nil {
			return
		}
		c.mu.Lock()
		gen := c.generation
		c.mu.Unlock()
		conn, err := c.dial(ctx)
		if err != nil {
			return
		}
		defer conn.Close()
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		defer stop()
		if json.NewEncoder(conn).Encode(request{Method: "subscribe", Version: version, Generation: gen}) != nil {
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
