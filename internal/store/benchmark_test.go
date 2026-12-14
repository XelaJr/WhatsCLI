package store

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/model"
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
