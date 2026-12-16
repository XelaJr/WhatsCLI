package wa

import (
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const batchSize = 2000

func batchFull(b *model.Batch) bool {
	return len(b.Messages) >= batchSize || size(b) >= batchSize+500
}

func size(b *model.Batch) int {
	return len(b.Chats) + len(b.Messages) + len(b.Contacts) + len(b.Aliases) +
		len(b.Locked) + len(b.Restricted) + len(b.Receipts) + len(b.ClearBefore) + len(b.MarkRead)
}

func (c *Client) flush(b *model.Batch) bool {
	if size(b) == 0 {
		return true
	}
	if c.ctx.Err() != nil || c.state.Load().State == "logged_out" {
		return false
	}
	if err := c.sink.Apply(c.ctx, *b); err != nil {
		c.fail("No se pudieron guardar los cambios. Comprueba el espacio disponible y vuelve a abrir WhatsCLI.")
		c.cancel()
		return false
	}
	*b = model.Batch{History: b.History}
	return true
}

func (c *Client) onEvent(raw any) bool {
	if c.ctx.Err() != nil {
		return false
	}
	b := model.Batch{}
	resolve := func(j types.JID) types.JID {
		return c.resolve(&b, j, types.EmptyJID)
	}
	switch e := raw.(type) {
	case *events.HistorySync:
		return c.history(e.Data)
	case *events.Message:
		if c.mediaResponse(e) {
			return true
		}
		info := &e.Info
		if n := e.Message.GetProtocolMessage().GetHistorySyncNotification(); n != nil {
			return !info.IsFromMe || c.acceptHistory(info.ID, n)
		}
		alt := info.SenderAlt
		if info.IsFromMe {
			alt = info.RecipientAlt
		}
		chat := c.resolve(&b, info.Chat, alt)
		c.project(&b, e, chat)
	case *events.Receipt:
		if id := resolve(e.Chat); !id.IsEmpty() {
			receipt(&b, id.String(), e)
		}
	case *events.JoinedGroup:
		if id := resolve(e.JID); id.Server == types.GroupServer {
			b.Chats = []model.Chat{groupChat(id, &e.GroupName, &e.GroupEphemeral, time.Now())}
		}
	case *events.GroupInfo:
		if id := resolve(e.JID); id.Server == types.GroupServer && (e.Name != nil || e.Ephemeral != nil) {
			b.Chats = []model.Chat{groupChat(id, e.Name, e.Ephemeral, e.Timestamp)}
		}
	case *events.Contact:
		if e.FromFullSync {
			// A single bulk pass at AppStateSyncComplete avoids one extra
			// transaction per entry in the address book.
			return true
		}
		name := first(e.Action.GetFullName(), e.Action.GetFirstName())
		alt := parseAddress(e.Action.GetLidJID())
		if e.JID.Server == types.HiddenUserServer {
			alt = parseAddress(e.Action.GetPnJID())
		}
		c.contact(&b, c.resolve(&b, e.JID, alt), label{name, 3})
	case *events.AppStateSyncComplete:
		if e.Name == appstate.WAPatchCriticalUnblockLow {
			return c.syncContacts(true)
		}
	case *events.PushName:
		id := c.resolve(&b, e.JID, e.JIDAlt)
		c.contact(&b, id, label{first(e.NewPushName), 1})
	case *events.BusinessName:
		c.contact(&b, resolve(e.JID), label{first(e.NewBusinessName), 1})
	case *events.MarkChatAsRead:
		if id := resolve(e.JID); !id.IsEmpty() && e.Action.GetRead() {
			ts := timestamp(e.Action.GetMessageRange().GetLastMessageTimestamp(), e.Timestamp.Unix())
			b.MarkRead = map[string]int64{id.String(): ts}
		}
	case *events.DeleteForMe:
		if id := resolve(e.ChatJID); !id.IsEmpty() && validMessageID(e.MessageID) {
			b.Messages = []model.Message{tombstone(id.String(), e.MessageID, e.Timestamp.Unix())}
		}
	case *events.ClearChat:
		if id := resolve(e.JID); !id.IsEmpty() {
			ts := timestamp(e.Action.GetMessageRange().GetLastMessageTimestamp(), e.Timestamp.Unix())
			b.ClearBefore = map[string]int64{id.String(): ts}
		}
	case *events.DeleteChat:
		if id := resolve(e.JID); !id.IsEmpty() {
			ts := timestamp(e.Action.GetMessageRange().GetLastMessageTimestamp(), e.Timestamp.Unix())
			b.ClearBefore = map[string]int64{id.String(): ts}
		}
	case *events.AppState:
		if action := e.SyncActionValue.GetLockChatAction(); action != nil && action.Locked != nil && len(e.Index) > 1 {
			if id := resolve(parseAddress(e.Index[1])); !id.IsEmpty() {
				b.Locked = map[string]bool{id.String(): action.GetLocked()}
			}
		}
	default:
		c.connectionEvent(raw)
	}
	return c.flush(&b)
}

func receipt(b *model.Batch, chat string, e *events.Receipt) {
	if e.Type == types.ReceiptTypeReadSelf || (e.IsFromMe && e.Type == types.ReceiptTypeRead) {
		b.MarkRead = map[string]int64{chat: e.Timestamp.Unix()}
		return
	}
	if e.IsFromMe {
		return
	}
	var status string
	switch e.Type {
	case types.ReceiptTypeDelivered:
		status = "delivered"
	case types.ReceiptTypeRead, types.ReceiptTypePlayed:
		status = "read"
	default:
		return
	}
	r := model.Receipt{ChatID: chat, Status: status}
	for _, id := range e.MessageIDs {
		if validMessageID(id) {
			r.IDs = append(r.IDs, id)
		}
	}
	if len(r.IDs) > 0 {
		b.Receipts = append(b.Receipts, r)
	}
}

func restrict(b *model.Batch, id string, value bool) {
	if b.Restricted == nil {
		b.Restricted = make(map[string]bool)
	}
	b.Restricted[id] = value
}

func (c *Client) contact(b *model.Batch, j types.JID, l label) {
	if l.name == "" || j.IsEmpty() || j.Server == types.GroupServer {
		return
	}
	changed := c.book.remember(j, l)
	if !b.History && !changed {
		return
	}
	// Contact updates must not turn every member of every group into a chat.
	b.Contacts = append(b.Contacts, model.Chat{ID: j.String(), Name: l.name, NamePriority: l.priority})
}

// A single snapshot avoids querying SQL once per participant during history
// imports. A warm start only needs to fill the in-memory address book.
func (c *Client) syncContacts(apply bool) bool {
	contacts, err := c.wa.Store.Contacts.GetAllContacts(c.ctx)
	if err != nil {
		return false
	}
	if !apply {
		c.book.rememberAll(contacts)
		return true
	}
	b := model.Batch{History: true}
	for j, contact := range contacts {
		name := first(contact.FullName, contact.FirstName)
		l := label{name, 3}
		if name == "" {
			l = label{first(contact.BusinessName, contact.PushName), 1}
		}
		c.contact(&b, c.resolve(&b, j, types.EmptyJID), l)
		if batchFull(&b) && !c.flush(&b) {
			return false
		}
	}
	return c.flush(&b)
}
