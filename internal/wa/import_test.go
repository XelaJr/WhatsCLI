package wa

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/service"
	"github.com/XelaJr/WhatsCLI/internal/testutil"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type fakeHistory struct {
	download func(context.Context, *waE2E.HistorySyncNotification, bool) (*waHistorySync.HistorySync, error)
	received int
	deleted  chan string
	reupload chan string
}

func (f *fakeHistory) DownloadHistorySync(ctx context.Context, n *waE2E.HistorySyncNotification, syncStorage bool) (*waHistorySync.HistorySync, error) {
	return f.download(ctx, n, syncStorage)
}

func (f *fakeHistory) SendProtocolMessageReceipt(_ context.Context, mid string, t types.ReceiptType) error {
	if t != types.ReceiptTypeHistorySync || mid == "" {
		return errors.New("wrong receipt")
	}
	f.received++
	return nil
}

func (f *fakeHistory) DeleteMedia(_ context.Context, m whatsmeow.MediaType, path string, _ []byte, _ string) error {
	if m != whatsmeow.MediaHistory {
		return errors.New("wrong media type")
	}
	f.deleted <- path
	return nil
}

func (f *fakeHistory) SendHistorySyncServerErrorReceipt(_ context.Context, mid string, _ []byte) error {
	f.reupload <- mid
	return nil
}

func remoteNotification() *waE2E.HistorySyncNotification {
	return &waE2E.HistorySyncNotification{
		DirectPath: new("/synthetic/123"), FileSHA256: bytes.Repeat([]byte{1}, 32),
		FileEncSHA256: bytes.Repeat([]byte{2}, 32), MediaKey: bytes.Repeat([]byte{3}, 32),
		OriginalMessageID: new("DO_NOT_JOURNAL"), PeerDataRequestSessionID: new("DO_NOT_JOURNAL"),
	}
}

func historyNotice(n *waE2E.HistorySyncNotification) *events.Message {
	e := incoming(&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_HISTORY_SYNC_NOTIFICATION.Enum(), HistorySyncNotification: n,
	}})
	e.Info.IsFromMe = true
	e.Info.Chat, e.Info.Sender = owner, owner
	return e
}

func historyBlock() *waHistorySync.HistorySync {
	return &waHistorySync.HistorySync{
		SyncType:      waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(),
		Conversations: []*waHistorySync.Conversation{{ID: new(peer.String()), Messages: historicalItems(3)}},
	}
}

