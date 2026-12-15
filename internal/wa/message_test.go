package wa

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const sentAt = 1700000000

func incoming(body *waE2E.Message) *events.Message {
	return (&events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: peer, Sender: peer},
			ID:            "incoming-123", Timestamp: time.Unix(sentAt, 0), PushName: "Rosa",
		},
		RawMessage: body,
	}).UnwrapRaw()
}

func projected(t *testing.T, c *Client, e *events.Message) model.Message {
	t.Helper()
	var b model.Batch
	c.project(&b, e, e.Info.Chat)
	if len(b.Messages) != 1 {
		t.Fatalf("expected one projected message, got %d", len(b.Messages))
	}
	return b.Messages[0]
}

func TestMessageProjection(t *testing.T) {
	c, _ := fixture(t)
	for _, test := range []struct {
		kind  string
		m     *waE2E.Message
		value string
	}{
		{"text", &waE2E.Message{Conversation: new("café ☕")}, "café ☕"},
		{"text", &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: new("dos\nlíneas")}}, "dos\nlíneas"},
		{"image", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: new("perfil")}}, "[Imagen] perfil"},
		{"document", &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: new("pdf"), Caption: new("acta")}}, "[Documento] pdf acta"},
		{"video", &waE2E.Message{VideoMessage: &waE2E.VideoMessage{}}, "[Vídeo]"},
		{"audio", &waE2E.Message{AudioMessage: &waE2E.AudioMessage{PTT: new(true)}}, "[Nota de voz]"},
		{"audio", &waE2E.Message{AudioMessage: &waE2E.AudioMessage{}}, "[Audio]"},
		{"sticker", &waE2E.Message{StickerMessage: &waE2E.StickerMessage{}}, "[Sticker]"},
		{"contact", &waE2E.Message{ContactMessage: &waE2E.ContactMessage{Vcard: new("private")}}, "[Contacto]"},
		{"location", &waE2E.Message{LocationMessage: &waE2E.LocationMessage{Name: new("private")}}, "[Ubicación]"},
		{"event", &waE2E.Message{EventMessage: &waE2E.EventMessage{Name: new("Partido")}}, "[Evento] Partido"},
		{"poll", &waE2E.Message{PollCreationMessageV3: &waE2E.PollCreationMessage{Name: new("¿Cuándo?")}}, "[Encuesta] ¿Cuándo?"},
	} {
		t.Run(test.kind, func(t *testing.T) {
			m := projected(t, c, incoming(test.m))
			if m.Kind != test.kind || m.Text != test.value || m.FromMe || m.SenderID != peer.String() || m.Sender != "Rosa" ||
				m.ChatID != peer.String() || m.Timestamp != sentAt || m.ID != "incoming-123" {
				t.Fatalf("unexpected projection: %+v", m)
			}
		})
	}
}

func TestPrivateContentOmitted(t *testing.T) {
	c, _ := fixture(t)
	wrap := &waE2E.FutureProofMessage{Message: &waE2E.Message{Conversation: new("private")}}
	for _, payload := range []*waE2E.Message{
		{ViewOnceMessage: wrap}, {ViewOnceMessageV2: wrap}, {ViewOnceMessageV2Extension: wrap},
		{SpoilerMessage: wrap}, {EphemeralMessage: wrap},
		{ImageMessage: &waE2E.ImageMessage{Caption: new("private"), ViewOnce: new(true)}},
		{VideoMessage: &waE2E.VideoMessage{Caption: new("private"), ViewOnce: new(true)}},
		{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: new("private"), ViewOnce: new(true)}},
		{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: new("visible"), ContextInfo: &waE2E.ContextInfo{
			StanzaID: new("id"), QuotedMessage: wrap.Message,
		}}},
	} {
		m := projected(t, c, incoming(payload))
		if strings.Contains(m.Text, "private") || (m.Text == "visible" && m.ReplyTo != "id") {
			t.Fatalf("unexpected projection: %+v", m)
		}
	}
}

