package wa

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/service"
	"github.com/XelaJr/WhatsCLI/internal/store"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func indexedFixture(t *testing.T) (*Client, *store.Store) {
	t.Helper()
	st := openFixture(t, "")
	core := service.New(st)
	c, err := New(t.Context(), st.DB(), core)
	if err != nil {
		t.Fatal(err)
	}
	intercept(c)
	c.api = &syntheticAPI{}
	saveDevice(t, c.wa.Store, owner)
	c.ctx, c.cancel = context.WithCancel(t.Context())
	c.groupsOnce.Do(func() {})
	core.Attach(c, *c.state.Load())
	c.onEvent(&events.PairSuccess{})
	c.onEvent(&events.Connected{})
	c.onEvent(&events.OfflineSyncCompleted{})
	c.onEvent(&events.HistorySync{Data: &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum()}})
	t.Cleanup(c.Close)
	return c, st
}

func TestHistoryChunkingAndPrivacy(t *testing.T) {
	c, sink := fixture(t)
	n := batchSize*2 + 17
	h := &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(),
		Conversations: []*waHistorySync.Conversation{
			{ID: new(peer.String()), Messages: historicalItems(n), Name: new("Rosa")},
			{ID: new(room.String()), Messages: historicalItems(3), Locked: new(true), LimitSharing: new(true)},
			{ID: new("status@broadcast"), Messages: historicalItems(3)},
			{ID: new("not-a-chat"), Messages: historicalItems(3)},
		},
	}
	if !c.onEvent(&events.HistorySync{Data: h}) {
		t.Fatal("import failed")
	}
	if !c.state.Load().Synced || len(sink.batches) != 3 {
		t.Fatalf("wrong sync state or transaction count: %d", len(sink.batches))
	}
	var total, chats int
	for _, b := range sink.batches {
		if !b.History || len(b.Messages) > batchSize {
			t.Fatal("unbounded import or unread count inflation")
		}
		chats += len(b.Chats)
		for _, m := range b.Messages {
			total++
			if m.ChatID != peer.String() || m.Timestamp != sentAt+int64(total) {
				t.Fatal("wrong ordering or private chat leakage")
			}
		}
	}
	last := sink.batches[len(sink.batches)-1]
	if total != n || chats != 1 || !last.Locked[room.String()] || !last.Restricted[room.String()] {
		t.Fatal("protected conversations were not omitted")
	}
}

func TestHistoryAliasesAndLiveUpdatesThroughEncryptedIndex(t *testing.T) {
	c, st := indexedFixture(t)
	ctx := t.Context()
	pn, lid := peer.String(), peerLID.String()
	h := &waHistorySync.HistorySync{
		SyncType:                 waHistorySync.HistorySync_RECENT.Enum(),
		PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{{PnJID: &pn, LidJID: &lid}},
		InlineContacts:           []*waHistorySync.InlineContact{{PnJID: &pn, LidJID: &lid, FullName: new("Rosa Prado")}},
		Conversations: []*waHistorySync.Conversation{{
			ID: &lid, PnJID: &pn, Messages: historicalItems(3), LastMsgTimestamp: new(uint64(sentAt + 3)), UnreadCount: new(uint32(2)),
		}},
	}
	for range 2 {
		if !c.onEvent(&events.HistorySync{Data: h}) {
			t.Fatal("history application failed")
		}
	}
	chat, err := st.Chat(ctx, lid)
	if err != nil || chat.ID != pn || chat.Name != "Rosa Prado" || chat.Unread != 2 {
		t.Fatalf("alias, name or unread mismatch: %+v, %v", chat, err)
	}
	e := incoming(&waE2E.Message{Conversation: new("Una línea")})
	e.Info.Timestamp = time.Unix(sentAt+4, 0)
	e.Info.Chat, e.Info.Sender, e.Info.SenderAlt = peerLID, peerLID, peer
	e.Info.Sender.Device = 4
	e.Info.PushName = "Otro nombre"
	for range 2 {
		if !c.onEvent(e) {
			t.Fatal("message application failed")
		}
	}
	all, err := st.Messages(ctx, model.MessageQuery{ChatID: pn})
	if err != nil || len(all.Items) != 4 || all.Items[3].SenderID != pn || all.Items[3].Sender != "Rosa Prado" {
		t.Fatalf("bad merge: %+v, %v", all.Items, err)
	}
	chat, err = st.Chat(ctx, pn)
	if err != nil || chat.Unread != 3 || chat.Preview != e.Message.GetConversation() {
		t.Fatal("duplicate count or stale preview")
	}
	c.onEvent(&events.MarkChatAsRead{JID: peerLID, Timestamp: time.Unix(sentAt+5, 0),
		Action: &waSyncAction.MarkChatAsReadAction{Read: new(true)}})
	chat, err = st.Chat(ctx, pn)
	if err != nil || chat.Unread != 0 {
		t.Fatal("companion read event ignored")
	}
	c.onEvent(&events.DeleteForMe{ChatJID: peerLID, MessageID: e.Info.ID, Timestamp: time.Unix(sentAt+5, 0)})
	got, err := st.Message(ctx, pn, e.Info.ID)
	if err != nil || got.Kind != "deleted" || strings.Contains(got.Text, "Una línea") {
		t.Fatalf("companion delete ignored: %+v, %v", got, err)
	}
	c.onEvent(&events.ClearChat{JID: peer, Timestamp: time.Unix(sentAt+6, 0)})
	c.onEvent(&events.HistorySync{Data: h})
	all, err = st.Messages(ctx, model.MessageQuery{ChatID: pn})
	if err != nil || len(all.Items) != 0 {
		t.Fatalf("old sync resurrected cleared messages: %+v, %v", all, err)
	}
}