func TestInterruptedHistoryResumesOnSameDevice(t *testing.T) {
	path := filepath.Join(testutil.PrivateDir(t), "synthetic.db")
	first := openFixture(t, path)
	c, err := New(t.Context(), first.DB(), &capture{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	intercept(c)
	saveDevice(t, c.wa.Store, owner)
	c.ctx, c.cancel = context.WithCancel(t.Context())
	started := make(chan struct{})
	network := &fakeHistory{download: func(ctx context.Context, _ *waE2E.HistorySyncNotification, _ bool) (*waHistorySync.HistorySync, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	c.api = &syntheticAPI{historyAPI: network}
	c.groupsOnce.Do(func() {})
	c.onEvent(&events.PairSuccess{})
	c.onEvent(&events.Connected{})
	c.onEvent(&events.OfflineSyncCompleted{})
	notice := historyNotice(remoteNotification())
	notice.Info.IsFromMe = false
	if !c.onEvent(notice) || network.received != 0 {
		t.Fatal("foreign history notification was not ignored")
	}
	notice.Info.IsFromMe = true
	for range 2 {
		if !c.onEvent(notice) {
			t.Fatal("valid history notification rejected")
		}
	}
	if network.received != 2 || c.pendingImports != 1 {
		t.Fatal("duplicate reference not acknowledged or deduplicated")
	}
	var raw []byte
	if err := c.db.QueryRow("SELECT ref FROM whatscli_imports").Scan(&raw); err != nil || bytes.Contains(raw, []byte("DO_NOT_JOURNAL")) {
		t.Fatal("journal should only contain the download reference", err)
	}
	if !c.wa.ManualHistorySyncDownload || !c.wa.DisableManualHistorySyncReceipt {
		t.Fatal("automatic processing would race the durable queue")
	}
	c.workers.Go(c.runImports)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("history worker did not run")
	}
	c.Close()
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	st := openFixture(t, path)
	core := service.New(st)
	next, err := New(t.Context(), st.DB(), core)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	intercept(next)
	next.ctx, next.cancel = context.WithCancel(t.Context())
	next.groupsOnce.Do(func() {})
	replay := &fakeHistory{deleted: make(chan string, 1)}
	replay.download = func(_ context.Context, n *waE2E.HistorySyncNotification, synchronous bool) (*waHistorySync.HistorySync, error) {
		if !synchronous || n.GetDirectPath() != "/synthetic/123" || !bytes.Equal(n.MediaKey, remoteNotification().MediaKey) {
			t.Error("lost remote reference or async storage")
		}
		return historyBlock(), nil
	}
	next.api = &syntheticAPI{historyAPI: replay}
	core.Attach(next, *next.state.Load())
	// The server may finish offline delivery before Connected is dispatched.
	next.onEvent(&events.OfflineSyncCompleted{})
	next.onEvent(&events.Connected{})
	if !next.Linked() || next.state.Load().Synced {
		t.Fatal("reported synchronization while history was pending")
	}
	next.workers.Go(next.runImports)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := service.WaitReady(ctx, core, true); err != nil {
		t.Fatal(err)
	}
	if m, err := st.Message(ctx, peer.String(), "history-1"); err != nil || m.Text != "Hola, ¿qué tal?" {
		t.Fatal("resume did not commit messages", err)
	}
	select {
	case path := <-replay.deleted:
		if path != "/synthetic/123" {
			t.Fatal("deleted an unrelated reference")
		}
	case <-ctx.Done():
		t.Fatal("successful import did not release remote blob")
	}
	var count int
	if err := st.DB().QueryRow("SELECT count(*) FROM whatscli_imports").Scan(&count); err != nil || count != 0 {
		t.Fatal("journal not drained", err)
	}
}

func TestInlineHistoryIsAppliedBeforeReceiptAndNeverJournaled(t *testing.T) {
	c, st := indexedFixture(t)
	f := &fakeHistory{download: c.wa.DownloadHistorySync}
	c.api.(*syntheticAPI).historyAPI = f
	raw, err := proto.Marshal(historyBlock())
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	n := remoteNotification()
	n.InitialHistBootstrapInlinePayload = buf.Bytes()
	if !c.onEvent(historyNotice(n)) || f.received != 1 || !c.state.Load().Synced {
		t.Fatal("inline bootstrap not acknowledged")
	}
	var count int
	if err := st.DB().QueryRow("SELECT count(*) FROM whatscli_imports").Scan(&count); err != nil || count != 0 {
		t.Fatal("journaled sensitive inline payload")
	}
	if m, err := st.Message(t.Context(), peer.String(), "history-1"); err != nil || m.Kind != "text" {
		t.Fatal("inline bootstrap did not reach index", err)
	}
	n.InitialHistBootstrapInlinePayload = []byte("SENSITIVE_TEST_ERROR")
	if c.onEvent(historyNotice(n)) || f.received != 1 || c.state.Load().State != "error" || strings.Contains(c.state.Load().Detail, "SENSITIVE_TEST_ERROR") {
		t.Fatal("bad inline payload was acknowledged or exposed")
	}
}

func TestHistoryPausesSendsBeforeWaitingForJournal(t *testing.T) {
	c, _ := indexedFixture(t)
	c.api.(*syntheticAPI).historyAPI = &fakeHistory{}
	// Hold the session connection to simulate a busy journal.
	conn, err := c.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waits := c.db.Stats().WaitCount
	done := make(chan bool, 1)
	go func() { done <- c.onEvent(historyNotice(remoteNotification())) }()
	deadline := time.Now().Add(2 * time.Second)
	for c.db.Stats().WaitCount == waits {
		if time.Now().After(deadline) {
			t.Fatal("history did not reach the journal")
		}
		time.Sleep(time.Millisecond)
	}
	if c.state.Load().Synced {
		t.Error("send allowed before incoming history was journaled")
	}
	conn.Close()
	if !<-done || c.state.Load().Synced {
		t.Fatal("send allowed while history was pending")
	}
}

func TestHistoryReferencesAreRemovedWhenDeviceIsRevoked(t *testing.T) {
	c, _ := indexedFixture(t)
	c.api.(*syntheticAPI).historyAPI = &fakeHistory{}
	bad := remoteNotification()
	bad.MediaKey = nil
	if c.onEvent(historyNotice(bad)) || !c.state.Load().Synced {
		t.Fatal("accepted malformed history notification")
	}
	if !c.onEvent(historyNotice(remoteNotification())) || c.state.Load().Synced {
		t.Fatal("new history should pause sending until applied")
	}
	if err := c.wa.Store.Delete(t.Context()); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := c.db.QueryRow("SELECT count(*) FROM whatscli_imports").Scan(&count); err != nil || count != 0 {
		t.Fatal("session deletion retained encrypted history links", err)
	}
}

func TestMissingHistoryRequestsNewUpload(t *testing.T) {
	c, _ := indexedFixture(t)
	f := &fakeHistory{
		reupload: make(chan string, 1),
		download: func(context.Context, *waE2E.HistorySyncNotification, bool) (*waHistorySync.HistorySync, error) {
			return nil, whatsmeow.ErrMediaDownloadFailedWith410
		},
	}
	c.api.(*syntheticAPI).historyAPI = f
	e := historyNotice(remoteNotification())
	c.onEvent(e)
	c.workers.Go(c.runImports)
	select {
	case mid := <-f.reupload:
		if mid != e.Info.ID {
			t.Fatal("requested an unrelated upload")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing history not reported")
	}
}

func TestFreshLinkReachesReadyAndReconnectionDoesNotNeedAnotherBootstrap(t *testing.T) {
	c, _ := fixture(t)
	c.state.Store(&model.Status{State: "connecting", Linked: true})
	c.offlineDone = false
	c.initialLink = true
	c.api.(*syntheticAPI).historyAPI = &fakeHistory{}
	c.onEvent(&events.Connected{})
	c.onEvent(&events.OfflineSyncCompleted{})
	if c.state.Load().Synced {
		t.Fatal("missing initial bootstrap")
	}
	c.onEvent(historyNotice(&waE2E.HistorySyncNotification{SyncType: waE2E.HistorySyncType_NO_HISTORY.Enum()}))
	if !c.state.Load().Synced {
		t.Fatal("empty account could never synchronize")
	}
	c.onEvent(&events.Disconnected{})
	c.onEvent(&events.Connected{})
	if c.state.Load().Synced {
		t.Fatal("a new connection needs its own offline completion")
	}
	c.onEvent(&events.OfflineSyncCompleted{})
	if !c.state.Load().Synced {
		t.Fatal("reconnection waited for a non-existent second bootstrap")
	}
}

func TestUpToDateSessionNeedsNoHistoryNotification(t *testing.T) {
	first, st := indexedFixture(t)
	first.Close()
	c, err := New(t.Context(), st.DB(), &capture{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	intercept(c)
	c.ctx, c.cancel = context.WithCancel(t.Context())
	c.groupsOnce.Do(func() {})
	c.api = &syntheticAPI{}
	c.onEvent(&events.Connected{})
	if c.state.Load().Synced {
		t.Fatal("socket connection alone is insufficient")
	}
	c.onEvent(&events.OfflineSyncCompleted{Count: 0})
	if !c.state.Load().Synced {
		t.Fatal("already up-to-date device waited for another history sync")
	}
	c.onEvent(&events.OfflineSyncPreview{Total: 2})
	if c.state.Load().Synced {
		t.Fatal("new offline batch did not reset ready state")
	}
	c.onEvent(&events.OfflineSyncCompleted{Count: 2})
	if !c.state.Load().Synced {
		t.Fatal("offline changes did not restore readiness")
	}
}

func TestEmptyBootstrapStillWaitsForOfflineCompletion(t *testing.T) {
	c, _ := fixture(t)
	c.initialLink = true
	c.offlineDone = false
	c.onEvent(&events.Connected{})
	c.onEvent(&events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(),
	}})
	if c.state.Load().Synced {
		t.Fatal("empty bootstrap raced offline delivery")
	}
	c.onEvent(&events.OfflineSyncCompleted{})
	if !c.state.Load().Synced {
		t.Fatal("empty bootstrap did not count as a successful sync")
	}
}
