package store

import (
	"errors"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/model"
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
