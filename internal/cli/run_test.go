package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/XelaJr/WhatsCLI/internal/app"
	"github.com/XelaJr/WhatsCLI/internal/demo"
	"github.com/XelaJr/WhatsCLI/internal/mcpserver"
	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/testutil"
	"github.com/XelaJr/WhatsCLI/internal/vault"
	"github.com/zalando/go-keyring"
)

func invoke(t *testing.T, dir, text string, exit int, args ...string) (string, string) {
	t.Helper()
	var out, diag bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	args = append([]string{"--data-dir", dir}, args...)
	actual := run(ctx, args, "test-version", strings.NewReader(text), &out, &diag, false, false)
	if exit != actual {
		t.Fatalf("%v returned %d, want %d. stdout=%q stderr=%q", args, actual, exit, out.String(), diag.String())
	}
	return out.String(), diag.String()
}

func query(t *testing.T, dir, text string, exit int, args ...string) json.RawMessage {
	t.Helper()
	stdout, stderr := invoke(t, dir, text, exit, append(args, "--json")...)
	if stderr != "" || strings.Count(stdout, "\n") != 1 {
		t.Fatalf("expected one JSON record, got %q and %q", stdout, stderr)
	}
	var e struct {
		Version int `json:"v"`
		OK      bool
		Data    json.RawMessage
		Error   *failure
	}
	if err := json.Unmarshal([]byte(stdout), &e); err != nil || e.Version != 1 || e.OK != (exit == 0) {
		t.Fatal(err, stdout)
	}
	if exit == 0 {
		if e.Data == nil || e.Error != nil {
			t.Fatal(stdout)
		}
		return e.Data
	}
	if e.Error == nil || e.Error.Message == "" || e.Error.Code == "" || e.Data != nil {
		t.Fatal(stdout)
	}
	return nil
}

func TestLicenseWithoutProfile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "no-profile")
	output, diag := invoke(t, dir, "", 0, "license")
	if diag != "" {
		t.Fatal(diag)
	}
	for _, s := range []string{"GPL-3.0-only", "END OF TERMS AND CONDITIONS", "go.mau.fi/libsignal", "ZETETIC LLC", "OpenSSL"} {
		if !strings.Contains(output, s) {
			t.Errorf("missing license text %q", s)
		}
	}
	var data string
	if err := json.Unmarshal(query(t, dir, "", 0, "license"), &data); err != nil || data != output {
		t.Fatal("JSON license differs from the text version", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("license opened a profile", err)
	}
}

func TestJSONDemo(t *testing.T) {
	dir := t.TempDir()
	data := query(t, dir, "", 0, "--demo", "chats", "--limit", "1")
	var page model.Chats
	if err := json.Unmarshal(data, &page); err != nil || len(page.Items) != 1 || page.Items[0].ID != demo.PrimaryChat || page.Next == "" {
		t.Fatal(err, string(data))
	}
	query(t, dir, "", 0, "chats", "--demo", "--filter", "unread", "--cursor", page.Next)
	query(t, dir, "", 0, "sync", "--demo")
	query(t, dir, "", 0, "status", "--demo")
	query(t, dir, "", 0, "messages", "--demo", "--chat", demo.PrimaryChat, "--sync")
	query(t, dir, "", 0, "--demo", "messages", demo.PrimaryChat)
	query(t, dir, "", 0, "--demo", "search", "cafe", "--chat", demo.PrimaryChat)
	query(t, dir, "", 0, "--demo", "chats", "--query", "montana")
	query(t, dir, "", 0, "--demo", "search", "--query", "faro")
	query(t, dir, "", 2, "--demo", "messages", "wrong-id")
	query(t, dir, "", 2, "--demo", "chats", "--cursor", "bad")
	query(t, dir, "", 2, "--demo", "search", "!!!")
	query(t, dir, "", 0, "version")
	query(t, dir, "", 0, "help")
	cmd := []string{"--demo", "send", "--to", demo.PrimaryChat, "--stdin"}
	msg := "Contenido privado"
	var preview sendResult
	data = query(t, dir, msg+"\r\n", 0, cmd...)
	if err := json.Unmarshal(data, &preview); err != nil || !preview.DryRun || preview.ID != "" || preview.Bytes != len(msg) || bytes.Contains(data, []byte(msg)) {
		t.Fatal(err, string(data))
	}
	cmd = append(cmd, "--confirm", "--key", "attempt-1", "--reply-to", "demo-01-02")
	data = query(t, dir, msg, 0, cmd...)
	if err := json.Unmarshal(data, &preview); err != nil || preview.DryRun || !strings.HasPrefix(preview.ID, "demo-") || bytes.Contains(data, []byte(msg)) {
		t.Fatal(err, string(data))
	}
	query(t, dir, "\x1b[0m", 2, cmd...)
	query(t, dir, "", 2, cmd...)
	query(t, dir, strings.Repeat("x", model.MaxTextBytes+4), 2, cmd...)
	query(t, dir, "", 2, "--demo", "send", "--to", demo.PrimaryChat, "--stdin", "--confirm")
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatal("demo modified the supplied profile", err)
	}
}

