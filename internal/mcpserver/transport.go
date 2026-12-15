package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const stdioBufferSize = 64 << 10

var errFrameTooLarge = errors.New("inbound JSON-RPC frame exceeded maximum line length")

// FastStdioTransport is a lightweight newline-delimited JSON-RPC transport
// over stdio that uses 64 KiB buffered I/O and decodes single JSON-RPC frames
// directly without speculative batch-array unmarshaling.
type FastStdioTransport struct {
	r             io.ReadCloser
	w             io.Writer
	maxLineLength int
}

// NewFastStdioTransport returns a buffered stdio transport for MCP over
// os.Stdin and os.Stdout.
func NewFastStdioTransport() mcp.Transport {
	return &FastStdioTransport{
		r:             os.Stdin,
		w:             os.Stdout,
		maxLineLength: mcp.DefaultMaxLineLength,
	}
}

func newFastIOTransport(r io.ReadCloser, w io.Writer) mcp.Transport {
	return &FastStdioTransport{
		r:             r,
		w:             w,
		maxLineLength: mcp.DefaultMaxLineLength,
	}
}

func (t *FastStdioTransport) Connect(context.Context) (mcp.Connection, error) {
	limit := t.maxLineLength
	if limit == 0 {
		limit = mcp.DefaultMaxLineLength
	}
	c := &fastIOConn{
		r:        t.r,
		bw:       bufio.NewWriterSize(t.w, stdioBufferSize),
		writeMu:  make(chan struct{}, 1),
		incoming: make(chan decodedMsg),
		closed:   make(chan struct{}),
	}
	go c.readLoop(bufio.NewReaderSize(t.r, stdioBufferSize), limit)
	return c, nil
}

type decodedMsg struct {
	msg jsonrpc.Message
	err error
}

type fastIOConn struct {
	r        io.ReadCloser
	bw       *bufio.Writer
	writeMu  chan struct{}
	incoming chan decodedMsg

	closeOnce sync.Once
	closed    chan struct{}
	closeErr  error
}

func (c *fastIOConn) SessionID() string { return "" }

func readMCPFrame(br *bufio.Reader, limit int, scratch *[]byte) ([]byte, error) {
	buf := (*scratch)[:0]
	for {
		frag, err := br.ReadSlice('\n')
		if limit > 0 && len(buf)+len(frag) > limit {
			return nil, errFrameTooLarge
		}
		if err == nil {
			if len(buf) == 0 {
				return frag, nil
			}
			buf = append(buf, frag...)
			*scratch = buf
			return buf, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			buf = append(buf, frag...)
			*scratch = buf
			continue
		}
		if len(buf) > 0 || len(frag) > 0 {
			buf = append(buf, frag...)
			*scratch = buf
			if errors.Is(err, io.EOF) {
				return buf, nil
			}
		}
		return nil, err
	}
}

func (c *fastIOConn) readLoop(br *bufio.Reader, limit int) {
	var scratch []byte
	for {
		line, err := readMCPFrame(br, limit, &scratch)
		if err != nil {
			select {
			case c.incoming <- decodedMsg{err: err}:
			case <-c.closed:
			}
			return
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		msg, derr := jsonrpc.DecodeMessage(line)
		select {
		case c.incoming <- decodedMsg{msg: msg, err: derr}:
		case <-c.closed:
			return
		}
		if derr != nil {
			return
		}
	}
}

func (c *fastIOConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, io.EOF
	case item := <-c.incoming:
		return item.msg, item.err
	}
}

func (c *fastIOConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	select {
	case c.writeMu <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closed:
		return mcp.ErrConnectionClosed
	}
	defer func() { <-c.writeMu }()

	select {
	case <-c.closed:
		return mcp.ErrConnectionClosed
	default:
	}
	data, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return err
	}
	if _, err := c.bw.Write(data); err != nil {
		return err
	}
	if err := c.bw.WriteByte('\n'); err != nil {
		return err
	}
	return c.bw.Flush()
}

func (c *fastIOConn) Close() error {
	c.closeOnce.Do(func() {
		close(c.closed)
		if c.r != nil {
			c.closeErr = c.r.Close()
		}
	})
	return c.closeErr
}
