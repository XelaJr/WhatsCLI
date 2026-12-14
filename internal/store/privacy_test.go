package store

import (
	"errors"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

func TestEditAndRevokeAuthorChecks(t *testing.T) {
	s := testStore(t)
	original := inbound(groupID, "a", "primera", 100)
	original.ReplyTo = "prev"
	apply(t, s, model.Batch{Messages: []model.Message{original}})
	edit := inbound(groupID, "a", "segunda", 101)
	edit.Edited = true
	for _, spoof := range []model.Message{
		{ChatID: groupID, ID: "a", Timestamp: 120, SenderID: otherID, Edited: true, Text: "suplantación"},
		{ChatID: groupID, ID: "a", Timestamp: 120, SenderID: otherID, Kind: "deleted"},
		{ChatID: groupID, ID: "a", Timestamp: 120, SenderID: directID, FromMe: true, Edited: true, Text: "propio"},
		{ChatID: groupID, ID: "a", Timestamp: 120, Edited: true, Text: "anónimo"},
	} {
		apply(t, s, model.Batch{Messages: []model.Message{spoof}})
		if got := message(t, s, groupID, "a"); got != original {
			t.Fatal("unauthorized mutation", got)
		}
	}
	apply(t, s, model.Batch{Messages: []model.Message{edit}})
	searchIDs(t, s, "", "primera")
	searchIDs(t, s, "", "segunda", "a")
	got := message(t, s, groupID, "a")
	if got.Text != edit.Text || got.Timestamp != 100 || !got.Edited || got.ReplyTo != "prev" {
		t.Fatal("bad edit", got)
	}
	earlier := edit
	earlier.Timestamp = 100
	earlier.Text = "anterior"
	apply(t, s, model.Batch{History: true, Messages: []model.Message{original, earlier}})
	if current := message(t, s, groupID, "a"); current != got {
		t.Fatal("edit rolled back", current)
	}
	deletion := inbound(groupID, "a", "no almacenar", 90)
	deletion.Kind = "deleted"
	apply(t, s, model.Batch{Messages: []model.Message{deletion}})
	apply(t, s, model.Batch{Messages: []model.Message{original, edit}})
	got = message(t, s, groupID, "a")
	if got.Kind != "deleted" || got.Text != "" || got.Edited || got.ReplyTo != "" || got.Timestamp != 100 {
		t.Fatal("reappeared after deletion", got)
	}
	searchIDs(t, s, "", "segunda")
	searchIDs(t, s, "", "almacenar")
	if c := chat(t, s, groupID); c.Unread != 0 || c.Preview != "[Mensaje eliminado]" {
		t.Fatal("bad deletion preview", c)
	}
}

func TestOutOfOrderChanges(t *testing.T) {
	s := testStore(t)
	mine := inbound(groupID, "self", "saliente", 95)
	mine.FromMe = true
	mine.SenderID = ""
	apply(t, s, model.Batch{Messages: []model.Message{
		{ChatID: groupID, ID: "a", Timestamp: 110, Kind: "deleted"},
		{ChatID: groupID, ID: "b", Timestamp: 110, Kind: "deleted", SenderID: otherID},
		{ChatID: groupID, ID: "c", Timestamp: 110, Kind: "text", SenderID: directID, Edited: true, Text: "actualizado"},
		{ChatID: groupID, ID: "c", Timestamp: 105, Kind: "text", SenderID: directID, Edited: true, Text: "primera"},
		{ChatID: groupID, ID: "self", Timestamp: 120, Kind: "text", SenderID: otherID, FromMe: true, Edited: true, Text: "actualizado"},
	}})
	searchIDs(t, s, groupID, "")
	searchIDs(t, s, "", "actualizado")
	apply(t, s, model.Batch{History: true, Messages: []model.Message{
		inbound(groupID, "a", "revocado", 90), inbound(groupID, "b", "válido", 91), inbound(groupID, "c", "superado", 92), mine,
	}})
	if got := message(t, s, groupID, "a"); got.Kind != "deleted" || got.Text != "" {
		t.Fatal(got)
	}
	if got := message(t, s, groupID, "b"); got.Text != "válido" {
		t.Fatal("spoof accepted", got)
	}
	searchIDs(t, s, "", "actualizado", "c", "self")
	searchIDs(t, s, "", "superado")
	searchIDs(t, s, "", "primera")
	searchIDs(t, s, "", "revocado")
	if value, err := s.NextExpiry(t.Context()); err != nil || value != 0 {
		t.Fatal(value, err)
	}
}

func TestClearBeforeRejectsHistoryReplay(t *testing.T) {
	s := testStore(t)
	b := model.Batch{Messages: []model.Message{
		inbound(directID, "a", "antiguo", 10), inbound(directID, "b", "antiguo", 20), inbound(directID, "c", "nuevo", 30),
	}}
	apply(t, s, b)
	apply(t, s, model.Batch{ClearBefore: map[string]int64{directID: 20}})
	apply(t, s, model.Batch{ClearBefore: map[string]int64{directID: 10}})
	apply(t, s, b)
	searchIDs(t, s, directID, "", "c")
	searchIDs(t, s, "", "antiguo")
	if got := chat(t, s, directID); got.Unread != 1 || got.Preview != "nuevo" {
		t.Fatal(got)
	}
	apply(t, s, model.Batch{ClearBefore: map[string]int64{directID: 40}, Messages: b.Messages})
	searchIDs(t, s, directID, "")
	if got := chat(t, s, directID); got.Unread != 0 || got.Preview != "" {
		t.Fatal(got)
	}
}

func TestChatRestrictionMasksAndCacheRemoval(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	b := model.Batch{Chats: []model.Chat{{ID: directID, Name: "Privado"}}, Messages: []model.Message{inbound(directID, "a", "confidencial", 10)}}
	apply(t, s, b)
	apply(t, s, model.Batch{Restricted: map[string]bool{directID: true}, Locked: map[string]bool{directID: true}})
	for _, action := range []model.Batch{
		{},
		{Locked: map[string]bool{directID: false}},
		{Locked: map[string]bool{directID: true}, Restricted: map[string]bool{directID: false}},
	} {
		apply(t, s, action)
		apply(t, s, b)
		if _, err := s.Chat(ctx, directID); !errors.Is(err, model.ErrLocked) {
			t.Fatal(err)
		}
		if _, err := s.Message(ctx, directID, "a"); !errors.Is(err, model.ErrLocked) {
			t.Fatal(err)
		}
		if _, err := s.Messages(ctx, model.MessageQuery{ChatID: directID}); !errors.Is(err, model.ErrLocked) {
			t.Fatal(err)
		}
		if err := s.MarkRead(ctx, directID); !errors.Is(err, model.ErrLocked) {
			t.Fatal(err)
		}
		if _, ok, err := s.Reserve(ctx, "test", outbound("x", "privado")); ok || !errors.Is(err, model.ErrLocked) {
			t.Fatal(err)
		}
		if got, err := s.Chats(ctx, model.ChatQuery{}); err != nil || len(got.Items) != 0 {
			t.Fatal(got, err)
		}
		searchIDs(t, s, "", "confidencial")
	}
	apply(t, s, model.Batch{Locked: map[string]bool{directID: false}})
	searchIDs(t, s, directID, "")
	apply(t, s, model.Batch{Messages: []model.Message{inbound(directID, "new", "nuevo", 20)}})
	searchIDs(t, s, directID, "", "new")
}

func TestAliasMerge(t *testing.T) {
	s := testStore(t)
	a := inbound(lidID, "dup", "compartido", 11)
	a.SenderID = lidID
	b := inbound(directID, "dup", "compartido", 11)
	group := inbound(groupID, "group", "grupo", 20)
	group.SenderID = lidID
	apply(t, s, model.Batch{
		Chats:    []model.Chat{{ID: lidID, Name: "Nombre completo", NamePriority: 3}, {ID: directID, Name: "Apodo", NamePriority: 1}},
		Messages: []model.Message{a, b, group, inbound(lidID, "old", "anterior", 10), inbound(directID, "new", "nuevo", 12)},
	})
	apply(t, s, model.Batch{Messages: []model.Message{
		{ChatID: lidID, ID: "dup", SenderID: lidID, Timestamp: 14, Kind: "deleted"},
		{ChatID: lidID, ID: "late", SenderID: lidID, Timestamp: 15, Kind: "text", Edited: true, Text: "modificado"},
	}})
	apply(t, s, model.Batch{Aliases: map[string]string{lidID: directID}})
	apply(t, s, model.Batch{Aliases: map[string]string{lidID: directID}, Messages: []model.Message{inbound(lidID, "late", "omitido", 13)}})
	searchIDs(t, s, "", "compartido")
	searchIDs(t, s, "", "modificado", "late")
	for _, id := range []string{lidID, directID} {
		c := chat(t, s, id)
		if c.ID != directID || c.Name != "Nombre completo" || c.Timestamp != 13 {
			t.Fatal("failed to merge", c)
		}
		searchIDs(t, s, id, "", "old", "dup", "new", "late")
	}
	if got := message(t, s, groupID, "group"); got.SenderID != directID || got.Sender != "Nombre completo" {
		t.Fatal(got)
	}
	if got, err := s.Chats(t.Context(), model.ChatQuery{}); err != nil || len(got.Items) != 2 {
		t.Fatal(got, err)
	}
	if err := s.Apply(t.Context(), model.Batch{Aliases: map[string]string{lidID: otherID}}); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("conflicting rebind", err)
	}
	if c := chat(t, s, lidID); c.ID != directID {
		t.Fatal(c)
	}
}

func TestAliasesPreserveLocksAndClearBarriers(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	apply(t, s, model.Batch{ClearBefore: map[string]int64{lidID: 100}, Messages: []model.Message{inbound(directID, "old", "privado", 90)}})
	apply(t, s, model.Batch{Aliases: map[string]string{lidID: directID}})
	searchIDs(t, s, directID, "")
	apply(t, s, model.Batch{
		Locked:   map[string]bool{"third@lid": true},
		Messages: []model.Message{inbound(directID, "a", "privado", 110)},
	})
	apply(t, s, model.Batch{Aliases: map[string]string{"third@lid": lidID}})
	for _, id := range []string{directID, lidID, "third@lid"} {
		if _, err := s.Chat(ctx, id); !errors.Is(err, model.ErrLocked) {
			t.Fatal(id, err)
		}
	}
	searchIDs(t, s, "", "privado")
}
