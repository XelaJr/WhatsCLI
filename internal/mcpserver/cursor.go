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

func appendScope(dst []byte, q model.MessageQuery) []byte {
	dst = append(dst, q.ChatID...)
	dst = append(dst, 0)
	return append(dst, q.Query...)
}

func (t tools) seal(q model.MessageQuery, cursor string) string {
	if cursor == "" || t.policy.All {
		return cursor
	}
	var aadBuf [384]byte
	aad := appendScope(aadBuf[:0], q)
	var ptBuf [128]byte
	pt := append(ptBuf[:0], cursor...)
	var ctBuf [192]byte
	data := t.cipher.Seal(ctBuf[:0], nil, pt, aad)
	var encBuf [256]byte
	if n := base64.RawURLEncoding.EncodedLen(len(data)); n <= len(encBuf) {
		base64.RawURLEncoding.Encode(encBuf[:n], data)
		return string(encBuf[:n])
	}
	return base64.RawURLEncoding.EncodeToString(data)
}

func (t tools) unseal(q model.MessageQuery) (string, error) {
	if q.Cursor == "" || t.policy.All {
		return q.Cursor, nil
	}
	if len(q.Cursor) > 256 || len(q.Query) > 256 {
		return "", model.ErrInvalid
	}
	var srcBuf [256]byte
	src := append(srcBuf[:0], q.Cursor...)
	var ctBuf [256]byte
	n, err := base64.RawURLEncoding.Strict().Decode(ctBuf[:], src)
	if err != nil {
		return "", model.ErrInvalid
	}
	var aadBuf [384]byte
	aad := appendScope(aadBuf[:0], q)
	var ptBuf [256]byte
	value, err := t.cipher.Open(ptBuf[:0], nil, ctBuf[:n], aad)
	if err != nil {
		return "", model.ErrInvalid
	}
	return string(value), nil
}
