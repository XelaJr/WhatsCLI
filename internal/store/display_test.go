package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/testutil"
)

func TestDisplayMigrationAndProfileIsolation(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(testutil.PrivateDir(t), "v2.db")
	key := testKey()
	s := openTest(t, path, key)
	m := inbound(directID, "a", "[Imagen] excursión", 100)
	m.Kind = "image"
	apply(t, s, model.Batch{Messages: []model.Message{m}})
	_, err := s.DB().ExecContext(ctx, `
		DROP TRIGGER wc_media_remove;
		DROP TABLE wc_media;
		DROP TABLE wc_display;
		PRAGMA user_version=2;`)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, path, key)
	if got, err := s.Display(ctx); err != nil || got != (model.Display{}) {
		t.Fatal("expected private defaults on upgrade", got, err)
	}
	searchIDs(t, s, directID, "excursion", m.ID)
	if _, err := s.Media(ctx, m); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("old message acquired an image without a sync")
	}
	checkPage := func(missing bool) {
		t.Helper()
		for _, query := range []string{"", "excursion"} {
			page, err := s.Messages(ctx, model.MessageQuery{ChatID: directID, Query: query})
			if err != nil || len(page.Items) != 1 {
				t.Fatal("missing migrated message", err)
			}
			got := page.Items[0]
			if got.MediaMissing != missing || got.Media != nil || got.Text != m.Text {
				t.Fatal("wrong media availability or attachment bytes on the text path")
			}
			if out, err := json.Marshal(got); err != nil || bytes.Contains(out, []byte("MediaMissing")) {
				t.Fatal("local media availability exposed in JSON")
			}
		}
	}
	checkPage(true)
	settings := model.Display{ShowMedia: true, KeepVisible: true}
	if err = s.SaveDisplay(ctx, settings); err != nil {
		t.Fatal(err)
	}
	m.Media = &model.Media{Thumbnail: []byte("private")}
	apply(t, s, model.Batch{History: true, Messages: []model.Message{m}})
	checkPage(false)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, path, key)
	if d, err := s.Display(ctx); err != nil || d != settings {
		t.Fatal("settings lost across restart", d, err)
	}
	if data, err := s.Media(ctx, m); err != nil || !bytes.Equal(data.Thumbnail, m.Media.Thumbnail) {
		t.Fatal("resync did not fill missing thumbnail", err)
	}
	// A second sync can add a full-size reference to an existing thumbnail
	// without overwriting trusted fields from the first accepted message.
	m.Media = &model.Media{Thumbnail: []byte("replacement"), Download: []byte("original")}
	apply(t, s, model.Batch{History: true, Messages: []model.Message{m}})
	if data, err := s.Media(ctx, m); err != nil || string(data.Thumbnail) != "private" || string(data.Download) != "original" {
		t.Fatal("resync should only fill missing media fields", err)
	}
	if err = s.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Display(ctx); err != nil || got != (model.Display{}) {
		t.Fatal("settings leaked to the next account")
	}
	assertNoMedia(t, s, m)
}

func assertNoMedia(t *testing.T, s *Store, m model.Message) {
	t.Helper()
	if _, err := s.Media(t.Context(), m); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("private media lookup returned %v", err)
	}
	var n int
	if err := s.DB().QueryRow("SELECT count(*) FROM wc_media").Scan(&n); err != nil || n != 0 {
		t.Fatal("orphaned media stored", n, err)
	}
}

func TestMediaFollowsMessagePrivacy(t *testing.T) {
	m := inbound(groupID, "photo", "[Imagen] costa", 50)
	m.Kind = "image"
	m.Media = &model.Media{Download: []byte("private-reference")}
	revoked := model.Message{ID: m.ID, ChatID: m.ChatID, Kind: "deleted", Timestamp: 80}
	expired := m
	expired.ExpiresAt = 60
	for name, change := range map[string]model.Batch{
		"lock":     {Locked: map[string]bool{m.ChatID: true}},
		"restrict": {Restricted: map[string]bool{m.ChatID: true}},
		"clear":    {ClearBefore: map[string]int64{m.ChatID: 70}},
		"revoke":   {Messages: []model.Message{revoked}},
		"expire":   {Messages: []model.Message{expired}},
	} {
		t.Run(name, func(t *testing.T) {
			s := testStore(t)
			b := model.Batch{Messages: []model.Message{m}}
			apply(t, s, b)
			if _, err := s.Media(t.Context(), m); err != nil {
				t.Fatal(err)
			}
			apply(t, s, change)
			assertNoMedia(t, s, m)
			apply(t, s, b)
			assertNoMedia(t, s, m)
		})
	}
}