func lockEvent(jid string, value bool) *events.AppState {
	return &events.AppState{
		Index: []string{"lock_chat", jid},
		SyncActionValue: &waSyncAction.SyncActionValue{
			LockChatAction: &waSyncAction.LockChatAction{Locked: &value},
		},
	}
}

func privacySetting(enabled, fromMe bool) *events.Message {
	e := incoming(&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type:        waE2E.ProtocolMessage_ACP2_SETTING.Enum(),
		Acp2Setting: &waCommon.ACP2Setting{Enabled: &enabled},
	}})
	e.Info.IsFromMe = fromMe
	return e
}

func TestChatLockAndAdvancedProtectionAreIndependent(t *testing.T) {
	c, st := indexedFixture(t)
	id := peer.String()
	text := incoming(&waE2E.Message{Conversation: new("sensible")})
	c.onEvent(text)
	ctx := t.Context()
	if _, err := st.Message(ctx, id, text.Info.ID); err != nil {
		t.Fatal(err)
	}
	for _, event := range []any{
		lockEvent(id, true), privacySetting(true, false), lockEvent(id, false), privacySetting(false, false), text,
	} {
		if !c.onEvent(event) {
			t.Fatalf("failed to process %T", event)
		}
		if _, err := st.Chat(ctx, id); !errors.Is(err, model.ErrLocked) {
			t.Fatalf("protection lost after %T: %v", event, err)
		}
		found, err := st.Messages(ctx, model.MessageQuery{Query: "sensible"})
		if err != nil || len(found.Items) != 0 {
			t.Fatalf("search exposed a protected message: %v", err)
		}
	}
	c.onEvent(privacySetting(false, true))
	other := incoming(&waE2E.Message{Conversation: new("nuevo")})
	other.Info.ID = "now-visible"
	if !c.onEvent(other) {
		t.Fatal("new activity rejected")
	}
	got, err := st.Messages(ctx, model.MessageQuery{ChatID: id})
	if err != nil || len(got.Items) != 1 || got.Items[0].Text != "nuevo" {
		t.Fatalf("protection removal re-exposed previously blocked messages: %+v, %v", got, err)
	}
}

func TestReceiptRoutingAndGroupMetadata(t *testing.T) {
	c, sink := fixture(t)
	c.onEvent(&events.GroupInfo{JID: room, Name: &types.GroupName{Name: "Senderismo"},
		Ephemeral: &types.GroupEphemeral{IsEphemeral: true, DisappearingTimer: 604800}, Timestamp: time.Unix(sentAt, 0)})
	group := sink.batches[0].Chats[0]
	if !group.Group || group.NamePriority != 2 || group.Name != "Senderismo" || *group.Expiration != 604800 {
		t.Fatal("group metadata lost")
	}
	for i, typ := range []types.ReceiptType{types.ReceiptTypeDelivered, types.ReceiptTypeRead, types.ReceiptTypePlayed} {
		c.onEvent(&events.Receipt{
			MessageSource: types.MessageSource{Chat: room, Sender: peer},
			Type:          typ, MessageIDs: []string{"abc", "", "xyz"},
		})
		r := sink.batches[i+1].Receipts[0]
		if r.ChatID != room.String() || len(r.IDs) != 2 || r.Status != []string{"delivered", "read", "read"}[i] {
			t.Fatalf("incorrect receipt: %+v", r)
		}
	}
	c.onEvent(&events.Receipt{MessageSource: types.MessageSource{Chat: room, IsFromMe: true},
		Type: types.ReceiptTypeReadSelf, Timestamp: time.Unix(sentAt, 0)})
	if sink.batches[4].MarkRead[room.String()] != sentAt {
		t.Fatal("self-read receipt became a delivery notification")
	}
	c.onEvent(&events.Receipt{MessageSource: types.MessageSource{Chat: room}, Type: types.ReceiptTypeRetry})
	if len(sink.batches) != 5 {
		t.Fatal("retry should not be a receipt")
	}
}

