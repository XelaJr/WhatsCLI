package wa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/store"
	"github.com/XelaJr/WhatsCLI/internal/testutil"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

var (
	owner   = types.NewJID("12025550199", types.DefaultUserServer)
	peer    = types.NewJID("12025550100", types.DefaultUserServer)
	peerLID = types.NewJID("99112233", types.HiddenUserServer)
	room    = types.NewJID("12025550199-1722222222", types.GroupServer)
)

// capture is used for synthetic events only. There are no real credentials,
// mobile devices or outbound requests in this package's tests.
type capture struct {
	batches []model.Batch
	err     error
}

func (s *capture) SetStatus(model.Status) {}
func (s *capture) Apply(_ context.Context, b model.Batch) error {
	s.batches = append(s.batches, b)
	return s.err
}

func fixture(t testing.TB) (*Client, *capture) {
	sink := &capture{}
	mine := owner
	mine.Device = 4
	device := &wastore.Device{ID: &mine, LID: types.NewJID("33775566", types.HiddenUserServer)}
	ctx, cancel := context.WithCancel(t.Context())
	c := &Client{
		wa: whatsmeow.NewClient(device, nil), ctx: ctx, cancel: cancel,
		offlineDone: true,
		api:         &syntheticAPI{},
		sink:        sink, outbound: make(chan struct{}, 1), downloads: make(chan struct{}, 1),
		recoveries: make(chan struct{}, 1),
	}
	c.state.Store(&model.Status{State: "online", Linked: true, Online: true})
	// Connected events must not start a network fetch.
	c.groupsOnce.Do(func() {})
	t.Cleanup(c.Close)
	return c, sink
}

type noNetwork struct {
	attempts atomic.Int32
}

func (n *noNetwork) RoundTrip(*http.Request) (*http.Response, error) {
	n.attempts.Add(1)
	return nil, errors.New("SENSITIVE_TEST_ERROR")
}

func intercept(c *Client) (preLogin, linked *noNetwork) {
	preLogin, linked = new(noNetwork), new(noNetwork)
	c.wa.SetPreLoginHTTPClient(&http.Client{Transport: preLogin})
	c.wa.SetWebsocketHTTPClient(&http.Client{Transport: linked})
	c.wa.SetMediaHTTPClient(&http.Client{Transport: new(noNetwork)})
	return
}

