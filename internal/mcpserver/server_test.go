package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const allowed = "10001@s.whatsapp.net"
const hidden = "10002@s.whatsapp.net"

type mockAPI struct {
	model.Access
	calls atomic.Int64
}

func (m *mockAPI) Status(context.Context) (model.Status, error) {
	return model.Status{State: "online", Linked: true, Online: true, Synced: true, Demo: true, QR: "SECRET"}, nil
}
func (m *mockAPI) Chat(_ context.Context, id string) (model.Chat, error) {
	if id != allowed {
		return model.Chat{}, model.ErrNotFound
	}
	return model.Chat{ID: id, Name: "Contacto Inés", Preview: "SECRET"}, nil
}
func (m *mockAPI) Chats(context.Context, model.ChatQuery) (model.Chats, error) {
	return model.Chats{Items: []model.Chat{{ID: hidden, Name: "SECRET"}}}, nil
}
func (m *mockAPI) Messages(_ context.Context, q model.MessageQuery) (model.Messages, error) {
	if q.Query == "alias" || q.ChatID != allowed {
		return model.Messages{Items: []model.Message{{ChatID: hidden, Text: "SECRET"}}}, nil
	}
	return model.Messages{Items: []model.Message{{ChatID: q.ChatID, Text: "Hola mundo", ID: "M", FromMe: true, SenderID: "SECRET", Sender: "SECRET"}}}, nil
}
func (m *mockAPI) Send(_ context.Context, r model.SendRequest) (model.Message, error) {
	m.calls.Add(1)
	return model.Message{ID: "test-id", ChatID: r.ChatID, Status: "sent", Text: "SECRET"}, nil
}

func connect(t *testing.T, api model.Access, p Policy) *mcp.ClientSession {
	t.Helper()
	server, err := New(api, p, "test")
	if err != nil {
		t.Fatal(err)
	}
	a, b := mcp.NewInMemoryTransports()
	ss, err := server.Connect(t.Context(), a, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "tests", Version: "0"}, nil)
	cs, err := client.Connect(t.Context(), b, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func call(t *testing.T, c *mcp.ClientSession, name string, params map[string]any, shouldFail bool, expect string) {
	t.Helper()
	r, err := c.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: params})
	if err != nil {
		t.Fatal(name, err)
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if r.IsError != shouldFail || strings.Contains(string(b), "SECRET") || !strings.Contains(string(b), expect) {
		t.Fatalf("%s returned unexpected result %s", name, b)
	}
}

func TestMCPReadScope(t *testing.T) {
	api := &mockAPI{}
	c := connect(t, api, Policy{Chats: []string{allowed}})
	list, err := c.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 4 {
		t.Fatal("unexpected set of tools")
	}
	for _, tool := range list.Tools {
		if tool.Name == "send_text" || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Fatal(tool.Name)
		}
	}
	call(t, c, "status", map[string]any{}, false, "online")
	call(t, c, "list_chats", map[string]any{}, false, "Contacto")
	call(t, c, "list_chats", map[string]any{"query": "ines"}, false, "Inés")
	call(t, c, "read_messages", map[string]any{"chat_id": allowed}, false, "Hola mundo")
	call(t, c, "read_messages", map[string]any{"chat_id": hidden}, true, "autorizada")
	call(t, c, "search_messages", map[string]any{"query": "foo"}, true, "autorizada")
	call(t, c, "search_messages", map[string]any{"query": "alias", "chat_id": allowed}, true, "autorizada")
	if api.calls.Load() != 0 {
		t.Fatal("unexpected send")
	}
}

func TestMCPWriteScope(t *testing.T) {
	api := &mockAPI{}
	c := connect(t, api, Policy{Chats: []string{allowed}, Send: true})
	p := map[string]any{"chat_id": allowed, "confirm": false, "key": "sample-key", "text": "Texto de prueba"}
	call(t, c, "send_text", p, true, "autorizada")
	p["confirm"] = true
	p["chat_id"] = hidden
	call(t, c, "send_text", p, true, "autorizada")
	p["chat_id"] = allowed
	p["key"] = ""
	call(t, c, "send_text", p, true, "válidos")
	p["key"] = "sample-key"
	call(t, c, "send_text", p, false, "test-id")
	if api.calls.Load() != 1 {
		t.Fatal("incorrect number of sends")
	}
}

func TestInvalidPolicies(t *testing.T) {
	for _, p := range []Policy{{}, {Send: true}, {All: true, Send: true}, {All: true, Chats: []string{allowed}}, {Chats: []string{"*"}}} {
		if p.Validate() == nil {
			t.Fatal("policy should have been rejected")
		}
	}
}

func TestScopedCursor(t *testing.T) {
	seal, err := cursorCipher()
	if err != nil {
		t.Fatal(err)
	}
	a := tools{cipher: seal}
	q := model.MessageQuery{ChatID: allowed, Query: "texto"}
	q.Cursor = a.seal(q, "local sequence")
	if q.Cursor == "local sequence" || q.Cursor == "" {
		t.Fatal("exposed cursor")
	}
	if got, err := a.unseal(q); err != nil || got != "local sequence" {
		t.Fatal("cannot read original cursor", err)
	}
	bad := q
	bad.ChatID = hidden
	if _, err := a.unseal(bad); err == nil {
		t.Fatal("cross-chat cursor")
	}
	bad = q
	bad.Query = ""
	if _, err := a.unseal(bad); err == nil {
		t.Fatal("cross-query cursor")
	}
	bad = q
	bad.Cursor += "x"
	if _, err := a.unseal(bad); err == nil {
		t.Fatal("modified cursor")
	}
}