func TestMediaIdentityAndTextBoundaries(t *testing.T) {
	s := testStore(t)
	m := inbound(lidID, "st", "[Sticker]", 100)
	m.SenderID, m.Kind = lidID, "sticker"
	apply(t, s, model.Batch{Messages: []model.Message{m}})
	spoof := m
	spoof.SenderID, spoof.Media = otherID, &model.Media{Thumbnail: []byte("wrong")}
	apply(t, s, model.Batch{Messages: []model.Message{spoof}})
	assertNoMedia(t, s, m)
	m.Media = &model.Media{Thumbnail: []byte("private")}
	apply(t, s, model.Batch{Messages: []model.Message{m}})
	apply(t, s, model.Batch{Aliases: map[string]string{lidID: directID}})
	if _, err := s.Media(t.Context(), m); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("stale JID could retrieve media")
	}
	got := message(t, s, directID, m.ID)
	if got.Media != nil {
		t.Fatal("ordinary reads disclosed image data")
	}
	if data, err := s.Media(t.Context(), got); err != nil || !bytes.Equal(data.Thumbnail, m.Media.Thumbnail) {
		t.Fatal("reconciled message lost its image", err)
	}
	if out, err := json.Marshal(m); err != nil || bytes.Contains(out, []byte("Media")) || bytes.Contains(out, []byte("cHJpdmF0ZQ")) {
		t.Fatal("private payload in JSON")
	}
	searchIDs(t, s, directID, "private")
}

func TestOverlappingHistoryKeepsOnlyMatchingMedia(t *testing.T) {
	s := testStore(t)
	var batch model.Batch
	for _, id := range []string{"same", "other-time", "other-sender", "existing"} {
		src := inbound(lidID, id, "[Imagen]", 100)
		src.SenderID, src.Kind = lidID, "image"
		src.Media = &model.Media{Thumbnail: []byte("src"), Download: []byte("ref")}
		dst := src
		dst.ChatID, dst.SenderID, dst.Media = directID, directID, nil
		switch id {
		case "other-time":
			dst.Timestamp++
		case "other-sender":
			dst.SenderID = otherID
		case "existing":
			dst.Media = &model.Media{Thumbnail: []byte("dst")}
		}
		batch.Messages = append(batch.Messages, src, dst)
	}
	apply(t, s, batch)
	apply(t, s, model.Batch{Aliases: map[string]string{lidID: directID}})
	for id, expected := range map[string]string{"same": "src", "other-time": "", "other-sender": "", "existing": "dst"} {
		data, err := s.Media(t.Context(), message(t, s, directID, id))
		if string(data.Thumbnail) != expected || (expected == "" && !errors.Is(err, model.ErrNotFound)) {
			t.Errorf("%s: wrong media after history merge (%v)", id, err)
		}
		if expected != "" && string(data.Download) != "ref" {
			t.Errorf("%s: lost the attachment while merging thumbnails", id)
		}
	}
}

func TestExpiredDuplicateInMediaBatch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		history bool
		unread  int
	}{{"history", true, 0}, {"live", false, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			photo := inbound(directID, "photo", "temporal", 100)
			photo.Kind = "image"
			photo.Media = &model.Media{Thumbnail: []byte("private")}
			// A fuller copy can supply a timer missing from the first one.
			expired := photo
			expired.Media, expired.ExpiresAt = nil, 101
			text := inbound(directID, "text", "visible", 99)
			apply(t, s, model.Batch{History: tc.history, Messages: []model.Message{photo, text, expired}})
			apply(t, s, model.Batch{History: true, Messages: []model.Message{photo}})
			searchIDs(t, s, directID, "", text.ID)
			searchIDs(t, s, "", photo.Text)
			assertNoMedia(t, s, photo)
			if c := chat(t, s, directID); c.Preview != text.Text || c.Unread != tc.unread {
				t.Fatalf("expired duplicate affected preview or badge: %+v", c)
			}
		})
	}
}

func TestMediaMigrationFromV3(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(testutil.PrivateDir(t), "v3.db")
	key := testKey()
	s := openTest(t, path, key)
	photo := inbound(directID, "photo", "playa", 100)
	photo.Kind = "image"
	missing := photo
	missing.ID = "missing"
	photo.Media = &model.Media{Thumbnail: []byte("private")}
	apply(t, s, model.Batch{Messages: []model.Message{photo, missing}})
	// v0.2.1 stored attachment presence only in wc_media.
	if _, err := s.DB().ExecContext(ctx, `
		DROP TRIGGER wc_media_remove;
		ALTER TABLE wc_messages DROP COLUMN has_media;
		CREATE TRIGGER wc_media_remove AFTER UPDATE OF kind ON wc_messages
		WHEN OLD.kind IN ('image','sticker') AND NEW.kind<>OLD.kind BEGIN
			DELETE FROM wc_media WHERE seq=OLD.seq;
		END;
		DROP INDEX wc_chats_meta;
		DROP INDEX wc_messages_sender_nonempty;
		CREATE INDEX wc_messages_sender ON wc_messages(sender_id);
		PRAGMA user_version=3;`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, path, key)
	if message(t, s, directID, photo.ID).MediaMissing || !message(t, s, directID, missing.ID).MediaMissing {
		t.Fatal("incorrect attachment presence after schema upgrade")
	}
	if got, err := s.Media(ctx, photo); err != nil || !bytes.Equal(got.Thumbnail, photo.Media.Thumbnail) {
		t.Fatal("lost attachment after schema upgrade", err)
	}
	searchIDs(t, s, "", "playa", photo.ID, missing.ID)
	apply(t, s, model.Batch{Messages: []model.Message{{ChatID: directID, ID: photo.ID, Kind: "deleted", Timestamp: 120}}})
	assertNoMedia(t, s, photo)
}
