package wa

import (
	"bytes"
	"context"
	"net/http"
	"strings"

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

func previewSource(thumb []byte, src imageSource) *model.Media {
	var data model.Media
	if len(thumb) > 0 && len(thumb) <= model.MaxThumbnailBytes {
		// Check only the signature here. Decoding belongs to the viewer
		// and must never run during background history imports.
		switch http.DetectContentType(thumb) {
		case "image/jpeg", "image/png", "image/webp":
			data.Thumbnail = thumb
		}
	}
	sticker, _ := src.(*waE2E.StickerMessage)
	if !sticker.GetIsLottie() && validImageSource(src) {
		// Photos and stickers both use whatsmeow.MediaImage. Keep the
		// authenticated path alongside the thumbnail for explicit enlargement.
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

func (c *Client) DownloadImage(ctx context.Context, ref []byte) ([]byte, error) {
	var im waE2E.ImageMessage
	if proto.Unmarshal(ref, &im) != nil || !validImageSource(&im) {
		return nil, model.ErrInvalid
	}
	ctx, end, err := c.begin(ctx, c.downloads)
	if err != nil {
		return nil, err
	}
	defer end()
	if !c.state.Load().Synced {
		return nil, model.ErrSyncing
	}
	data, err := c.api.Download(context.WithValue(ctx, previewRequest{}, true), &im)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || len(data) == 0 || len(data) > model.MaxImageBytes {
		return nil, model.ErrNotFound
	}
	return data, nil
}
