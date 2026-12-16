package wa

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/service"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type syntheticAPI struct {
	historyAPI
	offline   bool
	send      func(context.Context, types.JID, *waE2E.Message, whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	download  func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error)
	upload    func(context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
	warmMedia func(context.Context, bool) (*whatsmeow.MediaConn, error)
	logout    error
	groups    []*types.GroupInfo
}

func (a *syntheticAPI) RefreshMediaConn(ctx context.Context, force bool) (*whatsmeow.MediaConn, error) {
	if a.warmMedia != nil {
		return a.warmMedia(ctx, force)
	}
	return &whatsmeow.MediaConn{}, nil
}

func (a *syntheticAPI) Download(ctx context.Context, m whatsmeow.DownloadableMessage) ([]byte, error) {
	return a.download(ctx, m)
}

func (a *syntheticAPI) Upload(ctx context.Context, data []byte, kind whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	return a.upload(ctx, data, kind)
}

func (a *syntheticAPI) IsConnected() bool            { return !a.offline }
func (a *syntheticAPI) IsLoggedIn() bool             { return !a.offline }
func (a *syntheticAPI) Logout(context.Context) error { return a.logout }
func (a *syntheticAPI) GetJoinedGroups(context.Context) ([]*types.GroupInfo, error) {
	return a.groups, nil
}
func (a *syntheticAPI) SendMessage(ctx context.Context, to types.JID, m *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	if len(extra) != 1 || a.send == nil {
		panic("unexpected synthetic send")
	}
	return a.send(ctx, to, m, extra[0])
}

func TestSendReplyThroughIndexAndReuseConfirmation(t *testing.T) {
	c, st := indexedFixture(t)
	core := c.sink.(*service.Service)
	ctx := t.Context()
	e := incoming(&waE2E.Message{Conversation: new("¿Vienes?")})
	e.Info.Timestamp = time.Now().Add(-time.Minute)
	c.onEvent(e)
	c.onEvent(incoming(&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum(), EphemeralExpiration: new(uint32(86400)),
	}}))
	label := "sí, a las ocho"
	calls := 0
	ack := time.Now().Add(time.Second)
	c.api.(*syntheticAPI).send = func(ctx context.Context, to types.JID, m *waE2E.Message, extra whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		calls++
		if to != peer || !extra.CheckPermissions || !strings.HasPrefix(extra.ID, whatsmeow.WebMessageIDPrefix) {
			t.Fatal("wrong target, missing group permission check or missing reserved ID")
		}
		pending, err := st.Message(ctx, to.String(), extra.ID)
		if err != nil || pending.Status != "pending" || pending.Text != label {
			t.Fatal("send was not reserved before dispatch")
		}
		info := m.GetExtendedTextMessage().GetContextInfo()
		if info.GetStanzaID() != e.Info.ID || info.GetParticipant() != peer.String() || info.GetExpiration() != 86400 ||
			m.GetExtendedTextMessage().GetText() != label {
			t.Fatal("reply or expiration lost")
		}
		return whatsmeow.SendResponse{ID: extra.ID, Timestamp: ack}, nil
	}
	req := model.SendRequest{ChatID: peer.String(), Key: "idempotent.1", ReplyTo: e.Info.ID, Text: label}
	first, err := core.Send(ctx, req)
	if err != nil || first.Status != "sent" || first.Timestamp != ack.Unix() {
		t.Fatalf("send result: %+v %v", first, err)
	}
	second, err := core.Send(ctx, req)
	if err != nil || second.ID != first.ID || calls != 1 {
		t.Fatalf("duplicate dispatch: %v", err)
	}
}

func TestNoAutomaticResendAfterMissingAcknowledgement(t *testing.T) {
	c, _ := indexedFixture(t)
	core := c.sink.(*service.Service)
	c.onEvent(incoming(&waE2E.Message{Conversation: new("Hola")}))
	calls := 0
	c.api.(*syntheticAPI).send = func(context.Context, types.JID, *waE2E.Message, whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		calls++
		return whatsmeow.SendResponse{}, whatsmeow.ErrMessageTimedOut
	}
	req := model.SendRequest{ChatID: peer.String(), Text: "Hola", Key: "one"}
	for range 2 {
		m, err := core.Send(t.Context(), req)
		if !errors.Is(err, model.ErrUnknown) || m.Status != "unknown" {
			t.Fatalf("missing acknowledgement misreported: %+v, %v", m, err)
		}
	}
	if calls != 1 {
		t.Fatal("unconfirmed submission was repeated")
	}
}