func openFixture(t *testing.T, path string) *store.Store {
	t.Helper()
	if path == "" {
		path = filepath.Join(testutil.PrivateDir(t), "synthetic.db")
	}
	// A fixed non-secret key only for this synthetic SQLCipher fixture.
	db, err := store.Open(t.Context(), path, [32]byte{0xa5})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func saveDevice(t *testing.T, d *wastore.Device, account types.JID) {
	t.Helper()
	account.Device = 4
	d.ID = &account
	d.LID = types.NewJID("33775566", types.HiddenUserServer)
	d.Account = &waAdv.ADVSignedDeviceIdentity{
		Details:             []byte("TEST_DEVICE_ACCOUNT_MARKER"),
		AccountSignature:    make([]byte, 64),
		AccountSignatureKey: make([]byte, 32),
		DeviceSignature:     make([]byte, 64),
	}
	if err := d.Save(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestSessionReopensEncryptedWithoutQR(t *testing.T) {
	path := filepath.Join(testutil.PrivateDir(t), "synthetic.db")
	db := openFixture(t, path).DB()
	c, err := New(t.Context(), db, &capture{})
	if err != nil {
		t.Fatal(err)
	}
	if c.Linked() || !c.wa.SynchronousAck || !c.wa.EmitAppStateEventsOnFullSync {
		t.Fatal("unexpected initial configuration")
	}
	pre, linked := intercept(c)
	if err = c.Start(t.Context(), false); !errors.Is(err, model.ErrUnlinked) {
		t.Fatalf("pairing should require explicit permission: %v", err)
	}
	if pre.attempts.Load()+linked.attempts.Load() != 0 {
		t.Fatal("unlinked read attempted network access")
	}
	saveDevice(t, c.wa.Store, owner)
	before := *c.wa.Store.IdentityKey.Pub
	c.Close()
	if err := db.Ping(); err != nil {
		t.Fatal("Close closed the caller's database")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 || bytes.HasPrefix(raw, []byte("SQLite format")) || bytes.Contains(raw, []byte("TEST_DEVICE_ACCOUNT_MARKER")) {
		t.Fatal("expected encrypted session data")
	}
	db = openFixture(t, path).DB()
	c, err = New(t.Context(), db, &capture{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	if !c.Linked() || !c.wa.InitialAutoReconnect || *c.wa.Store.IdentityKey.Pub != before {
		t.Fatal("the stored device identity was not resumed")
	}
	pre, linked = intercept(c)
	if err := c.Start(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	awaitState(t, c, "disconnected")
	if pre.attempts.Load() != 0 || linked.attempts.Load() == 0 || c.state.Load().QR != "" {
		t.Fatal("existing session did not use the linked transport")
	}
	c.Close()
	c.Close()
	if !c.Linked() {
		t.Fatal("disconnect must not revoke a stored session")
	}
	if err := c.Start(t.Context(), true); err == nil {
		t.Fatal("closed instance restarted")
	}
}

func TestUnlinkedCannotSendAndConnectionErrorsAreRedacted(t *testing.T) {
	c, err := New(t.Context(), openFixture(t, "").DB(), &capture{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pre, linked := intercept(c)
	if err = c.Logout(t.Context()); !errors.Is(err, model.ErrUnlinked) {
		t.Fatal(err)
	}
	if _, err := c.Send(t.Context(), model.Message{}, nil, 0); !errors.Is(err, model.ErrOffline) {
		t.Fatal(err)
	}
	if err := c.Start(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(t.Context(), true); err == nil {
		t.Fatal("duplicate start")
	}
	awaitState(t, c, "error")
	if pre.attempts.Load() != 1 || linked.attempts.Load() > 0 {
		t.Fatal("wrong transport selected")
	}
	if strings.Contains(c.state.Load().Detail, "SENSITIVE_TEST_ERROR") {
		t.Fatal("handshake details escaped error boundary")
	}
}

func awaitState(t *testing.T, c *Client, state string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for c.state.Load().State != state {
		select {
		case <-deadline:
			t.Fatalf("expected %s, have %s", state, c.state.Load().State)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestNoAccountMixing(t *testing.T) {
	db := openFixture(t, "").DB()
	c, err := New(t.Context(), db, &capture{})
	if err != nil {
		t.Fatal(err)
	}
	saveDevice(t, c.wa.Store, owner)
	if err := c.wa.Store.LIDs.PutLIDMapping(t.Context(), peerLID, peer); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO whatsmeow_privacy_tokens(our_jid,their_jid,token,timestamp) VALUES('a','b',x'12',1)"); err != nil {
		t.Fatal(err)
	}
	if err := c.wa.Store.Delete(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.Close()
	c, err = New(t.Context(), db, &capture{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var rows int
	if err := db.QueryRow("SELECT (SELECT count(*) FROM whatsmeow_privacy_tokens) + (SELECT count(*) FROM whatsmeow_lid_map)").Scan(&rows); err != nil || rows != 0 {
		t.Fatal("unlinked profile reused phone aliases or tokens")
	}
	saveDevice(t, c.wa.Store, owner)
	other, err := New(t.Context(), db, &capture{})
	if err != nil {
		t.Fatal(err)
	}
	saveDevice(t, other.wa.Store, peer)
	other.Close()
	if _, err := New(t.Context(), db, &capture{}); err == nil {
		t.Fatal("ambiguous device selection must be refused")
	}
}

func TestQRRotationAndSessionStates(t *testing.T) {
	c, _ := fixture(t)
	c.initialLink = true
	c.state.Store(&model.Status{State: "connecting"})
	for _, code := range []string{"private-test-A", "private-test-B"} {
		if !c.onQR(whatsmeow.QRChannelItem{Event: "code", Code: code}) {
			t.Fatal("QR rotation stopped")
		}
		s := c.state.Load()
		if s.State != "pairing" || s.QR != code || s.Online || s.Linked {
			t.Fatal("bad QR state")
		}
		data, err := json.Marshal(s)
		if err != nil || bytes.Contains(data, []byte(code)) {
			t.Fatal("QR appeared in JSON")
		}
	}
	c.onEvent(&events.PairSuccess{})
	if s := c.state.Load(); !s.Linked || s.QR != "" || s.Online {
		t.Fatal("pair success must clear credentials before authentication")
	}
	c.onQR(whatsmeow.QRChannelTimeout)
	c.onEvent(&events.Connected{})
	c.onEvent(&events.OfflineSyncCompleted{})
	if s := c.state.Load(); !s.Online || s.Synced || s.State != "online" {
		t.Fatal("offline sync cannot count as first history sync")
	}
	c.onEvent(&events.Disconnected{})
	if s := c.state.Load(); !s.Linked || s.Online || s.State != "disconnected" {
		t.Fatal("network loss treated as logout")
	}
	c.onEvent(&events.Connected{})
	c.onEvent(&events.LoggedOut{})
	c.onEvent(&events.Disconnected{})
	if s := c.state.Load(); s.QR != "" || s.Linked || s.Online || s.State != "logged_out" {
		t.Fatal("external logout not respected")
	}
}

func TestConcurrentQRAndPairSuccess(t *testing.T) {
	c, _ := fixture(t)
	for range 100 {
		c.state.Store(&model.Status{State: "pairing", QR: "test"})
		var group sync.WaitGroup
		group.Go(func() { c.onQR(whatsmeow.QRChannelItem{Event: "code", Code: "late"}) })
		group.Go(func() { c.onEvent(&events.PairSuccess{}) })
		group.Go(func() { c.onQR(whatsmeow.QRChannelTimeout) })
		group.Wait()
		if s := c.state.Load(); !s.Linked || s.QR != "" || s.State != "connecting" {
			t.Fatal("stale QR event replaced authenticated state")
		}
	}
}

func TestTerminalPairAndConnectionFailures(t *testing.T) {
	for _, event := range []string{"timeout", "error", "err-client-outdated", "passkey-request", "passkey-confirmation"} {
		t.Run(event, func(t *testing.T) {
			c, _ := fixture(t)
			c.state.Store(&model.Status{State: "pairing", QR: "private-test-code"})
			if c.onQR(whatsmeow.QRChannelItem{Event: event, Error: errors.New("SENSITIVE_TEST_ERROR")}) {
				t.Fatal("unexpected QR continuation")
			}
			if s := c.state.Load(); s.QR != "" || s.State != "error" || strings.Contains(s.Detail, "SENSITIVE_TEST_ERROR") {
				t.Fatal("failure did not clear or redact QR")
			}
		})
	}
	for _, event := range []any{&events.ClientOutdated{}, &events.StreamReplaced{}, &events.TemporaryBan{}, &events.ConnectFailure{Message: "SENSITIVE_TEST_ERROR"}} {
		c, _ := fixture(t)
		c.onEvent(event)
		if s := c.state.Load(); !s.Linked || s.Online || s.State != "error" || strings.Contains(s.Detail, "SENSITIVE_TEST_ERROR") {
			t.Fatalf("unsafe state after %T", event)
		}
	}
}
