package wa

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Model whatsmeow's two events for a peer reply. Parse each original using
// the same public parser as the real phone response handler.
func phoneReply(t *testing.T, c *Client, id string, copies ...*waWeb.WebMessageInfo) {
	t.Helper()
	response := &waE2E.PeerDataOperationRequestResponseMessage{
		StanzaID: &id, PeerDataOperationRequestType: waE2E.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND.Enum(),
	}
	for _, web := range copies {
		event, err := c.wa.ParseWebMessage(types.EmptyJID, web)
		if err != nil {
			t.Fatal(err)
		}
		event.UnavailableRequestID = id
		if !c.onEvent(event) {
			t.Fatal("phone copy was rejected by the event handler")
		}
	}
	msg := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type:                                    waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_RESPONSE_MESSAGE.Enum(),
		PeerDataOperationRequestResponseMessage: response,
	}}
	info := types.MessageInfo{MessageSource: types.MessageSource{Chat: owner, Sender: owner, IsFromMe: true}, ID: "answer", Timestamp: time.Now()}
	if !c.onEvent(&events.Message{Info: info, Message: msg, RawMessage: msg}) {
		t.Fatal("phone response was rejected by the event handler")
	}
}

func phonePhoto(m model.Message) *waWeb.WebMessageInfo {
	im := testImage()
	im.JPEGThumbnail = []byte("\xff\xd8\xffsmall")
	return &waWeb.WebMessageInfo{
		Key:              &waCommon.MessageKey{RemoteJID: &m.ChatID, ID: &m.ID, FromMe: &m.FromMe, Participant: &m.SenderID},
		MessageTimestamp: new(uint64(m.Timestamp)), Message: &waE2E.Message{ImageMessage: im},
	}
}

func TestRecoverVisibleMediaViaOwnPhone(t *testing.T) {
	for _, chat := range []types.JID{peer, room} {
		t.Run(chat.Server, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			c, st := indexedFixture(t)
			if err := c.wa.Store.LIDs.PutLIDMapping(ctx, peerLID, peer); err != nil {
				t.Fatal(err)
			}
			recovery := c.sink.(model.MediaRecovery)
			photo := model.Message{ID: "one", Kind: "image", Text: "[Imagen] local", Timestamp: sentAt, ChatID: chat.String(), SenderID: peer.String()}
			sticker := model.Message{ID: "two", Kind: "sticker", Text: "[Sticker]", Timestamp: sentAt + 1, ChatID: chat.String(), SenderID: owner.String(), FromMe: true}
			offscreen := photo
			offscreen.ID, offscreen.Timestamp = "old", sentAt-1
			if err := st.Apply(ctx, model.Batch{Messages: []model.Message{offscreen, photo, sticker}}); err != nil {
				t.Fatal(err)
			}
			read := func() []model.Message {
				t.Helper()
				page, err := st.Messages(ctx, model.MessageQuery{ChatID: chat.String()})
				if err != nil || len(page.Items) != 3 {
					t.Fatal("wrong message count", err)
				}
				return page.Items
			}
			old := read()
			before, _ := st.Chat(ctx, chat.String())
			var calls int
			api := c.api.(*syntheticAPI)
			api.send = func(ctx context.Context, to types.JID, payload *waE2E.Message, extra whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
				calls++
				op := payload.GetProtocolMessage().GetPeerDataOperationRequestMessage()
				keys := op.GetPlaceholderMessageResendRequest()
				if to != owner || !extra.Peer || extra.ID == "" || payload.GetConversation() != "" || op.GetPeerDataOperationRequestType() != waE2E.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND || len(keys) != 2 || op.GetHistorySyncOnDemandRequest() != nil {
					t.Fatal("must be a targeted protocol request to our own primary device")
				}
				imageKey, stickerKey := keys[0].GetMessageKey(), keys[1].GetMessageKey()
				remote, participant := peerLID.String(), ""
				if chat == room {
					remote, participant = chat.String(), peerLID.String()
				}
				if imageKey.GetRemoteJID() != remote || imageKey.GetParticipant() != participant || imageKey.GetID() != photo.ID || imageKey.GetFromMe() ||
					stickerKey.GetRemoteJID() != remote || !stickerKey.GetFromMe() || stickerKey.GetID() != sticker.ID || stickerKey.GetParticipant() != "" {
					t.Fatal("wrong address or IDs for visible items")
				}
				a, b := phonePhoto(photo), phonePhoto(sticker)
				a.Key, b.Key = imageKey, stickerKey
				b.Message = &waE2E.Message{StickerMessage: &waE2E.StickerMessage{PngThumbnail: []byte("\x89PNG\r\n\x1a\nthumb")}}
				// Responses can precede the server acknowledgement, and arrive in a different order.
				phoneReply(t, c, "another-request", phonePhoto(offscreen))
				phoneReply(t, c, extra.ID, b, a)
				return whatsmeow.SendResponse{ID: extra.ID}, nil
			}
			if err := recovery.RecoverMedia(ctx, old[1:]); err != nil {
				t.Fatal(err)
			}
			got := read()
			if !got[0].MediaMissing || got[1].MediaMissing || got[2].MediaMissing {
				t.Fatal("failed to restore only the visible rows")
			}
			for i, m := range got {
				m.MediaMissing = true
				if m != old[i] {
					t.Fatal("recovery edited the text or message metadata")
				}
			}
			after, _ := st.Chat(ctx, chat.String())
			if after.Unread != before.Unread || after.Timestamp != before.Timestamp || after.Preview != before.Preview {
				t.Fatal("phone reply changed chat metadata")
			}
			for _, m := range got[1:] {
				d, err := c.sink.(model.ImageSource).LoadImage(ctx, m, model.PreviewSize)
				if err != nil || len(d.Bytes) == 0 || d.CanDownload != (m.Kind == "image") {
					t.Fatal("missing local preview", err)
				}
			}
			if err := recovery.RecoverMedia(ctx, old[1:]); err != nil || calls != 1 {
				t.Fatal("stale frame queried the phone twice", err)
			}
			api.download = func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error) { return []byte("complete"), nil }
			d, err := c.sink.(model.ImageSource).LoadImage(ctx, got[1], model.FullSize)
			if err != nil || !bytes.Equal(d.Bytes, []byte("complete")) {
				t.Fatal("restored attachment cannot be opened", err)
			}
		})
	}
}