func TestSendFailuresAndLogout(t *testing.T) {
	c, _ := fixture(t)
	api := c.api.(*syntheticAPI)
	ctx := t.Context()
	m := model.Message{ID: c.NewMessageID(), ChatID: room.String(), Text: "prueba"}
	if _, err := c.Send(ctx, m, nil, 0); !errors.Is(err, model.ErrSyncing) {
		t.Fatal("sent before synchronization")
	}
	c.history(historyBlock())
	for _, test := range []struct{ cause, want error }{
		{whatsmeow.ErrRecipientNotOnWhatsApp, model.ErrNotFound},
		{whatsmeow.ErrNoPermissionInGroup, model.ErrForbidden},
		{errors.New("SENSITIVE_TEST_ERROR"), model.ErrUnknown},
		{nil, model.ErrUnknown}, // absent acknowledgement
	} {
		api.send = func(context.Context, types.JID, *waE2E.Message, whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
			return whatsmeow.SendResponse{}, test.cause
		}
		if _, err := c.Send(ctx, m, nil, 0); !errors.Is(err, test.want) {
			t.Fatalf("wrong failure mapping: %v", err)
		}
	}
	api.send = nil
	m.ChatID = "status@broadcast"
	if _, err := c.Send(ctx, m, nil, 0); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("invalid address reached transport")
	}
	api.offline = true
	if err := c.Logout(ctx); !errors.Is(err, model.ErrOffline) || !c.Linked() {
		t.Fatal("offline logout must preserve session")
	}
	c.onEvent(&events.Disconnected{})
	c.onEvent(&events.Connected{})
	if c.state.Load().Online {
		t.Fatal("stale Connected event reset offline status")
	}
	api.offline = false
	c.onEvent(&events.Connected{})
	api.logout = errors.New("SENSITIVE_TEST_ERROR")
	if err := c.Logout(ctx); err == nil || !c.Linked() || strings.Contains(err.Error(), "SENSITIVE_TEST_ERROR") {
		t.Fatal("failed logout leaked or discarded data")
	}
	api.logout = nil
	if err := c.Logout(ctx); err != nil || c.Linked() || c.state.Load().State != "logged_out" {
		t.Fatal("successful logout did not unlink")
	}
}

func TestCloseCancelsSendsAndQueuedOperations(t *testing.T) {
	c, _ := fixture(t)
	c.history(historyBlock())
	entered := make(chan struct{})
	c.api.(*syntheticAPI).send = func(ctx context.Context, _ types.JID, _ *waE2E.Message, _ whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		close(entered)
		<-ctx.Done()
		return whatsmeow.SendResponse{}, ctx.Err()
	}
	done := make(chan error, 1)
	m := model.Message{ID: c.NewMessageID(), ChatID: room.String(), Text: "prueba"}
	go func() {
		_, err := c.Send(t.Context(), m, nil, 0)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not start")
	}
	queued, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.Logout(queued); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued operation was not canceled: %v", err)
	}
	c.Close()
	if err := <-done; !errors.Is(err, model.ErrUnknown) {
		t.Fatalf("canceled in-flight send should be marked ambiguous: %v", err)
	}
}

func TestGroupDiscoveryUsesMetadataOnly(t *testing.T) {
	c, sink := fixture(t)
	c.initialLink = true
	c.api.(*syntheticAPI).groups = []*types.GroupInfo{nil, {
		JID: room, GroupName: types.GroupName{Name: "Senderismo"},
		GroupEphemeral: types.GroupEphemeral{IsEphemeral: true, DisappearingTimer: 604800},
		Participants:   []types.GroupParticipant{{JID: peer}},
	}}
	c.loadGroups()
	b := sink.batches[0]
	if len(b.Chats) != 1 || b.Chats[0].ID != room.String() || b.Chats[0].Name != "Senderismo" || len(b.Contacts) != 0 {
		t.Fatal("unexpected group metadata")
	}
}
