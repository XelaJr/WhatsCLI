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