func TestHistoryStatusAndStorageFailure(t *testing.T) {
	c, sink := fixture(t)
	records := historicalItems(1)
	w := records[0].Message
	w.Key.FromMe = new(true)
	w.Status = waWeb.WebMessageInfo_READ.Enum()
	h := &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{{ID: new(peer.String()), Messages: records}}}
	c.onEvent(&events.HistorySync{Data: h})
	m := sink.batches[0].Messages[0]
	if !m.FromMe || m.Status != "read" || m.SenderID != owner.String() {
		t.Fatal("outgoing history misidentified")
	}
	c.state.Store(&model.Status{State: "online", Linked: true, Online: true})
	sink.err = errors.New("SENSITIVE_TEST_ERROR")
	if c.onEvent(&events.HistorySync{Data: h}) {
		t.Fatal("storage failure acknowledged")
	}
	if s := c.state.Load(); s.State != "error" || s.Synced || s.Online || strings.Contains(s.Detail, "SENSITIVE_TEST_ERROR") {
		t.Fatalf("storage error mishandled: %+v", s)
	}
}

func TestConflictingAliasWithinHistoryBatchFailsClosed(t *testing.T) {
	c, st := indexedFixture(t)
	h := historyBlock()
	h.PhoneNumberToLidMappings = []*waHistorySync.PhoneNumberToLIDMapping{
		{LidJID: new(peerLID.String()), PnJID: new(peer.String())},
		{LidJID: new(peerLID.String()), PnJID: new(owner.String())},
	}
	if c.history(h) || c.state.Load().State != "error" || c.state.Load().Synced {
		t.Fatal("ambiguous participant mapping accepted")
	}
	if rows, err := st.Chats(t.Context(), model.ChatQuery{}); err != nil || len(rows.Items) != 0 {
		t.Fatal("conflicting history persisted", err)
	}
}

func TestDuplicateContactSkippedOnLiveEvent(t *testing.T) {
	c, sink := fixture(t)
	c.onEvent(&events.PushName{JID: peer, NewPushName: "Rosa"})
	if len(sink.batches) != 1 || len(sink.batches[0].Contacts) != 1 {
		t.Fatalf("expected initial push name persisted: %+v", sink.batches)
	}
	// Duplicate push name at same priority should be skipped.
	c.onEvent(&events.PushName{JID: peer, NewPushName: "Rosa"})
	if len(sink.batches) != 1 {
		t.Fatalf("duplicate live push name should not emit batch: %d", len(sink.batches))
	}
	// Changed push name at same priority should be persisted.
	c.onEvent(&events.PushName{JID: peer, NewPushName: "Rosa M."})
	if len(sink.batches) != 2 {
		t.Fatalf("changed push name should emit batch: %d", len(sink.batches))
	}
	// Higher priority saved contact should be persisted.
	c.onEvent(&events.Contact{JID: peer, Action: &waSyncAction.ContactAction{FullName: new("Rosa Prado")}})
	if len(sink.batches) != 3 {
		t.Fatalf("higher priority contact should emit batch: %d", len(sink.batches))
	}
	// Lower priority push name after saved contact should be skipped.
	c.onEvent(&events.PushName{JID: peer, NewPushName: "Otro"})
	if len(sink.batches) != 3 {
		t.Fatalf("lower priority push name should be skipped: %d", len(sink.batches))
	}
}

