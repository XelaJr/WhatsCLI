package wa

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"image"
	"image/jpeg"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

func outboundJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, width, height)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func fakeUpload(data []byte) whatsmeow.UploadResponse {
	src := testImage()
	sum := sha256.Sum256(data)
	return whatsmeow.UploadResponse{
		URL: src.GetURL(), DirectPath: src.GetDirectPath(), MediaKey: src.MediaKey,
		FileSHA256: sum[:], FileEncSHA256: src.FileEncSHA256, FileLength: uint64(len(data)),
	}
}

func TestSendImageThroughIndex(t *testing.T) {
	c, st := indexedFixture(t)
	api := c.api.(*syntheticAPI)
	ctx := t.Context()
	e := incoming(&waE2E.Message{Conversation: new("¿Vienes?")})
	e.Info.Timestamp = time.Now().Add(-time.Minute)
	c.onEvent(e)
	c.onEvent(incoming(&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum(), EphemeralExpiration: new(uint32(86400)),
	}}))
	data := outboundJPEG(t, 480, 240)
	req := model.SendRequest{ChatID: peer.String(), Key: "photo-1", ReplyTo: e.Info.ID, Text: "Hola 📷"}
	ack := time.Now().Add(2 * time.Second)
	var uploads, sends int
	api.upload = func(ctx context.Context, payload []byte, kind whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
		uploads++
		if !bytes.Equal(payload, data) || kind != whatsmeow.MediaImage {
			t.Fatal("wrong upload")
		}
		page, err := st.Messages(ctx, model.MessageQuery{ChatID: req.ChatID})
		if err != nil || len(page.Items) != 2 || page.Items[1].Status != "pending" || page.Items[1].MediaMissing {
			t.Fatal("missing reservation before upload", err, page)
		}
		return fakeUpload(payload), nil
	}
	api.send = func(ctx context.Context, to types.JID, payload *waE2E.Message, extra whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		sends++
		im := payload.GetImageMessage()
		if to != peer || !extra.CheckPermissions || im.GetCaption() != req.Text || im.GetMimetype() != "image/jpeg" ||
			im.GetWidth() != 480 || im.GetHeight() != 240 || im.GetFileLength() != uint64(len(data)) ||
			!validImageSource(im) || im.GetURL() != testImage().GetURL() || payload.GetConversation() != "" {
			t.Fatal("incorrect image payload")
		}
		info := im.GetContextInfo()
		if info.GetParticipant() != peer.String() || info.GetStanzaID() != req.ReplyTo || info.GetExpiration() != 86400 {
			t.Fatal("missing quote or timer")
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(im.JPEGThumbnail))
		if err != nil || cfg.Width != 192 || cfg.Height != 96 {
			t.Fatal("invalid thumbnail", err, cfg)
		}
		m, err := st.Message(ctx, req.ChatID, extra.ID)
		if err != nil || m.Status != "pending" || m.Media != nil || m.MediaMissing {
			t.Fatal("pending row unavailable", err)
		}
		media, err := st.Media(ctx, m)
		if err != nil || !bytes.Equal(media.Thumbnail, im.JPEGThumbnail) || len(media.Download) == 0 ||
			bytes.Contains(media.Download, []byte(im.GetURL())) || bytes.Contains(media.Download, data) || media.UploadSHA256 != nil {
			t.Fatal("invalid stored reference", err)
		}
		return whatsmeow.SendResponse{ID: extra.ID, Timestamp: ack}, nil
	}
	sender := c.sink.(model.ImageSender)
	got, err := sender.SendImage(ctx, req, data)
	if err != nil || got.Status != "sent" || got.Kind != "image" || got.Text != "[Imagen] "+req.Text ||
		got.ExpiresAt == 0 || got.Timestamp != ack.Unix() || got.Media != nil || got.ReplyTo != req.ReplyTo {
		t.Fatalf("image not confirmed: %+v %v", got, err)
	}
	api.download = func(_ context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error) {
		if msg.GetDirectPath() != testImage().GetDirectPath() {
			t.Fatal("lost direct path")
		}
		return data, nil
	}
	source := c.sink.(model.ImageSource)
	if preview, err := source.LoadImage(ctx, got, model.PreviewSize); err != nil || !preview.CanDownload || preview.Size != model.PreviewSize {
		t.Fatal("missing sent preview", err)
	}
	if full, err := source.LoadImage(ctx, got, model.FullSize); err != nil || !bytes.Equal(full.Bytes, data) {
		t.Fatal("missing sent image", err)
	}
	if again, err := sender.SendImage(ctx, req, data); err != nil || again.ID != got.ID || sends != 1 || uploads != 1 {
		t.Fatal("duplicate send", err)
	}
	if _, err := sender.SendImage(ctx, req, outboundJPEG(t, 481, 240)); !errors.Is(err, model.ErrConflict) {
		t.Fatal("changed JPEG accepted", err)
	}
	req.Text = got.Text
	if _, err := c.sink.(model.API).Send(ctx, req); !errors.Is(err, model.ErrConflict) {
		t.Fatal("image and text shared a key", err)
	}
}

