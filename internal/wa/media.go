package wa

import (
	"bytes"
	"context"
	"crypto/sha256"
	"net/http"
	"strings"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

type imageSource interface {
	whatsmeow.DownloadableMessage
	GetFileLength() uint64
}

func validImageSource(src imageSource) bool {
	path := src.GetDirectPath()
	return len(path) <= 16384 && strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") &&
		!strings.ContainsAny(path, "\x00\r\n") && src.GetFileLength() <= model.MaxImageBytes &&
		len(src.GetMediaKey()) == 32 && len(src.GetFileEncSHA256()) == 32 && len(src.GetFileSHA256()) == 32 &&
		!bytes.Equal(src.GetFileSHA256(), src.GetFileEncSHA256())
}

func isSupportedThumbnail(b []byte) bool {
	switch {
	case len(b) >= 3 && b[0] == 0xff && b[1] == 0xd8 && b[2] == 0xff:
		return true // image/jpeg
	case len(b) >= 8 && string(b[:8]) == "\x89PNG\r\n\x1a\n":
		return true // image/png
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return true // image/webp
	default:
		return false
	}
}

func previewSource(thumb []byte, src imageSource) *model.Media {
	var data model.Media
	if len(thumb) > 0 && len(thumb) <= model.MaxThumbnailBytes {
		// Check only the signature here. Decoding belongs to the viewer
		// and must never run during background history imports.
		if isSupportedThumbnail(thumb) {
			data.Thumbnail = thumb
		}
	}
	sticker, _ := src.(*waE2E.StickerMessage)
	if !sticker.GetIsLottie() && validImageSource(src) {
		// Photos and stickers both use whatsmeow.MediaImage. Keep the
		// authenticated path for visible previews and the full-size viewer.
		// Sender-supplied URLs and unrelated message fields stay out.
		ref, err := proto.Marshal(&waE2E.ImageMessage{
			DirectPath: new(src.GetDirectPath()), MediaKey: src.GetMediaKey(),
			FileSHA256: src.GetFileSHA256(), FileEncSHA256: src.GetFileEncSHA256(),
		})
		if err == nil {
			data.Download = ref
		}
	}
	if data.Thumbnail == nil && data.Download == nil {
		return nil
	}
	return &data
}

type previewRequest struct{}

// whatsmeow reads the entire response before authenticating it. Enforce
// the byte limit on the actual stream, even without a Content-Length. Leave
// history sync, which uses the same HTTP client, untouched.
type previewTransport struct{ http.RoundTripper }

func (t previewTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(req)
	if err == nil && req.Context().Value(previewRequest{}) != nil {
		// At most one AES block of padding and ten bytes of authentication tag.
		const limit = model.MaxImageBytes + 26
		if resp.ContentLength > limit {
			resp.Body.Close()
			return nil, model.ErrInvalid
		}
		resp.Body = http.MaxBytesReader(nil, resp.Body, limit)
	}
	return resp, err
}

type imageFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	data    []byte
	err     error
	waiters int
}

