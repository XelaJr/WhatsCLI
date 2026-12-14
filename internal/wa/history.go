package wa

import (
	"slices"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// history imports in bounded transactions. Full history snapshots and
// live messages may overlap, so the index deduplicates on (chat, message).
func (c *Client) history(h *waHistorySync.HistorySync) bool {
	if h == nil {
		return true
	}
	b := model.Batch{History: true}
	checkpoint := func() bool {
		return c.ctx.Err() == nil && (size(&b) < batchSize || c.flush(&b))
	}
	for _, pair := range h.GetPhoneNumberToLidMappings() {
		c.resolve(&b, parseAddress(pair.GetLidJID()), parseAddress(pair.GetPnJID()))
		if !checkpoint() {
			return false
		}
	}
	for _, entry := range h.GetInlineContacts() {
		id := c.resolve(&b, parseAddress(entry.GetLidJID()), parseAddress(entry.GetPnJID()))
		if id.IsEmpty() {
			id = normalized(parseAddress(entry.GetPnJID()))
		}
		c.contact(&b, id, label{first(entry.GetFullName(), entry.GetFirstName()), 3})
		if !checkpoint() {
			return false
		}
	}
	for _, push := range h.GetPushnames() {
		id := c.resolve(&b, parseAddress(push.GetID()), types.EmptyJID)
		c.contact(&b, id, label{first(push.GetPushname()), 1})
		if !checkpoint() {
			return false
		}
	}
	for _, list := range [][]*waHistorySync.Conversation{
		h.GetOmittedConversationMetadata().GetConversations(), h.GetConversations(),
	} {
		for _, conversation := range list {
			id := normalized(parseAddress(conversation.GetID()))
			if id.IsEmpty() {
				continue
			}
			alt := parseAddress(conversation.GetLidJID())
			if id.Server == types.HiddenUserServer {
				alt = parseAddress(conversation.GetPnJID())
			}
			chat := c.resolve(&b, id, alt)
			limited := conversation.GetLimitSharing() || conversation.GetAcp2Setting().GetEnabled() || conversation.GetAcp2HistoryWithheld()
			if conversation.GetLocked() || limited {
				if conversation.GetLocked() {
					if b.Locked == nil {
						b.Locked = make(map[string]bool)
					}
					b.Locked[chat.String()] = true
				}
				if limited {
					restrict(&b, chat.String(), true)
				}
				if !checkpoint() {
					return false
				}
				continue
			}
			meta := c.historyChat(conversation, chat)
			b.Chats = append(b.Chats, meta)
			chatID := meta.ID
			var dmKnown label
			var dmDefault string
			if !meta.Group {
				dmKnown = c.book.lookup(chat)
				dmDefault = nameFromKnown(chat, dmKnown, meta.Name).name
			}
			// WhatsApp sends the newest message first. Keep equal-timestamp
			// items ordered with the oldest inserted first.
			for i, item := range slices.Backward(conversation.GetMessages()) {
				if !checkpoint() {
					return false
				}
				web := item.GetMessage()
				if web == nil || web.GetIgnore() || web.GetQuarantinedMessage() != nil {
					continue
				}
				if b.Messages == nil {
					b.Messages = make([]model.Message, 0, min(i+1, batchSize-size(&b)))
				}
				c.historyMessage(&b, web, id, chat, chatID, meta.Name, dmKnown, dmDefault)
			}
			if !checkpoint() {
				return false
			}
		}
	}
	if !c.flush(&b) {
		return false
	}
	switch h.GetSyncType() {
	case waHistorySync.HistorySync_INITIAL_BOOTSTRAP, waHistorySync.HistorySync_RECENT, waHistorySync.HistorySync_FULL:
		// A newly created account can have an empty history.
		c.update(func(*model.Status) { c.bootstrapDone = true })
	}
	return true
}

func (c *Client) historyMessage(b *model.Batch, web *waWeb.WebMessageInfo, id, chat types.JID, chatID, name string, dmKnown label, dmDefault string) {
	if id.Server == types.GroupServer || web.GetKey().GetFromMe() {
		// The original address determines how to resolve group members
		// and our own device aliases; merge only after parsing.
		if evt, err := c.wa.ParseWebMessage(id, web); err == nil {
			c.projectWithID(b, evt, chat, chatID, false, label{})
		}
		return
	}
	// Fast path for plain unwrapped incoming DM conversation messages: avoids
	// allocating/unwrapping a full transport event and per-message book locks.
	if raw := web.Message; raw != nil && raw.Conversation != nil && *raw.Conversation != "" &&
		raw.ExtendedTextMessage == nil && raw.MessageContextInfo == nil && raw.ProtocolMessage == nil &&
		raw.LimitSharingMessage == nil && raw.Acp2SettingMessage == nil &&
		raw.DeviceSentMessage == nil && raw.BotInvokeMessage == nil && raw.EphemeralMessage == nil &&
		raw.ViewOnceMessage == nil && raw.ViewOnceMessageV2 == nil && raw.ViewOnceMessageV2Extension == nil &&
		raw.SpoilerMessage == nil && raw.BotForwardedMessage == nil && raw.GroupMentionedMessage == nil &&
		raw.AudioStickerMessage == nil && raw.LottieStickerMessage == nil &&
		raw.DocumentWithCaptionMessage == nil && raw.EditedMessage == nil &&
		web.MessageStubType == nil &&
		web.EphemeralExpirationTimestamp == nil && web.EphemeralDuration == nil && web.EphemeralStartTimestamp == nil {
		mid := web.GetKey().GetID()
		ts := int64(web.GetMessageTimestamp())
		if chat.IsEmpty() || !validMessageID(mid) || ts <= 0 {
			return
		}
		senderName := dmDefault
		if dmKnown.priority < 3 {
			if push := web.GetPushName(); push != "" {
				if trimmed := first(push); trimmed != "" {
					senderName = trimmed
				}
			}
		}
		b.Messages = append(b.Messages, model.Message{
			ID:        mid,
			ChatID:    chatID,
			SenderID:  chatID,
			Sender:    senderName,
			Timestamp: ts,
			Kind:      "text",
			Text:      clipped(*raw.Conversation, model.MaxTextBytes),
		})
		return
	}
	// In an incoming DM the participant is always the peer. Keep this
	// common case on the stack instead of allocating a full transport
	// event for every item. UnwrapRaw still handles all privacy wrappers.
	evt := events.Message{SourceWebMsg: web, RawMessage: web.GetMessage()}
	evt.Info.Chat, evt.Info.Sender = chat, chat
	evt.Info.ID = web.GetKey().GetID()
	evt.Info.Timestamp = time.Unix(int64(web.GetMessageTimestamp()), 0)
	evt.Info.PushName = web.GetPushName()
	if evt.Info.PushName == "" {
		evt.Info.PushName = name
	}
	c.projectWithID(b, evt.UnwrapRaw(), chat, chatID, true, dmKnown)
}

func (c *Client) historyChat(conv *waHistorySync.Conversation, id types.JID) model.Chat {
	ts := timestamp(int64(conv.GetLastMsgTimestamp()), int64(conv.GetConversationTimestamp()))
	chat := model.Chat{
		ID: id.String(), Group: id.Server == types.GroupServer, Timestamp: ts,
		Unread: int(conv.GetUnreadCount()),
	}
	if conv.GetMarkedAsUnread() && chat.Unread == 0 {
		chat.Unread = 1
	}
	if conv.EphemeralExpiration != nil || conv.GetAfterReadDuration() > 0 {
		ttl := shorter(conv.GetEphemeralExpiration(), conv.GetAfterReadDuration())
		chat.Expiration = &ttl
		chat.TimerVersion = timestamp(conv.GetEphemeralSettingTimestamp(), 0)
	}
	name := first(conv.GetName(), conv.GetDisplayName(), conv.GetUsername())
	if chat.Group {
		if name != "" {
			chat.Name, chat.NamePriority = name, 2
		}
	} else {
		l := c.book.name(id, name)
		chat.Name, chat.NamePriority = l.name, l.priority
	}
	return chat
}
