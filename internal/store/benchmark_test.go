package store

import (
	"fmt"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/testutil"
)

func fixture(start, size int) model.Batch {
	msgs := make([]model.Message, size)
	for i := range msgs {
		id := start + i
		jid := fmt.Sprintf("%05d@lid", id/500)
		body := "¿Cómo va todo? Esta tarde vuelvo a la oficina."
		if id%501 == 0 {
			body = "¿Pasamos por la cafetería antes de volver?"
		}
		msgs[i] = inbound(jid, strconv.Itoa(id), body, int64(1700000000+id))
	}
	return model.Batch{History: true, Messages: msgs}
}

func BenchmarkHistory(b *testing.B) {
	s := testStore(b)
	b.ReportAllocs()
	const size = 500
	inserted := 0
	for b.Loop() {
		apply(b, s, fixture(inserted, size))
		inserted += size
	}
	b.ReportMetric(float64(inserted)/b.Elapsed().Seconds(), "messages/s")
}

func BenchmarkHistoryWithMedia(b *testing.B) {
	s := testStore(b)
	b.ReportAllocs()
	const size = 500
	thumbnail := &model.Media{Thumbnail: make([]byte, 2048)}
	inserted := 0
	for b.Loop() {
		batch := fixture(inserted, size)
		for i := 0; i < size; i += 5 {
			m := &batch.Messages[i]
			m.Kind, m.Media = "image", thumbnail
		}
		apply(b, s, batch)
		inserted += size
	}
	b.ReportMetric(float64(inserted)/b.Elapsed().Seconds(), "messages/s")
}

func BenchmarkInbox(b *testing.B) {
	s := testStore(b)
	ctx := b.Context()
	for i := 0; i < 50000; i += 500 {
		apply(b, s, fixture(i, 500))
	}
	b.Run("Chats50", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if result, err := s.Chats(ctx, model.ChatQuery{}); err != nil || len(result.Items) != 50 {
				b.Fatal(err)
			}
		}
	})
	for name, q := range map[string]model.MessageQuery{
		"Messages50":     {ChatID: "00098@lid"},
		"SearchRare":     {Query: "cafeter"},
		"SearchFrequent": {Query: "oficin"},
		"SearchInChat":   {Query: "oficin", ChatID: "00098@lid"},
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if result, err := s.Messages(ctx, q); err != nil || len(result.Items) != 50 {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("Expiry", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := s.NextExpiry(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// Reopening exercises the real encrypted schema and cleanup indexes without
// timing the OS keyring, transport startup or creating a new device.
func BenchmarkReopen(b *testing.B) {
	ctx := b.Context()
	path := filepath.Join(testutil.PrivateDir(b), "existing.db")
	key := testKey()
	s := openTest(b, path, key)
	for i := 0; i < 5000; i += 500 {
		apply(b, s, fixture(i, 500))
	}
	if err := s.Close(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		s, err := Open(ctx, path, key)
		if err != nil {
			b.Fatal(err)
		}
		if err := s.Close(); err != nil {
			b.Fatal(err)
		}
	}
}
