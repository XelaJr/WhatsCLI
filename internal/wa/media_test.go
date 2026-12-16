package wa

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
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

func TestThumbnailMagicBytes(t *testing.T) {
	for _, valid := range [][]byte{
		[]byte("\xff\xd8\xffabc"),
		[]byte("\x89PNG\r\n\x1a\nrest"),
		[]byte("RIFF\x12\x34\x56\x78WEBPdata"),
	} {
		if !isSupportedThumbnail(valid) {
			t.Fatalf("rejected valid thumbnail %x", valid)
		}
	}
	for _, invalid := range [][]byte{
		nil,
		[]byte("\xff\xd8"),
		[]byte("\x89PNG\r\n\x1a"),
		[]byte("RIFF1234AVI "),
		[]byte("RIFF1234WEB"),
		[]byte("GIF89a......"),
	} {
		if isSupportedThumbnail(invalid) {
			t.Fatalf("accepted invalid thumbnail %x", invalid)
		}
	}
}

func TestDownloadImageIsolatesDistinctReferences(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := fixture(t)
		c.history(historyBlock())
		good := testImage()
		release := make(chan struct{})
		c.api.(*syntheticAPI).download = func(ctx context.Context, m whatsmeow.DownloadableMessage) ([]byte, error) {
			if !bytes.Equal(m.GetMediaKey(), good.MediaKey) || !bytes.Equal(m.GetFileSHA256(), good.FileSHA256) || m.GetDirectPath() != good.GetDirectPath() {
				return nil, whatsmeow.ErrInvalidMediaHMAC
			}
			select {
			case <-release:
				return []byte("private image"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		go func() {
			data, err := c.DownloadImage(t.Context(), previewSource(nil, good).Download)
			if err != nil || string(data) != "private image" {
				t.Errorf("valid image: %q, %v", data, err)
			}
		}()
		synctest.Wait()
		// The encrypted hash alone does not authenticate another reference.
		for _, change := range []func(*waE2E.ImageMessage){
			func(im *waE2E.ImageMessage) { im.MediaKey[0]++ },
			func(im *waE2E.ImageMessage) { im.FileSHA256[0]++ },
			func(im *waE2E.ImageMessage) { im.DirectPath = new("/other/path") },
		} {
			im := testImage()
			change(im)
			go func() {
				data, err := c.DownloadImage(t.Context(), previewSource(nil, im).Download)
				if data != nil || !errors.Is(err, model.ErrNotFound) {
					t.Errorf("invalid reference shared another image: %q, %v", data, err)
				}
			}()
		}
		synctest.Wait()
		close(release)
		synctest.Wait()
	})
}

func TestDownloadImageSingleflightAndIndependentCancel(t *testing.T) {
	synctest.Test(t, testSharedDownloadCancellation)
}

func testSharedDownloadCancellation(t *testing.T) {
	c, _ := fixture(t)
	c.history(historyBlock())
	im := testImage()
	ref, err := proto.Marshal(&waE2E.ImageMessage{
		DirectPath: im.DirectPath, MediaKey: im.MediaKey,
		FileSHA256: im.FileSHA256, FileEncSHA256: im.FileEncSHA256,
	})
	if err != nil {
		t.Fatal(err)
	}
	api := c.api.(*syntheticAPI)

	// 1. Two concurrent callers share 1 HTTP download; canceling one does NOT cancel the other.
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	api.download = func(ctx context.Context, _ whatsmeow.DownloadableMessage) ([]byte, error) {
		calls.Add(1)
		close(started)
		select {
		case <-release:
			return []byte("shared-bytes"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	ctxA, cancelA := context.WithCancel(t.Context())
	defer cancelA()
	ctxB, cancelB := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelB()

	type res struct {
		data []byte
		err  error
	}
	chA := make(chan res, 1)
	chB := make(chan res, 1)
	go func() { d, e := c.DownloadImage(ctxA, ref); chA <- res{d, e} }()
	<-started
	go func() { d, e := c.DownloadImage(ctxB, ref); chB <- res{d, e} }()
	synctest.Wait() // Both callers have joined the download.

	cancelA()
	if rA := <-chA; !errors.Is(rA.err, context.Canceled) {
		t.Fatalf("canceled caller A got %v, want context.Canceled", rA.err)
	}
	close(release)
	if rB := <-chB; rB.err != nil || string(rB.data) != "shared-bytes" {
		t.Fatalf("caller B failed after caller A canceled: %q, %v", rB.data, rB.err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 deduplicated download, got %d", calls.Load())
	}

	// 2. Canceling ALL waiters cancels the underlying download context.
	started2 := make(chan struct{})
	canceledUnderlying := make(chan struct{})
	api.download = func(ctx context.Context, _ whatsmeow.DownloadableMessage) ([]byte, error) {
		close(started2)
		<-ctx.Done()
		close(canceledUnderlying)
		return nil, ctx.Err()
	}
	ctxC, cancelC := context.WithCancel(t.Context())
	ctxD, cancelD := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = c.DownloadImage(ctxC, ref) })
	<-started2
	wg.Go(func() { _, _ = c.DownloadImage(ctxD, ref) })
	synctest.Wait()
	cancelC()
	synctest.Wait()
	select {
	case <-canceledUnderlying:
		t.Fatal("underlying download canceled while second waiter still active")
	default:
	}
	cancelD()
	select {
	case <-canceledUnderlying:
	case <-time.After(2 * time.Second):
		t.Fatal("underlying download not canceled after all waiters canceled")
	}
	wg.Wait()
}

func TestWarmMediaCooldown(t *testing.T) {
	c, _ := fixture(t)
	api := c.api.(*syntheticAPI)
	var calls atomic.Int32
	done := make(chan struct{}, 2)
	api.warmMedia = func(context.Context, bool) (*whatsmeow.MediaConn, error) {
		calls.Add(1)
		done <- struct{}{}
		return &whatsmeow.MediaConn{}, nil
	}
	// Not synced yet -> should skip.
	c.WarmMedia(t.Context())
	time.Sleep(15 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatal("warmed media before synced")
	}
	c.history(historyBlock())
	c.WarmMedia(t.Context())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WarmMedia did not run")
	}
	// Cooldown should prevent immediate repeat.
	c.WarmMedia(t.Context())
	time.Sleep(15 * time.Millisecond)
	if calls.Load() != 1 {
		t.Fatalf("expected 1 warm call within cooldown, got %d", calls.Load())
	}
}
