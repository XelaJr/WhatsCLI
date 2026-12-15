package wa

import (
	"context"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type mediaRequest struct {
	id      string
	replies chan *events.Message
}

// whatsmeow dispatches the authenticated phone's original messages first,
// then the peer envelope (even for an empty answer). Never pass a replay to
// the normal message writer, including after scrolling away or a restart.
func (c *Client) mediaResponse(e *events.Message) bool {
	id := e.UnavailableRequestID
	item := e
	if id == "" {
		// The live event handler only receives parsed WebMessageInfo
		// copies from phone replies. Imports use historyMessage directly.
		// A malformed reply without a request ID is not a new message.
		if e.SourceWebMsg != nil {
			return true
		}
		resp := e.Message.GetProtocolMessage().GetPeerDataOperationRequestResponseMessage()
		if resp == nil || resp.GetPeerDataOperationRequestType() != waE2E.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND {
			return false
		}
		if !e.Info.IsFromMe || e.Info.Sender.Device != 0 {
			return true
		}
		id, item = resp.GetStanzaID(), nil
	}
	if req := c.mediaRequest.Load(); req != nil && req.id == id {
		select {
		case req.replies <- item:
		default: // duplicate or oversized response, never stall the event loop
		}
	}
	return true
}

// The index prefers phone numbers. Use the linked device's trusted LID
// mapping when constructing message keys for the phone's local database.
func (c *Client) mediaAddress(ctx context.Context, jid types.JID) types.JID {
	if jid.Server == types.DefaultUserServer && c.book.lids != nil {
		if lid, err := c.book.lids.GetLIDForPN(ctx, jid); err == nil && lid.Server == types.HiddenUserServer && isChat(lid) {
			return lid
		}
	}
	return jid
}

// RequestMedia asks only our primary device for the original envelopes
// of the listed messages. No range of history or media reupload is requested.
func (c *Client) RequestMedia(ctx context.Context, items []model.Message) (map[string]*model.Media, error) {
	if len(items) == 0 || len(items) > model.MaxMediaRecovery {
		return nil, model.ErrInvalid
	}
	ctx, end, err := c.begin(ctx, c.recoveries)
	if err != nil {
		return nil, err
	}
	defer end()
	own := c.wa.Store.GetJID().ToNonAD()
	chat := parseAddress(items[0].ChatID)
	if !isChat(own) || own.Server != types.DefaultUserServer || !isChat(chat) {
		return nil, model.ErrInvalid
	}
	target := c.mediaAddress(ctx, chat)
	var senderCache map[types.JID]types.JID
	expected := make(map[string]model.Message, len(items))
	var payload *waE2E.Message
	for _, m := range items {
		if !m.MissingImage() || m.ChatID != items[0].ChatID || !validMessageID(m.ID) ||
			m.Timestamp <= 0 || (m.ExpiresAt > 0 && m.ExpiresAt <= time.Now().Unix()) {
			return nil, model.ErrInvalid
		}
		if _, exists := expected[m.ID]; exists {
			continue
		}
		var sender types.JID
		if !m.FromMe {
			sender = parseAddress(m.SenderID)
			if !isChat(sender) || sender.Server == types.GroupServer || (chat.Server != types.GroupServer && sender != chat) {
				return nil, model.ErrInvalid
			}
			if sender == chat {
				sender = target
			} else if resolved, ok := senderCache[sender]; ok {
				sender = resolved
			} else {
				resolved = c.mediaAddress(ctx, sender)
				if senderCache == nil {
					senderCache = make(map[types.JID]types.JID, len(items))
				}
				senderCache[sender] = resolved
				sender = resolved
			}
		}
		part := c.wa.BuildUnavailableMessageRequest(target, sender, m.ID)
		keys := part.ProtocolMessage.PeerDataOperationRequestMessage.PlaceholderMessageResendRequest
		if len(keys) != 1 || keys[0].GetMessageKey().GetFromMe() != m.FromMe {
			return nil, model.ErrInvalid
		}
		if payload == nil {
			payload = part
		} else {
			op := payload.ProtocolMessage.PeerDataOperationRequestMessage
			op.PlaceholderMessageResendRequest = append(op.PlaceholderMessageResendRequest, keys...)
		}
		expected[m.ID] = m
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.state.Load().Synced {
		return nil, model.ErrSyncing
	}
	// Same destination and Peer flag as SendPeerMessage. Reserve the ID
	// before sending so a phone response can race the server's acknowledgement.
	req := &mediaRequest{id: c.wa.GenerateMessageID(), replies: make(chan *events.Message, len(items)+1)}
	c.mediaRequest.Store(req)
	defer c.mediaRequest.Store(nil)
	ack, err := c.api.SendMessage(ctx, own, payload, whatsmeow.SendRequestExtra{ID: req.id, Peer: true, Timeout: 5 * time.Second})
	if err != nil || ack.ID != req.id {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, model.ErrUnknown
	}
	data := make(map[string]*model.Media)
	for len(data) < len(expected) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case e := <-req.replies:
			if e == nil {
				return data, nil
			}
			m, ok := expected[e.Info.ID]
			if !ok || e.IsEdit || e.SourceWebMsg.GetIgnore() || e.SourceWebMsg.GetQuarantinedMessage() != nil {
				continue
			}
			// Apply the same restrictions as a normal history import, then
			// throw away all but the attachment of the exact requested item.
			b := model.Batch{History: true}
			c.project(&b, e, c.resolve(&b, e.Info.Chat, types.EmptyJID))
			if len(b.Messages) != 1 || b.Messages[0].Media == nil {
				continue
			}
			got := b.Messages[0]
			if got.FromMe && (e.Info.Sender.ToNonAD() == own || e.Info.Sender.ToNonAD() == c.wa.Store.GetLID().ToNonAD()) {
				got.SenderID = m.SenderID
			}
			if m.SameAttachment(got) {
				data[m.ID] = got.Media
			}
		}
	}
	return data, nil
}
