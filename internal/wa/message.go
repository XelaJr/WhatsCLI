package wa

import (
	"strings"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// project extracts a small subset of an incoming payload. Never serialize
// whole protobufs: they may carry keys, thumbnails, private quoted messages,
// download URLs and other metadata that do not belong in the message index.
func (c *Client) project(b *model.Batch, evt *events.Message, chat types.JID) {
	if chat.IsEmpty() {
		return
	}
	c.projectWithID(b, evt, chat, chat.User+"@"+chat.Server, false, label{})
}

func (c *Client) projectWithID(b *model.Batch, evt *events.Message, chat types.JID, id string, hasKnown bool, known label) {
	info := &evt.Info
	if chat.IsEmpty() || !validMessageID(info.ID) || info.Timestamp.Unix() <= 0 {
		return
	}
	body := evt.Message
	// Clearing a restriction is accepted only from a new, explicit setting
	// sent by our own device. An older sync or a peer's message must not
	// make this chat readable to an agent again.
	if !b.History && info.IsFromMe && removesRestriction(body) {
		restrict(b, id, false)
		return
	}
	if restricted(body) || (evt.RawMessage != body && restricted(evt.RawMessage)) {
		restrict(b, id, true)
		return
	}
	if evt.SourceWebMsg.GetMessageStubType() == waWeb.WebMessageInfo_REVOKE {
		b.Messages = append(b.Messages, tombstone(id, info.ID, info.Timestamp.Unix()))
		return
	}
	// ParseWebMessage unwraps edits automatically in historical messages.
	// Live edits still have a ProtocolMessage carrying the target ID.
	protocol := body.GetProtocolMessage()
	if protocol == nil && evt.SourceWebMsg != nil && body != evt.RawMessage {
		p := events.UnwrapMessage(evt.RawMessage).GetProtocolMessage()
		if p.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT {
			protocol = p
		}
	}
	m := model.Message{ID: info.ID, ChatID: id, FromMe: info.IsFromMe, Timestamp: info.Timestamp.Unix()}
	if protocol != nil {
		switch protocol.GetType() {
		case waE2E.ProtocolMessage_EPHEMERAL_SETTING, waE2E.ProtocolMessage_EPHEMERAL_SYNC_RESPONSE:
			ttl := shorter(protocol.GetEphemeralExpiration(), protocol.GetAfterReadDuration())
			b.Chats = append(b.Chats, model.Chat{
				ID: id, Group: chat.Server == types.GroupServer, Expiration: &ttl,
				TimerVersion: timestamp(protocol.GetEphemeralSettingTimestamp(), m.Timestamp),
			})
			return
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			m.Edited = true
			m.ID = protocol.GetKey().GetID()
			m.Timestamp = timestamp(protocol.GetTimestampMS(), m.Timestamp)
			body = protocol.GetEditedMessage()
			if restricted(body) {
				restrict(b, id, true)
				return
			}
		case waE2E.ProtocolMessage_REVOKE:
			m.ID = protocol.GetKey().GetID()
			m.Kind = "deleted"
		default:
			return
		}
		if !validMessageID(m.ID) {
			return
		}
	}
	sender := chat
	m.SenderID = id
	if info.IsFromMe || chat.Server == types.GroupServer || info.Sender.ToNonAD() != info.Chat.ToNonAD() {
		sender = c.resolve(b, info.Sender, info.SenderAlt)
		if sender.IsEmpty() || sender.Server == types.GroupServer {
			return
		}
		m.SenderID = sender.User + "@" + sender.Server
	}
	if m.FromMe {
		m.Sender = "Tú"
		m.Status = sentStatus(evt.SourceWebMsg)
	} else if hasKnown && sender == chat {
		m.Sender = nameFromKnown(sender, known, info.PushName).name
	} else {
		m.Sender = c.book.name(sender, info.PushName).name
	}
	if m.Kind == "deleted" {
		// The admin-revoke marker comes from the authenticated outer
		// envelope. Never trust a participant named inside the payload.
		if info.Edit == types.EditAttributeAdminRevoke && chat.Server == types.GroupServer {
			m.SenderID = ""
		}
		b.Messages = append(b.Messages, m)
		return
	}
	kind, text, ctx := content(body)
	switch {
	case evt.IsViewOnce || singleView(body):
		kind, text = "view_once", "[Ver una vez en el móvil]"
	case evt.IsSpoiler || body.GetSpoilerMessage() != nil:
		kind, text = "spoiler", "[Contenido oculto]"
	case kind == "":
		return
	case validMessageID(ctx.GetStanzaID()):
		m.ReplyTo = ctx.GetStanzaID()
	}
	m.ExpiresAt = expiry(evt, ctx)
	if m.ExpiresAt == 0 && (evt.IsEphemeral || body.GetEphemeralMessage() != nil ||
		evt.SourceWebMsg.GetEphemeralStartTimestamp() > 0) {
		// An unknown TTL must never turn a disappearing message permanent.
		kind, text, m.ReplyTo = "ephemeral", "[Mensaje temporal en el móvil]", ""
	}
	m.Kind, m.Text = kind, clipped(text, model.MaxTextBytes)
	// Decide eligibility only after applying all privacy wrappers. Never
	// descend into quoted messages or store media from a mutation.
	if !m.Edited {
		switch kind {
		case "image":
			im := body.GetImageMessage()
			m.Media = previewSource(im.GetJPEGThumbnail(), im)
		case "sticker":
			st := body.GetStickerMessage()
			m.Media = previewSource(st.GetPngThumbnail(), st)
		}
	}
	if !b.History && !m.Edited {
		chatInfo := model.Chat{ID: id, Group: chat.Server == types.GroupServer}
		if !chatInfo.Group {
			var push string
			if !m.FromMe {
				push = info.PushName
			}
			name := c.book.name(chat, push)
			chatInfo.Name, chatInfo.NamePriority = name.name, name.priority
		}
		if ttl := shorter(ctx.GetExpiration(), ctx.GetAfterReadDuration()); ttl > 0 {
			chatInfo.Expiration = &ttl
			chatInfo.TimerVersion = timestamp(ctx.GetEphemeralSettingTimestamp(), m.Timestamp)
		}
		b.Chats = append(b.Chats, chatInfo)
	}
	b.Messages = append(b.Messages, m)
}

func tombstone(chat, id string, ts int64) model.Message {
	return model.Message{ID: id, ChatID: chat, Kind: "deleted", Timestamp: ts}
}

// A positive limit from either the phone's history or the message envelope
// takes precedence over a longer or missing one.
func shorter(a, b uint32) uint32 {
	if a == 0 || (b > 0 && b < a) {
		return b
	}
	return a
}

func timestamp(ts, fallback int64) int64 {
	if ts <= 0 {
		return fallback
	}
	if ts >= 1e11 {
		return ts / 1000
	}
	return ts
}

func expiry(e *events.Message, ctx *waE2E.ContextInfo) int64 {
	web := e.SourceWebMsg
	until := timestamp(int64(web.GetEphemeralExpirationTimestamp()), 0)
	ttl := shorter(web.GetEphemeralDuration(), shorter(ctx.GetExpiration(), ctx.GetAfterReadDuration()))
	if ttl != 0 {
		start := min(e.Info.Timestamp.Unix(), timestamp(int64(web.GetEphemeralStartTimestamp()), e.Info.Timestamp.Unix()))
		if candidate := start + int64(ttl); until == 0 || candidate < until {
			until = candidate
		}
	}
	return until
}

func sentStatus(web *waWeb.WebMessageInfo) string {
	if web != nil && web.Status != nil {
		switch web.GetStatus() {
		case waWeb.WebMessageInfo_READ, waWeb.WebMessageInfo_PLAYED:
			return "read"
		case waWeb.WebMessageInfo_DELIVERY_ACK:
			return "delivered"
		case waWeb.WebMessageInfo_ERROR:
			return "failed"
		case waWeb.WebMessageInfo_PENDING:
			return "unknown"
		}
	}
	return "sent"
}

func restricted(m *waE2E.Message) bool {
	meta := m.GetMessageContextInfo()
	protocol := m.GetProtocolMessage()
	return meta.GetLimitSharing().GetSharingLimited() || meta.GetLimitSharingV2().GetSharingLimited() ||
		meta.GetAcp2Setting().GetEnabled() || protocol.GetLimitSharing().GetSharingLimited() ||
		protocol.GetAcp2Setting().GetEnabled() || m.GetLimitSharingMessage() != nil || m.GetAcp2SettingMessage() != nil
}

func removesRestriction(m *waE2E.Message) bool {
	if wrapped := m.GetLimitSharingMessage().GetMessage(); wrapped != nil {
		m = wrapped
	} else if wrapped := m.GetAcp2SettingMessage().GetMessage(); wrapped != nil {
		m = wrapped
	}
	p := m.GetProtocolMessage()
	switch p.GetType() {
	case waE2E.ProtocolMessage_LIMIT_SHARING:
		s := p.GetLimitSharing()
		return s != nil && s.SharingLimited != nil && !s.GetSharingLimited()
	case waE2E.ProtocolMessage_ACP2_SETTING:
		s := p.GetAcp2Setting()
		return s != nil && s.Enabled != nil && !s.GetEnabled()
	default:
		return false
	}
}

func singleView(m *waE2E.Message) bool {
	return m.GetViewOnceMessage() != nil || m.GetViewOnceMessageV2() != nil || m.GetViewOnceMessageV2Extension() != nil ||
		m.GetExtendedTextMessage().GetViewOnce() || m.GetImageMessage().GetViewOnce() || m.GetVideoMessage().GetViewOnce() ||
		m.GetAudioMessage().GetViewOnce() || m.GetPtvMessage().GetViewOnce() || m.GetInstantImageMessage() != nil || m.GetInstantVideoMessage() != nil
}

func caption(label, text string) string {
	if text = strings.TrimSpace(text); text != "" {
		return label + " " + clipped(text, model.MaxTextBytes)
	}
	return label
}

// Only the displayed item's context is used for replies. Quoted payloads are
// deliberately left untouched so a reply cannot resurrect a deleted original.
func content(m *waE2E.Message) (string, string, *waE2E.ContextInfo) {
	if m == nil {
		return "", "", nil
	}
	if e := m.ExtendedTextMessage; e != nil {
		return "text", e.GetText(), e.GetContextInfo()
	}
	if m.Conversation != nil && *m.Conversation != "" {
		return "text", *m.Conversation, nil
	}
	switch {
	case m.ImageMessage != nil:
		im := m.ImageMessage
		return "image", caption("[Imagen]", im.GetCaption()), im.GetContextInfo()
	case m.VideoMessage != nil:
		v := m.VideoMessage
		return "video", caption("[Vídeo]", v.GetCaption()), v.GetContextInfo()
	case m.PtvMessage != nil:
		return "video", "[Vídeo corto]", m.PtvMessage.GetContextInfo()
	case m.DocumentMessage != nil:
		f := m.DocumentMessage
		return "document", caption(caption("[Documento]", f.GetFileName()), f.GetCaption()), f.GetContextInfo()
	case m.AudioMessage != nil:
		a := m.AudioMessage
		if a.GetPTT() {
			return "audio", "[Nota de voz]", a.GetContextInfo()
		}
		return "audio", "[Audio]", a.GetContextInfo()
	case m.StickerMessage != nil:
		return "sticker", "[Sticker]", m.StickerMessage.GetContextInfo()
	case m.LocationMessage != nil:
		return "location", "[Ubicación]", m.LocationMessage.GetContextInfo()
	case m.LiveLocationMessage != nil:
		return "location", "[Ubicación en tiempo real]", m.LiveLocationMessage.GetContextInfo()
	case m.ContactMessage != nil:
		return "contact", "[Contacto]", m.ContactMessage.GetContextInfo()
	case m.ContactsArrayMessage != nil:
		return "contact", "[Contactos]", m.ContactsArrayMessage.GetContextInfo()
	case m.EventMessage != nil:
		e := m.EventMessage
		return "event", caption("[Evento]", e.GetName()), e.GetContextInfo()
	case m.GroupInviteMessage != nil:
		return "invite", "[Invitación a un grupo]", m.GroupInviteMessage.GetContextInfo()
	case m.ButtonsResponseMessage != nil:
		e := m.ButtonsResponseMessage
		return "text", e.GetSelectedDisplayText(), e.GetContextInfo()
	case m.ListResponseMessage != nil:
		e := m.ListResponseMessage
		return "text", e.GetTitle(), e.GetContextInfo()
	}
	var poll *waE2E.PollCreationMessage
	switch {
	case m.PollCreationMessage != nil:
		poll = m.PollCreationMessage
	case m.PollCreationMessageV2 != nil:
		poll = m.PollCreationMessageV2
	case m.PollCreationMessageV3 != nil:
		poll = m.PollCreationMessageV3
	case m.PollCreationMessageV5 != nil:
		poll = m.PollCreationMessageV5
	case m.PollCreationMessageV6 != nil:
		poll = m.PollCreationMessageV6
	}
	if poll != nil {
		return "poll", caption("[Encuesta]", poll.GetName()), poll.GetContextInfo()
	}
	// Ignore sender-key distributions, opaque service traffic, reactions
	// and votes; none are independent chat messages.
	return "", "", nil
}