func TestRejectedPhoneCopiesNeverChangeHistory(t *testing.T) {
	c, st := indexedFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	m := model.Message{ID: "recover", Kind: "image", Text: "[Imagen]", Timestamp: sentAt, ChatID: room.String(), SenderID: peer.String()}
	if err := st.Apply(ctx, model.Batch{Messages: []model.Message{m}}); err != nil {
		t.Fatal(err)
	}
	m, err := st.Message(ctx, m.ChatID, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	lookup := c.sink.(model.MediaRecovery)
	api := c.api.(*syntheticAPI)
	for _, change := range []string{"empty", "different-id", "different-chat", "different-sender", "different-date", "different-kind", "once", "spoiler", "temporary", "restricted", "ignored", "cancel", "deleted"} {
		t.Run(change, func(t *testing.T) {
			callCtx, stop := context.WithCancel(ctx)
			defer stop()
			var requested string
			api.send = func(_ context.Context, to types.JID, payload *waE2E.Message, extra whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
				requested = extra.ID
				web := phonePhoto(m)
				switch change {
				case "empty":
					phoneReply(t, c, requested)
					return whatsmeow.SendResponse{ID: requested}, nil
				case "different-id":
					web.Key.ID = new("other")
				case "different-chat":
					web.Key.RemoteJID = new(peer.String())
				case "different-sender":
					web.Key.Participant = new(owner.String())
				case "different-date":
					web.MessageTimestamp = new(uint64(sentAt + 1))
				case "different-kind":
					web.Message = &waE2E.Message{StickerMessage: &waE2E.StickerMessage{PngThumbnail: []byte("\x89PNG\r\n\x1a\nother")}}
				case "once":
					web.Message.ImageMessage.ViewOnce = new(true)
				case "spoiler":
					web.Message = &waE2E.Message{SpoilerMessage: &waE2E.FutureProofMessage{Message: web.Message}}
				case "temporary":
					web.Message = &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: web.Message}}
				case "restricted":
					web.Message.LimitSharingMessage = &waE2E.FutureProofMessage{}
				case "ignored":
					web.Ignore = new(true)
				case "cancel":
					stop()
					return whatsmeow.SendResponse{ID: requested}, nil
				case "deleted":
					if err := st.Apply(ctx, model.Batch{Messages: []model.Message{tombstone(m.ChatID, m.ID, sentAt+5)}}); err != nil {
						t.Fatal(err)
					}
				}
				phoneReply(t, c, requested, web)
				return whatsmeow.SendResponse{ID: requested}, nil
			}
			err := lookup.RecoverMedia(callCtx, []model.Message{m})
			if requested == "" {
				t.Fatal("did not exercise the requested reply")
			}
			switch change {
			case "cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				phoneReply(t, c, requested, phonePhoto(m))
			case "deleted":
				if err != nil {
					t.Fatal(err)
				}
			default:
				if !errors.Is(err, model.ErrNotFound) {
					t.Fatal("accepted a mismatched reply", err)
				}
			}
			if _, err := st.Media(ctx, m); !errors.Is(err, model.ErrNotFound) {
				t.Fatal("unexpected media row", err)
			}
			page, err := st.Messages(ctx, model.MessageQuery{ChatID: m.ChatID})
			if err != nil || len(page.Items) != 1 || (change != "deleted" && !slices.Equal(page.Items, []model.Message{m})) || (change == "deleted" && page.Items[0].Kind != "deleted") {
				t.Fatal("replayed the message as a new event", err)
			}
		})
	}
}