func TestEarliestExpiryAndTimerSetting(t *testing.T) {
	c, sink := fixture(t)
	e := incoming(&waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: new("solo un rato"),
			ContextInfo: &waE2E.ContextInfo{
				Expiration: new(uint32(86400)), AfterReadDuration: new(uint32(120)),
			},
		},
	}}})
	m := projected(t, c, e)
	if m.Kind != "text" || m.ExpiresAt != sentAt+120 {
		t.Fatalf("shorter expiration not preserved: %+v", m)
	}
	e.SourceWebMsg = &waWeb.WebMessageInfo{
		EphemeralDuration: new(uint32(60)), EphemeralStartTimestamp: new(uint64(sentAt - 10)),
	}
	if m := projected(t, c, e); m.ExpiresAt != sentAt+50 {
		t.Fatalf("wrong history time: %+v", m)
	}
	e.SourceWebMsg.EphemeralExpirationTimestamp = new(uint64(sentAt+20) * 1000)
	if m := projected(t, c, e); m.ExpiresAt != sentAt+20 {
		t.Fatalf("ignored explicit expiration: %+v", m)
	}
	for i, ttl := range []uint32{3600, 0} {
		c.onEvent(incoming(&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum(), EphemeralExpiration: &ttl,
			EphemeralSettingTimestamp: new(int64(sentAt * 1000)),
		}}))
		chat := sink.batches[i].Chats[0]
		if chat.Expiration == nil || *chat.Expiration != ttl || chat.TimerVersion != sentAt {
			t.Fatal("configured timer was lost")
		}
	}
}

func TestEditsAndRevocationsUseOriginalIDAndVerifiedSender(t *testing.T) {
	c, _ := fixture(t)
	edit := c.wa.BuildEdit(room, "target", &waE2E.Message{Conversation: new("texto editado")})
	event := incoming(edit)
	event.Info.Chat = room
	if m := projected(t, c, event); m.ID != "target" || !m.Edited || m.Text != "texto editado" || m.SenderID != peer.String() {
		t.Fatalf("incorrect live edit: %+v", m)
	}
	web, err := c.wa.ParseWebMessage(room, &waWeb.WebMessageInfo{
		Message: edit, MessageTimestamp: new(uint64(sentAt)),
		Key: &waCommon.MessageKey{ID: new("edit-envelope"), Participant: new(peer.String())},
	})
	if err != nil {
		t.Fatal(err)
	}
	if m := projected(t, c, web); m.ID != "target" || !m.Edited || m.Text != "texto editado" || m.SenderID != peer.String() {
		t.Fatalf("incorrect history edit: %+v", m)
	}
	revoke := incoming(&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(),
		Key:  &waCommon.MessageKey{ID: new("target"), FromMe: new(true), Participant: new(owner.String()), RemoteJID: new(room.String())},
	}})
	m := projected(t, c, revoke)
	if m.Kind != "deleted" || m.ID != "target" || m.FromMe || m.SenderID != peer.String() || m.ChatID != peer.String() {
		t.Fatalf("trusted embedded target over verified envelope: %+v", m)
	}
	revoke.Info.Chat = room
	revoke.Info.Edit = types.EditAttributeAdminRevoke
	if m := projected(t, c, revoke); m.SenderID != "" || m.Kind != "deleted" {
		t.Fatalf("incorrect group admin deletion: %+v", m)
	}
}

func TestBuildTextDoesNotCrossChatsOrProlongQuotes(t *testing.T) {
	c, _ := fixture(t)
	text := model.Message{ChatID: room.String(), Text: "Respuesta", ID: c.NewMessageID()}
	plain, err := c.buildText(t.Context(), text, nil, 0)
	if err != nil || plain.GetConversation() != text.Text || plain.GetExtendedTextMessage() != nil {
		t.Fatal("wrong plain text payload")
	}
	text.ReplyTo = "original"
	original := &model.Message{ChatID: room.String(), ID: "original", SenderID: peer.String(), Kind: "text", Text: "Hola"}
	payload, err := c.buildText(t.Context(), text, original, 86400)
	info := payload.GetExtendedTextMessage().GetContextInfo()
	if err != nil || info.GetExpiration() != 86400 || info.GetParticipant() != peer.String() ||
		info.GetStanzaID() != original.ID || info.GetQuotedMessage().GetConversation() != "Hola" {
		t.Fatalf("bad reply: %v", err)
	}
	original.FromMe = true
	original.SenderID = ""
	original.ExpiresAt = time.Now().Add(time.Hour).Unix()
	payload, err = c.buildText(t.Context(), text, original, 0)
	info = payload.GetExtendedTextMessage().GetContextInfo()
	if err != nil || info.GetParticipant() != owner.String() || info.GetQuotedMessage().GetConversation() != "" {
		t.Fatal("expired or expiring content copied")
	}
	for _, invalid := range []*model.Message{
		nil,
		{ChatID: peer.String(), ID: "original", FromMe: true},
		{ChatID: room.String(), ID: "other", FromMe: true},
		{ChatID: room.String(), ID: "original", SenderID: peer.String(), Kind: "deleted"},
		{ChatID: room.String(), ID: "original", SenderID: "bad-id"},
		{ChatID: room.String(), ID: "original", ExpiresAt: 123, FromMe: true},
	} {
		if _, err := c.buildText(t.Context(), text, invalid, 0); err == nil {
			t.Fatal("invalid reply accepted")
		}
	}
}

