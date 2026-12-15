package vault

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/zalando/go-keyring"
	"golang.org/x/crypto/argon2"
)

const (
	service          = "WhatsCLI"
	ringMode         = "keyring-v1"
	passwordMode     = "argon2id-v1"
	MaxPasswordBytes = 1024
)

var (
	ErrKeyring      = errors.New("no se pudo recuperar la clave, desbloquea el llavero del sistema")
	ErrPassword     = errors.New("hace falta una frase de paso, abre una terminal o utiliza --passphrase-fd")
	ErrWeakPassword = errors.New("elige una frase de paso de al menos 12 caracteres y hasta 1024 bytes")
	ErrMismatch     = errors.New("las frases de paso no coinciden")
	ErrMode         = errors.New("este perfil ya usa el llavero del sistema, omite la opción de frase de paso")
)

// Prompt is only called when a passphrase is needed. It must not read the
// message input stream, which may contain a CLI payload or MCP traffic.
type Prompt func(create bool) ([]byte, error)

type Keys struct {
	UsePassword bool
	Prompt      Prompt
}

func (p *Profile) metadata() (mode, id string, err error) {
	if p.lock == nil {
		return "", "", ErrBusy
	}
	path := filepath.Join(p.Dir, metaName)
	found, err := privateFile(path)
	if err != nil {
		return "", "", err
	}
	dbFound := false
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		exists, e := privateFile(p.Database() + suffix)
		if e != nil {
			return "", "", e
		}
		dbFound = dbFound || exists
	}
	if !found {
		if dbFound {
			return "", "", ErrDamaged
		}
		return "", "", ErrEmpty
	}
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return "", "", ErrPath
	}
	defer f.Close()
	var buf [64]byte
	n, err := io.ReadFull(f, buf[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", "", ErrPath
	}
	data := buf[:n]
	sep := bytes.IndexByte(data, ':')
	if sep < 0 {
		return "", "", ErrDamaged
	}
	switch string(data[:sep]) {
	case ringMode:
		mode = ringMode
	case passwordMode:
		mode = passwordMode
	default:
		return "", "", ErrDamaged
	}
	rawID := data[sep+1:]
	if len(rawID) != 32 {
		return "", "", ErrDamaged
	}
	var decoded [16]byte
	if _, err = hex.Decode(decoded[:], rawID); err != nil {
		return "", "", ErrDamaged
	}
	return mode, string(rawID), nil
}

func passwordKey(prompt Prompt, salt string, create bool) ([32]byte, error) {
	if prompt == nil {
		return [32]byte{}, ErrPassword
	}
	pass, err := prompt(create)
	defer clear(pass)
	if err != nil {
		return [32]byte{}, err
	}
	if len(pass) > MaxPasswordBytes || !utf8.Valid(pass) || utf8.RuneCount(bytes.TrimSpace(pass)) < 12 {
		return [32]byte{}, ErrWeakPassword
	}
	nonce, err := hex.DecodeString(salt)
	if err != nil {
		return [32]byte{}, ErrDamaged
	}
	// Argon2id, RFC 9106 second recommended profile. Never persist a
	// password verifier alongside the encrypted session.
	derived := argon2.IDKey(pass, nonce, 3, 64*1024, 4, 32)
	defer clear(derived)
	return [32]byte(derived), nil
}

func ringKey(id string) ([32]byte, error) {
	var key [32]byte
	raw, err := keyring.Get(service, id)
	if err != nil || len(raw) != 64 {
		return key, ErrKeyring
	}
	var rawBuf [64]byte
	copy(rawBuf[:], raw)
	defer clear(rawBuf[:])
	if _, err := hex.Decode(key[:], rawBuf[:]); err != nil || key == [32]byte{} {
		clear(key[:])
		return [32]byte{}, ErrKeyring
	}
	return key, nil
}

func createRingKey(id string) ([32]byte, error) {
	var key [32]byte
	rand.Read(key[:])
	if err := keyring.Set(service, id, hex.EncodeToString(key[:])); err != nil {
		return [32]byte{}, ErrKeyring
	}
	check, err := ringKey(id)
	if err != nil || subtle.ConstantTimeCompare(key[:], check[:]) != 1 {
		_ = keyring.Delete(service, id)
		return [32]byte{}, ErrKeyring
	}
	return key, nil
}

// Desktop keyring APIs can wait indefinitely for an unlock dialog. The CLI
// must still honor its deadline and release the profile lock on Ctrl+C.
// Only the caller ever writes profile files. A late creation can delete its
// own random, unpublished key, but must never touch a pre-existing one.
func requestRingKey(ctx context.Context, id string, create bool) ([32]byte, error) {
	if err := ctx.Err(); err != nil {
		return [32]byte{}, err
	}
	type result struct {
		key [32]byte
		err error
	}
	ready := make(chan result)
	go func() {
		get := ringKey
		if create {
			get = createRingKey
		}
		key, err := get(id)
		defer clear(key[:])
		select {
		case ready <- result{key, err}:
		case <-ctx.Done():
			if create && err == nil {
				_ = keyring.Delete(service, id)
			}
		}
	}()
	select {
	case r := <-ready:
		return r.key, r.err
	case <-ctx.Done():
		return [32]byte{}, ctx.Err()
	}
}

// Unlock generates a key only when the profile is genuinely new. Losing
// access to a pre-existing keyring must never silently reinitialize it.
func (p *Profile) Unlock(ctx context.Context, opts Keys, create bool) ([32]byte, error) {
	if err := ctx.Err(); err != nil {
		return [32]byte{}, err
	}
	mode, id, err := p.metadata()
	if err == nil {
		if mode == passwordMode {
			return passwordKey(opts.Prompt, id, false)
		}
		if opts.UsePassword {
			return [32]byte{}, ErrMode
		}
		return requestRingKey(ctx, id, false)
	}
	if !errors.Is(err, ErrEmpty) || !create {
		return [32]byte{}, err
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	id = hex.EncodeToString(nonce[:])
	mode = ringMode
	var key [32]byte
	if !opts.UsePassword {
		key, err = requestRingKey(ctx, id, true)
		if err != nil && ctx.Err() != nil {
			return [32]byte{}, ctx.Err()
		}
		if err != nil && opts.Prompt == nil {
			return [32]byte{}, ErrKeyring
		}
	}
	if opts.UsePassword || err != nil {
		mode = passwordMode
		key, err = passwordKey(opts.Prompt, id, true)
		if err != nil {
			return [32]byte{}, err
		}
	}
	if err = p.writeMeta([]byte(mode + ":" + id)); err != nil {
		// If rename succeeded but the final directory sync failed, the
		// metadata may be live. Only delete an unequivocally orphaned key.
		if mode == ringMode {
			if _, statErr := os.Lstat(filepath.Join(p.Dir, metaName)); errors.Is(statErr, os.ErrNotExist) {
				_ = keyring.Delete(service, id)
			}
		}
		return [32]byte{}, err
	}
	return key, nil
}

// Erase is used only after explicit confirmation and closing the database.
// It intentionally leaves unrelated files and the profile directory alone.
func (p *Profile) Erase() error {
	mode, id, err := p.metadata()
	if err != nil {
		return err
	}
	for _, suffix := range []string{"-shm", "-wal", "-journal", ""} {
		if err = os.Remove(p.Database() + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return ErrPath
		}
	}
	if mode == ringMode {
		if err = keyring.Delete(service, id); err != nil && !errors.Is(err, keyring.ErrNotFound) {
			return ErrKeyring
		}
	}
	if p.removeMeta(filepath.Join(p.Dir, metaName)) != nil {
		return ErrPath
	}
	return nil
}