func TestPhoneRecoveryRejectsStaleAndProtectedMessages(t *testing.T) {
	c, st := indexedFixture(t)
	ctx := t.Context()
	recovery := c.sink.(model.MediaRecovery)
	// The transport has no synthetic send handler. Any attempt to contact
	// the phone for one of these messages will fail the test immediately.
	m := model.Message{ID: "image-old", Kind: "image", Text: "[Imagen]", Timestamp: sentAt, ChatID: peer.String(), SenderID: peer.String()}
	if err := st.Apply(ctx, model.Batch{Messages: []model.Message{m}}); err != nil {
		t.Fatal(err)
	}
	m.MediaMissing = true
	unknown := m
	unknown.ID = "unrequested"
	phoneReply(t, c, "", phonePhoto(unknown))
	phoneReply(t, c, "unmatched", phonePhoto(unknown))
	if _, err := st.Message(ctx, m.ChatID, unknown.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("replayed an unsolicited message", err)
	}
	for _, change := range []func(*model.Message){
		func(x *model.Message) { x.Kind = "view_once" },
		func(x *model.Message) { x.Edited = true },
		func(x *model.Message) { x.MediaMissing = false },
		func(x *model.Message) { x.ID = "missing" },
		func(x *model.Message) { x.Timestamp++ },
		func(x *model.Message) { x.SenderID = owner.String() },
		func(x *model.Message) { x.ExpiresAt = sentAt + 1 },
		func(x *model.Message) { x.FromMe = true },
	} {
		item := m
		change(&item)
		_ = recovery.RecoverMedia(ctx, []model.Message{item})
	}
	if err := recovery.RecoverMedia(ctx, make([]model.Message, model.MaxMediaRecovery+1)); !errors.Is(err, model.ErrInvalid) {
		t.Fatal(err)
	}
	c.onEvent(&events.Disconnected{})
	if err := recovery.RecoverMedia(ctx, []model.Message{m}); !errors.Is(err, model.ErrOffline) {
		t.Fatal(err)
	}
	c.onEvent(&events.Connected{})
	if err := recovery.RecoverMedia(ctx, []model.Message{m}); !errors.Is(err, model.ErrSyncing) {
		t.Fatal(err)
	}
	c.onEvent(&events.OfflineSyncCompleted{})
	if err := st.Apply(ctx, model.Batch{Locked: map[string]bool{m.ChatID: true}}); err != nil {
		t.Fatal(err)
	}
	if err := recovery.RecoverMedia(ctx, []model.Message{m}); !errors.Is(err, model.ErrLocked) {
		t.Fatal(err)
	}
	c.onEvent(&events.LoggedOut{})
	if err := recovery.RecoverMedia(ctx, []model.Message{m}); !errors.Is(err, model.ErrUnlinked) {
		t.Fatal(err)
	}
}