func TestAddressValidationAndBounds(t *testing.T) {
	for _, raw := range []string{
		"@lid", "1234", "0@s.whatsapp.net", "100@broadcast", "status@broadcast",
		"123@newsletter", "123@lid@extra", "1234:256@lid", "1.1:42@s.whatsapp.net",
		"123@lid\x00", "+3467@s.whatsapp.net", "1234-@g.us", "x-y@g.us",
	} {
		if j := parseAddress(raw); isChat(j) {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, raw := range []string{peer.String(), peerLID.String(), room.String(), "123456789@g.us"} {
		if j := parseAddress(raw); !isChat(j) {
			t.Errorf("rejected %q", raw)
		}
	}
	for _, id := range []string{"", "\x1b[0m", "newline\n", strings.Repeat("X", 257)} {
		if validMessageID(id) {
			t.Errorf("accepted ID %q", id)
		}
	}
	m := strings.Repeat("👍", model.MaxTextBytes)
	got := clipped(m, model.MaxTextBytes)
	if !utf8.ValidString(got) || len(got) > model.MaxTextBytes || !strings.HasSuffix(got, "…") {
		t.Fatal("invalid truncated UTF-8")
	}
}

func historicalItems(count int) []*waHistorySync.HistorySyncMsg {
	items := make([]*waHistorySync.HistorySyncMsg, count)
	for i := range count {
		items[i] = &waHistorySync.HistorySyncMsg{Message: &waWeb.WebMessageInfo{
			Key:              &waCommon.MessageKey{ID: new(fmt.Sprintf("history-%d", count-i))},
			MessageTimestamp: new(uint64(sentAt + count - i)),
			Message:          &waE2E.Message{Conversation: new("Hola, ¿qué tal?")},
		}}
	}
	return items
}

func BenchmarkHistory1000(b *testing.B) {
	c, sink := fixture(b)
	history := &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{
		{ID: new(peer.String()), Messages: historicalItems(1000)},
	}}
	b.ReportAllocs()
	for b.Loop() {
		sink.batches = sink.batches[:0]
		c.history(history)
	}
}

func BenchmarkHistory1000FromMe(b *testing.B) {
	c, sink := fixture(b)
	items := historicalItems(1000)
	for _, it := range items {
		it.Message.Key.FromMe = new(true)
		it.Message.Status = waWeb.WebMessageInfo_READ.Enum()
	}
	history := &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{
		{ID: new(peer.String()), Messages: items},
	}}
	b.ReportAllocs()
	for b.Loop() {
		sink.batches = sink.batches[:0]
		c.history(history)
	}
}

func BenchmarkHistory1000Group(b *testing.B) {
	c, sink := fixture(b)
	members := []string{
		peer.String(),
		"12025550101@s.whatsapp.net",
		"12025550102@s.whatsapp.net",
		"12025550103@s.whatsapp.net",
	}
	items := historicalItems(1000)
	for i, it := range items {
		p := members[i%len(members)]
		it.Message.Key.Participant = &p
	}
	history := &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{
		{ID: new(room.String()), Messages: items},
	}}
	b.ReportAllocs()
	for b.Loop() {
		sink.batches = sink.batches[:0]
		c.history(history)
	}
}
