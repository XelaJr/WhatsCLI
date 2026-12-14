package mcpserver

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

// The local index paginates by timestamp and a monotonically increasing row
// number. A scoped MCP client must not see the gaps between unrelated chats.
// Seal cursors to one process and one authorized query, without a token table.
func cursorCipher() (cipher.AEAD, error) {
	var key [32]byte
	rand.Read(key[:])
	block, err := aes.NewCipher(key[:])
	clear(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func scope(q model.MessageQuery) []byte {
	return []byte(q.ChatID + "\x00" + q.Query)
}

func (t tools) seal(q model.MessageQuery, cursor string) string {
	if cursor == "" || t.policy.All {
		return cursor
	}
	data := t.cipher.Seal(nil, nil, []byte(cursor), scope(q))
	return base64.RawURLEncoding.EncodeToString(data)
}

func (t tools) unseal(q model.MessageQuery) (string, error) {
	if q.Cursor == "" || t.policy.All {
		return q.Cursor, nil
	}
	if len(q.Cursor) > 256 || len(q.Query) > 256 {
		return "", model.ErrInvalid
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(q.Cursor)
	if err != nil {
		return "", model.ErrInvalid
	}
	value, err := t.cipher.Open(nil, nil, data, scope(q))
	if err != nil {
		return "", model.ErrInvalid
	}
	return string(value), nil
}