func (c *Client) DownloadImage(ctx context.Context, ref []byte) ([]byte, error) {
	im := new(waE2E.ImageMessage)
	if proto.Unmarshal(ref, im) != nil || !validImageSource(im) {
		return nil, model.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Only identical download references can share authenticated plaintext.
	// The ciphertext hash alone omits the media key, plaintext hash and path.
	key := sha256.Sum256(ref)

	c.inflightMu.Lock()
	flight := c.inflight[key]
	if flight != nil {
		flight.waiters++
		c.inflightMu.Unlock()
	} else {
		c.inflightMu.Unlock()
		c.lifecycle.Lock()
		if c.closed || c.ctx == nil || !c.state.Load().Online {
			c.lifecycle.Unlock()
			return nil, model.ErrOffline
		}
		c.workers.Add(1)
		clientCtx := c.ctx
		c.lifecycle.Unlock()

		c.inflightMu.Lock()
		if existing := c.inflight[key]; existing != nil {
			existing.waiters++
			c.inflightMu.Unlock()
			c.workers.Done()
			flight = existing
		} else {
			flightCtx, flightCancel := context.WithCancel(clientCtx)
			flight = &imageFlight{
				done:    make(chan struct{}),
				cancel:  flightCancel,
				waiters: 1,
			}
			if c.inflight == nil {
				c.inflight = make(map[[sha256.Size]byte]*imageFlight)
			}
			c.inflight[key] = flight
			c.inflightMu.Unlock()

			go func() {
				defer c.workers.Done()
				defer flightCancel()
				defer func() {
					c.inflightMu.Lock()
					if c.inflight[key] == flight {
						delete(c.inflight, key)
					}
					c.inflightMu.Unlock()
					close(flight.done)
				}()
				flight.data, flight.err = c.downloadImageOnce(clientCtx, flightCtx, im)
			}()
		}
	}

	select {
	case <-flight.done:
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return flight.data, flight.err
	case <-ctx.Done():
		c.inflightMu.Lock()
		flight.waiters--
		if flight.waiters == 0 {
			if c.inflight[key] == flight {
				delete(c.inflight, key)
			}
			flight.cancel()
		}
		c.inflightMu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *Client) downloadImageOnce(clientCtx, ctx context.Context, im *waE2E.ImageMessage) ([]byte, error) {
	select {
	case <-ctx.Done():
		if clientCtx.Err() != nil {
			return nil, model.ErrOffline
		}
		return nil, ctx.Err()
	case c.downloads <- struct{}{}:
	}
	defer func() { <-c.downloads }()
	if clientCtx.Err() != nil || !c.state.Load().Online || !c.api.IsLoggedIn() || !c.api.IsConnected() {
		return nil, model.ErrOffline
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !c.state.Load().Synced {
		return nil, model.ErrSyncing
	}
	data, err := c.api.Download(context.WithValue(ctx, previewRequest{}, true), im)
	if ctx.Err() != nil {
		if clientCtx.Err() != nil {
			return nil, model.ErrOffline
		}
		return nil, ctx.Err()
	}
	if err != nil || len(data) == 0 || len(data) > model.MaxImageBytes {
		return nil, model.ErrNotFound
	}
	return data, nil
}

// WarmMedia pre-warms whatsmeow's media connection auth token in a bounded
// background call with a cooldown so the first photo download skips the
// <media_conn/> IQ RTT. Callers should only invoke this when media viewing
// is explicitly enabled.
func (c *Client) WarmMedia(ctx context.Context) {
	if st := c.state.Load(); !st.Online || !st.Synced {
		return
	}
	now := time.Now()
	c.mediaWarmMu.Lock()
	if c.mediaWarming || (!c.mediaWarmAt.IsZero() && now.Sub(c.mediaWarmAt) < mediaWarmCooldown) {
		c.mediaWarmMu.Unlock()
		return
	}
	c.mediaWarming = true
	c.mediaWarmMu.Unlock()

	c.lifecycle.Lock()
	if c.closed || c.ctx == nil || !c.state.Load().Online || !c.state.Load().Synced {
		c.lifecycle.Unlock()
		c.mediaWarmMu.Lock()
		c.mediaWarming = false
		c.mediaWarmMu.Unlock()
		return
	}
	c.workers.Add(1)
	clientCtx := c.ctx
	c.lifecycle.Unlock()

	go func() {
		defer c.workers.Done()
		warmCtx, cancel := context.WithTimeout(clientCtx, 5*time.Second)
		defer cancel()
		stop := context.AfterFunc(ctx, cancel)
		defer stop()

		var err error
		if c.api.IsConnected() && c.api.IsLoggedIn() {
			if w, ok := c.api.(interface {
				RefreshMediaConn(context.Context, bool) (*whatsmeow.MediaConn, error)
			}); ok {
				_, err = w.RefreshMediaConn(warmCtx, false)
			} else if c.api == c.wa && c.wa != nil {
				_, err = c.wa.DangerousInternals().RefreshMediaConn(warmCtx, false)
			}
		} else {
			err = model.ErrOffline
		}

		c.mediaWarmMu.Lock()
		c.mediaWarming = false
		if err == nil {
			c.mediaWarmAt = time.Now()
		} else {
			c.mediaWarmAt = time.Now().Add(-mediaWarmCooldown + 15*time.Second)
		}
		c.mediaWarmMu.Unlock()
	}()
}