func TestJSONAgainstSharedServer(t *testing.T) {
	dir, err := os.MkdirTemp("", "wc-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	host, err := app.Open(t.Context(), app.Options{Demo: true, Share: true, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	cmd := []string{"--demo", "send", "--to", demo.PrimaryChat, "--stdin", "--confirm", "--key", "k1"}
	query(t, dir, "Hola", 5, cmd...)
	query(t, dir, "", 0, "--demo", "chats", "--sync")
	if err = host.Close(); err != nil {
		t.Fatal(err)
	}
	host, err = app.Open(t.Context(), app.Options{Demo: true, ShareSend: true, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	a := query(t, dir, "Hola", 0, cmd...)
	b := query(t, dir, "Hola", 0, cmd...)
	if !bytes.Equal(a, b) {
		t.Fatal("idempotency key did not yield identical receipt")
	}
	query(t, dir, "Otro", 6, cmd...)
}

func TestHumanOutput(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "profile")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--help"}, "WhatsCLI"},
		{[]string{"--version"}, "test-version"},
		{[]string{"--demo", "messages", demo.PrimaryChat, "-n", "2"}, "debajo del reloj"},
		{[]string{"--demo", "chats", "--filter", "group"}, "Club de montaña"},
		{[]string{"--demo", "status"}, "Sincronizado"},
		{[]string{"--demo", "send", "--to", demo.PrimaryChat, "--stdin"}, "Vista previa"},
		{[]string{"--demo", "send", "--to", demo.PrimaryChat, "--stdin", "--key", "x", "--confirm"}, "Envío confirmado"},
	} {
		out, diag := invoke(t, dir, "test", 0, tc.args...)
		if diag != "" || !strings.Contains(out, tc.want) {
			t.Fatal(tc.args, out, diag)
		}
	}
	invoke(t, dir, "", 2, "login")
	out, _ := invoke(t, dir, "", 0, "status")
	if !strings.Contains(out, "Sin vincular") {
		t.Fatal(out)
	}
}

func TestNoAccountOrSideEffects(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "empty")
	query(t, dir, "", 0, "status")
	query(t, dir, "", 3, "chats")
	query(t, dir, "", 3, "sync")
	query(t, dir, "", 2, "logout")
	query(t, dir, "", 2, "forget")
	query(t, dir, "", 2, "send", "--to", demo.PrimaryChat, "--text", "SECRET")
	query(t, dir, "", 2, "chats", "--limit", "500")
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a command created an implicit profile")
	}
	keyring.MockInit()
	defer keyring.MockRestore()
	s, err := app.Open(t.Context(), app.Options{Dir: dir, AllowPair: true})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	query(t, dir, "", 0, "status")
	query(t, dir, "", 3, "chats")
	query(t, dir, "", 3, "logout", "--confirm")
	query(t, dir, "", 0, "forget", "--confirm")
}

