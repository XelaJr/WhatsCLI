package wa

import (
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
		return c.ctx.Err() == nil && (!batchFull(&b) || c.flush(&b))
	}
	var ownPNID string
	ownPNResolved := false
	getOwnPNID := func() string {
		if !ownPNResolved {
			ownPNResolved = true
			if c.wa != nil && c.wa.Store != nil {
				if ownPN := normalized(c.wa.Store.GetJID()); ownPN.Server == types.DefaultUserServer {
					ownPNID = ownPN.User + "@" + ownPN.Server
				}
			}
		}
		return ownPNID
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
			var dmKnown label
			if id.Server != types.GroupServer {
				dmKnown = c.book.lookup(chat)
			}
			meta := c.historyChat(conversation, chat, dmKnown)
			b.Chats = append(b.Chats, meta)
			chatID := meta.ID
			chatOK := !chat.IsEmpty()
			dmDefault := meta.Name
			isGroup := id.Server == types.GroupServer
			var participants map[string]resolvedParticipant
			// WhatsApp sends the newest message first. Keep equal-timestamp
			// items ordered with the oldest inserted first.
			msgs := conversation.GetMessages()
			for i := len(msgs) - 1; i >= 0; i-- {
				if batchFull(&b) {
					if !c.flush(&b) {
						return false
					}
				} else if i&63 == 0 && c.ctx.Err() != nil {
					return false
				}
				web := msgs[i].GetMessage()
				if web == nil || web.GetIgnore() || web.GetQuarantinedMessage() != nil {
					continue
				}
				if b.Messages == nil {
					b.Messages = make([]model.Message, 0, min(i+1, batchSize))
				}
				// Inline fast path for plain unwrapped Conversation messages
				// (incoming DM, outgoing FromMe, and incoming group via participant cache).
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
					key := web.Key
					fromMe := key != nil && key.FromMe != nil && *key.FromMe
					mid := ""
					if key != nil && key.ID != nil {
						mid = *key.ID
					}
					var ts int64
					if web.MessageTimestamp != nil {
						ts = int64(*web.MessageTimestamp)
					}
					if !fromMe && !isGroup {
						if chatOK && validMessageID(mid) && ts > 0 {
							senderName := dmDefault
							if dmKnown.priority < 3 && web.PushName != nil && *web.PushName != "" {
								if trimmed := first(*web.PushName); trimmed != "" {
									senderName = trimmed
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
						}
						continue
					}
					if fromMe {
						if id.Server != types.HiddenUserServer && web.GetOriginalSelfAuthorUserJIDString() == "" {
							if own := getOwnPNID(); own != "" {
								if chatOK && validMessageID(mid) && ts > 0 {
									b.Messages = append(b.Messages, model.Message{
										ID:        mid,
										ChatID:    chatID,
										SenderID:  own,
										Sender:    "Tú",
										FromMe:    true,
										Timestamp: ts,
										Kind:      "text",
										Text:      clipped(*raw.Conversation, model.MaxTextBytes),
										Status:    sentStatus(web),
									})
								}
								continue
							}
						}
					} else {
						// Incoming group message fast path via per-conversation participant cache.
						rawParticipant := web.GetParticipant()
						if rawParticipant == "" && key != nil && key.Participant != nil {
							rawParticipant = *key.Participant
						}
						if rawParticipant == "" {
							continue
						}
						p, ok := participants[rawParticipant]
						if !ok {
							if participants == nil {
								participants = make(map[string]resolvedParticipant, 16)
							}
							if parsed, err := types.ParseJID(rawParticipant); err == nil {
								if sender := c.resolve(&b, parsed, types.EmptyJID); !sender.IsEmpty() && sender.Server != types.GroupServer {
									known := c.book.lookup(sender)
									p = resolvedParticipant{
										valid:     true,
										senderID:  sender.User + "@" + sender.Server,
										known:     known,
										defaultNm: nameFromKnown(sender, known, "").name,
									}
								}
							}
							participants[rawParticipant] = p
						}
						if p.valid && chatOK && validMessageID(mid) && ts > 0 {
							senderName := p.defaultNm
							if p.known.priority < 3 && web.PushName != nil && *web.PushName != "" {
								if trimmed := first(*web.PushName); trimmed != "" {
									senderName = trimmed
								}
							}
							b.Messages = append(b.Messages, model.Message{
								ID:        mid,
								ChatID:    chatID,
								SenderID:  p.senderID,
								Sender:    senderName,
								Timestamp: ts,
								Kind:      "text",
								Text:      clipped(*raw.Conversation, model.MaxTextBytes),
							})
						}
						continue
					}
				}
				c.historyMessageSlow(&b, web, id, chat, chatID, meta.Name, dmKnown)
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

type resolvedParticipant struct {
	valid     bool
	senderID  string
	known     label
	defaultNm string
}

func (c *Client) historyMessageSlow(b *model.Batch, web *waWeb.WebMessageInfo, id, chat types.JID, chatID, name string, dmKnown label) {
	if id.Server == types.GroupServer || web.GetKey().GetFromMe() {
		// The original address determines how to resolve group members
		// and our own device aliases; merge only after parsing.
		if evt, err := c.wa.ParseWebMessage(id, web); err == nil {
			c.projectWithID(b, evt, chat, chatID, false, label{})
		}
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

func (c *Client) historyChat(conv *waHistorySync.Conversation, id types.JID, known label) model.Chat {
	ts := timestamp(int64(conv.GetLastMsgTimestamp()), int64(conv.GetConversationTimestamp()))
	var chatID string
	if !id.IsEmpty() {
		chatID = id.User + "@" + id.Server
	}
	chat := model.Chat{
		ID: chatID, Group: id.Server == types.GroupServer, Timestamp: ts,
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
		l := nameFromKnown(id, known, name)
		chat.Name, chat.NamePriority = l.name, l.priority
	}
	return chat
}
