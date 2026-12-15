package wa

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types/events"
)

func testImage() *waE2E.ImageMessage {
	return &waE2E.ImageMessage{
		Caption: new("costa"), URL: new("https://example.invalid/DO_NOT_SAVE"),
		DirectPath: new("/synthetic/path"), MediaKey: bytes.Repeat([]byte{1}, 32),
		FileSHA256: bytes.Repeat([]byte{2}, 32), FileEncSHA256: bytes.Repeat([]byte{3}, 32),
	}
}

func TestPreviewProjectionRespectsWrappersAndSize(t *testing.T) {
	c, _ := fixture(t)
	im := testImage()
	im.JPEGThumbnail = []byte("\xff\xd8\xffembedded")
	body := &waE2E.Message{ImageMessage: im}
	original := projected(t, c, incoming(body))
	if original.Media == nil || !bytes.Equal(original.Media.Thumbnail, im.JPEGThumbnail) || len(original.Media.Download) == 0 ||
		bytes.Contains(original.Media.Download, []byte("DO_NOT_SAVE")) || bytes.Contains(original.Media.Download, im.JPEGThumbnail) {
		t.Fatal("need separate thumbnail and minimal full-size reference")
	}
	wrap := &waE2E.FutureProofMessage{Message: body}
	for _, private := range []*waE2E.Message{
		{ViewOnceMessage: wrap}, {ViewOnceMessageV2: wrap}, {ViewOnceMessageV2Extension: wrap},
		{SpoilerMessage: wrap}, {EphemeralMessage: wrap},
		{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: new("reply"), ContextInfo: &waE2E.ContextInfo{QuotedMessage: body}}},
	} {
		if m := projected(t, c, incoming(private)); m.Media != nil {
			t.Fatal("protected or quoted image retained")
		}
	}
	im.ViewOnce = new(true)
	if projected(t, c, incoming(body)).Media != nil {
		t.Fatal("view-once preview retained")
	}
	im.ViewOnce = nil
	im.JPEGThumbnail = []byte("not an image")
	if p := projected(t, c, incoming(body)).Media; p == nil || len(p.Download) == 0 || p.Thumbnail != nil {
		t.Fatal("invalid thumbnail blocked the download reference")
	}
	im.JPEGThumbnail = make([]byte, model.MaxThumbnailBytes+1)
	im.FileLength = new(uint64(model.MaxImageBytes + 1))
	if projected(t, c, incoming(body)).Media != nil {
		t.Fatal("oversized image retained")
	}
	im.FileLength, im.JPEGThumbnail = nil, nil
	for _, path := range []string{"", "//example.invalid", "https://example.invalid", "/path\n"} {
		im.DirectPath = &path
		if projected(t, c, incoming(body)).Media != nil {
			t.Fatal("bad download reference accepted")
		}
	}
}

func TestLocalPreviewThroughIndex(t *testing.T) {
	c, st := indexedFixture(t)
	viewer := c.sink.(model.ImageSource)
	ctx := t.Context()
	api := c.api.(*syntheticAPI)
	im := testImage()
	evt := incoming(&waE2E.Message{ImageMessage: im})
	c.onEvent(evt)
	m, err := st.Message(ctx, peer.String(), evt.Info.ID)
	if err != nil || m.Media != nil {
		t.Fatal("ordinary message lookup should be text-only", err)
	}
	api.download = func(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error) {
		ref := msg.(*waE2E.ImageMessage)
		if ctx.Value(previewRequest{}) == nil || ref.GetURL() != "" || ref.GetCaption() != "" ||
			ref.GetDirectPath() != im.GetDirectPath() || !bytes.Equal(ref.MediaKey, im.MediaKey) {
			t.Fatal("invalid preview request or unnecessary metadata retained")
		}
		return []byte("result"), nil
	}
	if data, err := viewer.LoadImage(ctx, m, model.PreviewSize); err != nil || string(data.Bytes) != "result" || data.Size != model.FullSize {
		t.Fatal("missing downloaded image", err)
	}
	api.download = func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error) {
		c.onEvent(&events.DeleteForMe{ChatJID: peer, MessageID: m.ID, Timestamp: evt.Info.Timestamp})
		return []byte("stale"), nil
	}
	if data, err := viewer.LoadImage(ctx, m, model.PreviewSize); data.Bytes != nil || !errors.Is(err, model.ErrNotFound) {
		t.Fatal("preview exposed after deletion", err)
	}
	api.download = nil
	embedded := []byte("\x89PNG\r\n\x1a\nembedded")
	sticker := incoming(&waE2E.Message{StickerMessage: &waE2E.StickerMessage{PngThumbnail: embedded}})
	sticker.Info.ID = "sticker"
	c.onEvent(sticker)
	evt.Info.ID = "second"
	c.onEvent(evt)
	c.onEvent(&events.Disconnected{})
	m, _ = st.Message(ctx, peer.String(), evt.Info.ID)
	if data, err := viewer.LoadImage(ctx, m, model.PreviewSize); data.Bytes != nil || !errors.Is(err, model.ErrOffline) {
		t.Fatal("network preview available offline", err)
	}
	m, _ = st.Message(ctx, peer.String(), sticker.Info.ID)
	if data, err := viewer.LoadImage(ctx, m, model.PreviewSize); err != nil || !bytes.Equal(data.Bytes, embedded) {
		t.Fatal("local sticker unavailable offline", err)
	}
	c.onEvent(&events.LoggedOut{})
	if data, err := viewer.LoadImage(ctx, m, model.PreviewSize); data.Bytes != nil || !errors.Is(err, model.ErrUnlinked) {
		t.Fatal("preview exposed after logout", err)
	}
}