func TestSendImageBeforeAndAfterDispatch(t *testing.T) {
	for _, test := range []struct {
		name string
		want error
	}{
		{"upload", model.ErrUpload}, {"badReference", model.ErrUpload}, {"lostAck", model.ErrUnknown},
		{"locked", model.ErrNotFound}, {"revoked", model.ErrNotFound}, {"timer", model.ErrNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, st := indexedFixture(t)
			api := c.api.(*syntheticAPI)
			e := incoming(&waE2E.Message{Conversation: new("original")})
			c.onEvent(e)
			req := model.SendRequest{ChatID: peer.String(), Key: "photo", ReplyTo: e.Info.ID}
			data := outboundJPEG(t, 20, 20)
			uploads, sends := 0, 0
			api.upload = func(ctx context.Context, payload []byte, _ whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
				uploads++
				res := fakeUpload(data)
				var batch model.Batch
				switch test.name {
				case "upload":
					return res, errors.New("sensitive test error")
				case "badReference":
					res.MediaKey = nil
				case "locked":
					batch.Locked = map[string]bool{req.ChatID: true}
				case "revoked":
					batch.Messages = []model.Message{{ChatID: req.ChatID, ID: req.ReplyTo, Kind: "deleted", Timestamp: time.Now().Unix()}}
				case "timer":
					batch.Chats = []model.Chat{{ID: req.ChatID, Expiration: new(uint32(30)), TimerVersion: time.Now().Unix()}}
				}
				if err := st.Apply(ctx, batch); err != nil {
					t.Fatal(err)
				}
				return res, nil
			}
			api.send = func(_ context.Context, _ types.JID, msg *waE2E.Message, _ whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
				sends++
				if test.name != "lostAck" || msg.GetImageMessage() == nil || msg.ImageMessage.GetCaption() != "" {
					t.Fatal("unexpected dispatch or literal placeholder")
				}
				return whatsmeow.SendResponse{}, whatsmeow.ErrMessageTimedOut
			}
			sender := c.sink.(model.ImageSender)
			m, err := sender.SendImage(t.Context(), req, data)
			if !errors.Is(err, test.want) || m.Media != nil || m.Text != "[Imagen]" || uploads != 1 {
				t.Fatal("unexpected failure", err, m)
			}
			if test.name == "lostAck" {
				if m.Status != "unknown" || sends != 1 {
					t.Fatal("missing ambiguous status")
				}
				if _, err := sender.SendImage(t.Context(), req, data); !errors.Is(err, model.ErrUnknown) || uploads != 1 || sends != 1 {
					t.Fatal("ambiguous send retried", err)
				}
			} else if m.Status != "failed" || sends != 0 {
				t.Fatal("pre-dispatch rejection not final")
			}
		})
	}
}

func TestRejectInvalidImageBeforeReservation(t *testing.T) {
	c, st := indexedFixture(t)
	c.onEvent(incoming(&waE2E.Message{Conversation: new("original")}))
	req := model.SendRequest{ChatID: peer.String(), Key: "photo"}
	sender := c.sink.(model.ImageSender)
	valid := outboundJPEG(t, 20, 20)
	for _, data := range [][]byte{nil, {}, []byte("not JPEG"), valid[:len(valid)/2], make([]byte, model.MaxImageBytes+1), outboundJPEG(t, model.MaxSendImageSide+1, 1)} {
		if _, err := sender.SendImage(t.Context(), req, data); !errors.Is(err, model.ErrInvalid) {
			t.Fatal("accepted invalid photo", err)
		}
	}
	req.Text = "\x1b[2J"
	if _, err := sender.SendImage(t.Context(), req, valid); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("accepted invalid caption", err)
	}
	page, err := st.Messages(t.Context(), model.MessageQuery{ChatID: req.ChatID})
	if err != nil || len(page.Items) != 1 {
		t.Fatal("invalid photo reserved", err)
	}
}