func TestInvalidGroupHistoryDoesNotMergeParticipantAliases(t *testing.T) {
	c, _ := indexedFixture(t)
	if err := c.book.lids.PutLIDMapping(t.Context(), peerLID, peer); err != nil {
		t.Fatal(err)
	}
	sink := &capture{}
	c.sink = sink
	items := historicalItems(2)
	for _, item := range items {
		item.Message.Key.Participant = new(peerLID.String())
	}
	items[0].Message.Key.ID = new("bad id")
	items[1].Message.MessageTimestamp = nil
	h := &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{
		{ID: new(room.String()), Messages: items},
	}}
	if !c.history(h) || len(sink.batches) != 1 {
		t.Fatal("missing group metadata")
	}
	if b := sink.batches[0]; len(b.Messages) != 0 || len(b.Aliases) != 0 {
		t.Fatal("invalid group message affected participant data")
	}
}

func TestHistoryPlainTextRespectsViewOnceMedia(t *testing.T) {
	c, sink := fixture(t)
	items := historicalItems(3)
	for _, item := range items {
		item.Message.Message.ImageMessage = &waE2E.ImageMessage{ViewOnce: new(true)}
	}
	items[0].Message.Key.FromMe = new(true)
	items[2].Message.Key.Participant = new(peer.String())
	h := &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{
		{ID: new(peer.String()), Messages: items[:2]},
		{ID: new(room.String()), Messages: items[2:]},
	}}
	if !c.history(h) || len(sink.batches) != 1 || len(sink.batches[0].Messages) != len(items) {
		t.Fatal("missing history messages")
	}
	for _, m := range sink.batches[0].Messages {
		if m.Kind != "view_once" || m.Text != "[Ver una vez en el móvil]" || m.Media != nil {
			t.Errorf("view-once content indexed as ordinary text: %+v", m)
		}
	}
}

func TestHistoryFastPathParity(t *testing.T) {
	c, sink := fixture(t)
	c.book.remember(peer, label{"Rosa Prado", 3})
	other := types.NewJID("12025550101", types.DefaultUserServer)

	makeItems := func(isGroup bool) []*waHistorySync.HistorySyncMsg {
		items := []*waHistorySync.HistorySyncMsg{
			{Message: &waWeb.WebMessageInfo{
				Key:              &waCommon.MessageKey{ID: new("m-out"), FromMe: new(true)},
				MessageTimestamp: new(uint64(sentAt + 3)),
				Status:           waWeb.WebMessageInfo_DELIVERY_ACK.Enum(),
				Message:          &waE2E.Message{Conversation: new("saliente")},
			}},
			{Message: &waWeb.WebMessageInfo{
				Key:              &waCommon.MessageKey{ID: new("m-in-2"), Participant: new(other.String())},
				MessageTimestamp: new(uint64(sentAt + 2)),
				PushName:         new("Carlos"),
				Message:          &waE2E.Message{Conversation: new("segundo")},
			}},
			{Message: &waWeb.WebMessageInfo{
				Key:              &waCommon.MessageKey{ID: new("m-in-1"), Participant: new(peer.String())},
				MessageTimestamp: new(uint64(sentAt + 1)),
				PushName:         new("PushIgnorado"),
				Message:          &waE2E.Message{Conversation: new("primero")},
			}},
		}
		if !isGroup {
			items[1].Message.Key.Participant = nil
			items[2].Message.Key.Participant = nil
		}
		return items
	}

	// Verify exact parity between fast path (history) and slow path (ParseWebMessage + projectWithID)
	// for both DM and Group conversations.
	for _, chat := range []types.JID{peer, room} {
		isGroup := chat.Server == types.GroupServer
		items := makeItems(isGroup)
		sink.batches = nil
		h := &waHistorySync.HistorySync{
			Conversations: []*waHistorySync.Conversation{{ID: new(chat.String()), Messages: items}},
		}
		if !c.history(h) {
			t.Fatalf("history failed for %s", chat)
		}
		got := sink.batches[0].Messages

		var wantBatch model.Batch
		wantBatch.History = true
		for i := len(items) - 1; i >= 0; i-- {
			evt, err := c.wa.ParseWebMessage(chat, items[i].Message)
			if err != nil {
				t.Fatal(err)
			}
			c.projectWithID(&wantBatch, evt, chat, chat.String(), false, label{})
		}
		if len(got) != len(wantBatch.Messages) {
			t.Fatalf("%s: got %d messages, want %d", chat, len(got), len(wantBatch.Messages))
		}
		for i := range got {
			if got[i] != wantBatch.Messages[i] {
				t.Fatalf("%s[%d]:\n got=%+v\nwant=%+v", chat, i, got[i], wantBatch.Messages[i])
			}
		}
	}
}