func TestFullImageOnlyOnDemand(t *testing.T) {
	c, st := indexedFixture(t)
	ctx := t.Context()
	viewer := c.sink.(model.ImageSource)
	im := testImage()
	im.JPEGThumbnail = []byte("\xff\xd8\xffsmall")
	event := incoming(&waE2E.Message{ImageMessage: im})
	c.onEvent(event)
	m, err := st.Message(ctx, peer.String(), event.Info.ID)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	c.api.(*syntheticAPI).download = func(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error) {
		calls++
		return []byte("complete"), nil
	}
	if data, err := viewer.LoadImage(ctx, m, model.PreviewSize); err != nil || data.Size != model.PreviewSize || !data.CanDownload ||
		!bytes.Equal(data.Bytes, im.JPEGThumbnail) || calls != 0 {
		t.Fatal("thumbnail requested a network download")
	}
	if data, err := viewer.LoadImage(ctx, m, model.FullSize); err != nil || data.Size != model.FullSize ||
		string(data.Bytes) != "complete" || calls != 1 {
		t.Fatal("explicit enlargement returned a thumbnail")
	}
	c.onEvent(&events.Disconnected{})
	if data, err := viewer.LoadImage(ctx, m, model.FullSize); !errors.Is(err, model.ErrOffline) || data.Bytes != nil || calls != 1 {
		t.Fatal("offline enlargement should not make a request or claim full resolution")
	}
	if data, err := viewer.LoadImage(ctx, m, model.PreviewSize); err != nil || !bytes.Equal(data.Bytes, im.JPEGThumbnail) {
		t.Fatal("offline fallback lost the thumbnail")
	}
}

func TestStickerDownloadSharesImageValidation(t *testing.T) {
	c, st := indexedFixture(t)
	im := testImage()
	sticker := &waE2E.StickerMessage{
		DirectPath: im.DirectPath, MediaKey: im.MediaKey, FileSHA256: im.FileSHA256,
		FileEncSHA256: im.FileEncSHA256, IsAnimated: new(true),
	}
	evt := incoming(&waE2E.Message{StickerMessage: sticker})
	c.onEvent(evt)
	m, err := st.Message(t.Context(), peer.String(), evt.Info.ID)
	if err != nil || m.Kind != "sticker" {
		t.Fatal("missing sticker", err)
	}
	api := c.api.(*syntheticAPI)
	api.download = func(ctx context.Context, src whatsmeow.DownloadableMessage) ([]byte, error) {
		if whatsmeow.GetMediaType(src) != whatsmeow.GetMediaType(sticker) || src.GetDirectPath() != im.GetDirectPath() {
			t.Fatal("wrong download format")
		}
		return []byte("WEBP"), nil
	}
	viewer := c.sink.(model.ImageSource)
	if data, err := viewer.LoadImage(t.Context(), m, model.PreviewSize); err != nil || string(data.Bytes) != "WEBP" {
		t.Fatal("missing sticker download", err)
	}
	sticker.IsLottie = new(true)
	if projected(t, c, evt).Media != nil {
		t.Fatal("tried to download a non-WebP animation")
	}
	api.download = func(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error) {
		return []byte("discard"), errors.New("private error from media server")
	}
	if data, err := viewer.LoadImage(t.Context(), m, model.PreviewSize); data.Bytes != nil || !errors.Is(err, model.ErrNotFound) {
		t.Fatal("download error must not escape to the UI")
	}
}

type oversizedBody struct{ size int64 }

func (o oversizedBody) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{ContentLength: o.size, Body: io.NopCloser(bytes.NewReader(make([]byte, model.MaxImageBytes+100)))}, nil
}

func TestOnlyPreviewDownloadsAreBounded(t *testing.T) {
	ctx := context.WithValue(t.Context(), previewRequest{}, true)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.invalid", nil)
	known := previewTransport{oversizedBody{model.MaxImageBytes + 100}}
	if response, err := known.RoundTrip(req); response != nil || !errors.Is(err, model.ErrInvalid) {
		t.Fatal("accepted oversized Content-Length")
	}
	tr := previewTransport{oversizedBody{}}
	for _, preview := range []bool{false, true} {
		ctx := t.Context()
		if preview {
			ctx = context.WithValue(ctx, previewRequest{}, true)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.invalid", nil)
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if preview && (err == nil || n != model.MaxImageBytes+26) || !preview && (err != nil || n != model.MaxImageBytes+100) {
			t.Fatal("wrong response limit", n, err)
		}
	}
}
