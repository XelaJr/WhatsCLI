package store

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/testutil"
)

// Exercise the actual Unicode tokenizer and SQLite MATCH parser. Untrusted
// query syntax must either be normalized to terms or rejected as input.
func FuzzSearch(f *testing.F) {
	s := testStore(f)
	apply(f, s, model.Batch{Messages: []model.Message{
		inbound(directID, "a", "Café y té. 東京 ✨", 100),
		inbound(otherID, "b", "Este resultado está fuera del ámbito.", 100),
	}})
	for _, seed := range []string{"café té", "cafe\u0301", "東京", "✨", "OR * NEAR/12", "a\"; DROP TABLE wc_messages;--", "\x00", "\xff", "body:chat_key:123", "AND (NOT)"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, query string) {
		for _, jid := range []string{"", directID} {
			page, err := s.Messages(t.Context(), model.MessageQuery{ChatID: jid, Query: query})
			if err != nil && !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("unexpected parser failure: %v", err)
			}
			for _, m := range page.Items {
				if jid != "" && m.ChatID != jid {
					t.Fatal("query escaped selected chat")
				}
			}
		}
	})
}

func TestLatinFoldMatchesSQLiteUnicode61(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	if _, err := s.db.ExecContext(ctx, `
		CREATE VIRTUAL TABLE temp.u61_fts USING fts4(body, tokenize=unicode61 "remove_diacritics=2");
		CREATE VIRTUAL TABLE temp.u61_aux USING fts4aux(temp, u61_fts);
	`); err != nil {
		t.Fatal(err)
	}
	for c := 1; c < 256; c++ {
		if _, err := s.db.ExecContext(ctx, "DELETE FROM temp.u61_fts"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, "INSERT INTO temp.u61_fts(body) VALUES(?)", "aa"+string(rune(c))+"bb"); err != nil {
			t.Fatal(err)
		}
		rows, err := s.db.QueryContext(ctx, "SELECT term FROM temp.u61_aux WHERE col='*'")
		if err != nil {
			t.Fatal(err)
		}
		var terms []string
		for rows.Next() {
			var term string
			if err := rows.Scan(&term); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			terms = append(terms, term)
		}
		rows.Close()
		var want rune
		if len(terms) == 1 {
			mid := []rune(terms[0][2 : len(terms[0])-2])
			if len(mid) != 1 {
				t.Fatalf("unexpected token %q for U+%04X", terms[0], c)
			}
			want = mid[0]
		}
		if got := latinFold[c]; got != want {
			t.Fatalf("U+%04X (%q): latinFold=%U, SQLite unicode61=%U", c, rune(c), got, want)
		}
	}
}

func TestSchemaV1MigrationPreservesDataAndPreviews(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(testutil.PrivateDir(t), "v1.db")
	key := testKey()
	s := openTest(t, path, key)
	apply(t, s, model.Batch{
		Chats:    []model.Chat{{ID: directID, Name: "Clara", NamePriority: 3, Timestamp: 100}},
		Messages: []model.Message{inbound(directID, "m1", "hola café", 100)},
	})
	// Downgrade the schema to v1 to verify automatic migration on reopen.
	if _, err := s.db.ExecContext(ctx, `
		DROP TRIGGER wc_media_remove;
		DROP TABLE wc_media;
		DROP TABLE wc_display;
		DROP TRIGGER wc_preview_delete;
		DROP TRIGGER wc_preview_update;
		ALTER TABLE wc_chats DROP COLUMN preview;
		ALTER TABLE wc_chats DROP COLUMN preview_ts;
		ALTER TABLE wc_chats DROP COLUMN preview_exp;
		ALTER TABLE wc_chats DROP COLUMN preview_dirty;
		PRAGMA user_version = 1;
	`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTest(t, path, key)
	c, err := reopened.Chat(ctx, directID)
	if err != nil || c.Preview != "hola café" || c.Name != "Clara" {
		t.Fatalf("migrated chat mismatch: %+v %v", c, err)
	}
	apply(t, reopened, model.Batch{Messages: []model.Message{inbound(directID, "m2", "nuevo mensaje", 200)}})
	c, err = reopened.Chat(ctx, directID)
	if err != nil || c.Preview != "nuevo mensaje" {
		t.Fatalf("post-migration preview mismatch: %+v %v", c, err)
	}
}

func TestSearchCacheTracksReceiptsAndRestoredMedia(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	m := outbound("out", "playa")
	m.Status = "sent"
	m.Kind = "image"
	apply(t, s, model.Batch{Messages: []model.Message{m}})
	check := func(status string, missing bool) model.Message {
		t.Helper()
		var got model.Message
		for _, id := range []string{"", directID} {
			page, err := s.Messages(ctx, model.MessageQuery{ChatID: id, Query: m.Text})
			if err != nil || len(page.Items) != 1 {
				t.Fatal(page, err)
			}
			got = page.Items[0]
			if got.Status != status || got.MediaMissing != missing {
				t.Fatalf("search in %q: status=%q, missing=%t, want %q, %t", id, got.Status, got.MediaMissing, status, missing)
			}
		}
		return got
	}
	check("sent", true)
	apply(t, s, model.Batch{Receipts: []model.Receipt{{ChatID: directID, IDs: []string{m.ID}, Status: "delivered"}}})
	check("delivered", true)
	apply(t, s, model.Batch{Receipts: []model.Receipt{{ChatID: directID, IDs: []string{"other", m.ID}, Status: "read"}}})
	restore := check("read", true)
	restore.Media = &model.Media{Thumbnail: []byte("photo")}
	if err := s.RestoreMedia(ctx, []model.Message{restore}); err != nil {
		t.Fatal(err)
	}
	check("read", false)
}

func TestSearchHydrationKeepsOriginalSnapshot(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	original := inbound(directID, "original", "playa", 100)
	apply(t, s, model.Batch{Messages: []model.Message{original}})
	tx, err := s.reader().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var seq int64
	if err := tx.QueryRowContext(ctx, "SELECT seq FROM wc_messages WHERE jid=?", directID).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	// The same row number can belong to another account before hydration.
	if err := s.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	apply(t, s, model.Batch{Messages: []model.Message{inbound(otherID, "different", "privado", 100)}})
	var result model.Messages
	var ts, last int64
	err = hydrateMatchedSeqs(ctx, tx, messageColumnsChatFast, true, nil, directID, []int64{seq}, &result, &ts, &last)
	if err != nil || len(result.Items) != 1 || result.Items[0] != original {
		t.Fatalf("mixed search snapshots: %+v %v", result, err)
	}
}