func TestOutputFiltersControlSequences(t *testing.T) {
	malicious := "\x1b]52;c;eA==\a\u009b31m\u202e hello\nsecondary"
	got := safe(malicious)
	if strings.ContainsAny(got, "\x1b\a\u009b\u202e\n") {
		t.Fatal("control sequence was printed")
	}
	var out bytes.Buffer
	p := output{out: &out, json: true}
	if err := p.emit(malicious); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(out.String(), "\x1b\a\u009b\u202e") {
		t.Fatal("control sequence was serialized raw")
	}
	var e struct{ Data string }
	if json.Unmarshal(out.Bytes(), &e) != nil || e.Data != malicious {
		t.Fatal("JSON was not lossless")
	}
	if d, _ := describe(fmt.Errorf("private message input %s", malicious)); strings.Contains(d.Message, "private") {
		t.Fatal("raw error exposed")
	}
}

func TestArgGuards(t *testing.T) {
	for _, args := range [][]string{
		{"--unknown"}, {"messages"}, {"send"}, {"send", "--to", "abc"}, {"search", ""}, {"helpme"},
		{"chats", "--filter", "all"}, {"status", "--sync"}, {"status", "--timeout", "0s"},
		{"mcp"}, {"mcp", "--all-chats", "--allow-send"}, {"mcp", "--allow-chat", "*"},
		{"mcp", "--allow-chat", demo.PrimaryChat, "--allow-send", "--offline"},
		{"serve", "--confirm"}, {"--offline", "--share-send"}, {"logout", "--confirm", "extra"},
		{"forget", "--demo", "--confirm"}, {"login", "--passphrase-fd", "0"}, {"--demo", "--passphrase"},
	} {
		if _, err := parse(args); err == nil {
			t.Error("accepted", args)
		}
	}
	o, err := parse([]string{"mcp", "--allow-chat", demo.PrimaryChat, "--allow-chat", "12@g.us", "--allow-send"})
	if err != nil || len(o.policy.Chats) != 2 || !o.policy.Send {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		e    error
		code int
	}{
		{mcpserver.ErrScope, 2}, {vault.ErrPassword, 3}, {vault.ErrBusy, 4}, {context.DeadlineExceeded, 4}, {model.ErrLocked, 5}, {model.ErrUnknown, 6}, {context.Canceled, 130},
	} {
		if _, exit := describe(tc.e); exit != tc.code {
			t.Fatal(tc.e, exit)
		}
	}
}

func TestPasswordDescriptor(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	want := "Una frase larga y ficticia con acentos y ñ"
	if _, err = fmt.Fprint(w, want, "\r\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	fd, err := testutil.Dup(r)
	if err != nil {
		t.Fatal(err)
	}
	b, err := passwordFD(t.Context(), fd)
	if err != nil || string(b) != want {
		t.Fatal("password input", err)
	}
}

func TestPasswordDescriptorRejectsStandardStreams(t *testing.T) {
	for _, file := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
		if _, err := passwordFD(t.Context(), int(file.Fd())); !errors.Is(err, vault.ErrPassword) {
			t.Fatal("standard stream accepted as a password source", err)
		}
	}
}

func TestPasswordPipeRespectsDeadline(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	fd, err := testutil.Dup(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString("incomplete synthetic input"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if data, err := passwordFD(ctx, fd); !errors.Is(err, context.DeadlineExceeded) || len(data) != 0 {
		t.Fatal("partial secret returned or timeout ignored", err)
	}
}

func TestOpenPipeIsBounded(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if _, err = w.WriteString("partial"); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	start := time.Now()
	exit := run(t.Context(), []string{"send", "--to", demo.PrimaryChat, "--stdin", "--demo", "--json", "--timeout", "30ms"}, "test", r, &out, &diag, false, false)
	if exit != 4 || time.Since(start) > time.Second || !strings.Contains(out.String(), "timeout") {
		t.Fatal(exit, out.String())
	}
}

func TestPasswordFilePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fake-password")
	if err := os.WriteFile(path, []byte("absolutely synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := testutil.GrantRead(path); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fd, err := testutil.Dup(f)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := passwordFD(t.Context(), fd); !errors.Is(err, vault.ErrPermissions) {
		t.Fatal(err)
	}
}

func TestOutputFastScanAndDateFormat(t *testing.T) {
	// Verify appendDate matches time.Format("02/01/06 15:04") exactly.
	for _, ts := range []int64{0, 1, 1700000000, 1735689599, 1767225600} {
		var b strings.Builder
		appendDate(&b, ts)
		want := "—"
		if ts != 0 {
			want = time.Unix(ts, 0).Local().Format("02/01/06 15:04")
		}
		if b.String() != want {
			t.Fatalf("ts=%d: appendDate=%q, want %q", ts, b.String(), want)
		}
	}
	// Verify clean multi-byte UTF-8 (Latin, CJK, Arabic, Emoji, punctuation) passes unchanged.
	clean := "Hola café ñ ¿¡ — … › 日本語 مرحبا 👩‍💻🎉"
	if got := safe(clean); got != clean {
		t.Fatalf("safe altered clean text: %q", got)
	}
	// Verify all C1, Arabic bidi, Unicode bidi, and line/para separators are caught.
	for _, bad := range []string{"\x7f", "\u0080", "\u009b", "\u009f", "\u061c", "\u200e", "\u200f", "\u202a", "\u202e", "\u2066", "\u2069"} {
		s := "pre" + bad + "post"
		if got := safe(s); got != "pre post" {
			t.Fatalf("safe(%q) = %q, want %q", s, got, "pre post")
		}
		var buf bytes.Buffer
		if err := (output{out: &buf, json: true}).emit(s); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(buf.String(), bad) {
			t.Fatalf("writeJSON left %q unescaped in %s", bad, buf.String())
		}
		var e struct{ Data string }
		if err := json.Unmarshal(buf.Bytes(), &e); err != nil || e.Data != s {
			t.Fatalf("writeJSON round-trip failed for %q: %v %q", bad, err, e.Data)
		}
	}
	for _, sep := range []string{"\u2028", "\u2029"} {
		if got := safe("a" + sep + "b"); got != "a b" {
			t.Fatalf("safe(%q) = %q, want %q", sep, got, "a b")
		}
	}
}

// Message text comes from the network and may not be valid UTF-8. A lead
// byte must not let the bytes after it reach the terminal unchecked.
func TestOutputFiltersControlsInInvalidUTF8(t *testing.T) {
	leads := []string{"\xc2", "\xd8", "\xe2", "\xe2\x80", "\xe2\x81", "\xf0\x9f", "\xc3", "\xe2\x28"}
	controls := []string{"\x1b]52;c;eA==\a", "\x1b[2J", "\a", "\x00", "\x7f", "\u009b31m", "\u202e", "\u2066"}
	clean := func(s string) bool {
		for _, r := range s {
			if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
				return false
			}
		}
		return !strings.ContainsAny(s, "\x1b\a\x00\x7f")
	}
	for _, lead := range leads {
		for _, control := range controls {
			for _, s := range []string{lead + control, "hola " + lead + control + " adiós", lead + lead + control, control + lead} {
				if got := safe(s); !clean(got) {
					t.Errorf("safe(%q) = %q", s, got)
				}
			}
		}
	}
	var out bytes.Buffer
	p := output{out: &out}
	page := model.Messages{Items: []model.Message{{ChatID: "1@s.whatsapp.net", Sender: "\xc2\x1b]0;x\a", Text: "\xe2\x1b[2J\xd8\a"}}}
	if err := p.emit(page); err != nil || !clean(strings.TrimSuffix(out.String(), "\n")) {
		t.Fatalf("%q %v", out.String(), err)
	}
	// Truncated sequences without controls still pass through unchanged.
	for _, s := range []string{"\xc2", "a\xe2\x80", "\xd8z", "caf\xc3"} {
		if got := safe(s); got != s {
			t.Errorf("safe(%q) = %q", s, got)
		}
	}
}
