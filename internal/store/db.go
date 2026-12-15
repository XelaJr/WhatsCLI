// Package store owns the encrypted WhatsCLI cache. Whatsmeow uses the same
// connection pool for its device keys, prekeys and session state.
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/privatefs"
	sqlite3 "github.com/omnilium/go-sqlcipher"
)

const currentSchemaVersion = 3

const migrateV1ToV2 = `
ALTER TABLE wc_chats ADD COLUMN preview TEXT NOT NULL DEFAULT '';
ALTER TABLE wc_chats ADD COLUMN preview_ts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE wc_chats ADD COLUMN preview_exp INTEGER NOT NULL DEFAULT 0;
ALTER TABLE wc_chats ADD COLUMN preview_dirty INTEGER NOT NULL DEFAULT 1;
CREATE TRIGGER IF NOT EXISTS wc_preview_delete AFTER DELETE ON wc_messages BEGIN
    UPDATE wc_chats SET preview_dirty=1 WHERE jid=OLD.jid AND preview_dirty=0 AND preview_ts<=OLD.ts;
END;
CREATE TRIGGER IF NOT EXISTS wc_preview_update AFTER UPDATE OF body,kind,expires,ts,jid ON wc_messages BEGIN
    UPDATE wc_chats SET preview_dirty=1 WHERE jid=OLD.jid AND preview_dirty=0 AND preview_ts<=OLD.ts;
    UPDATE wc_chats SET preview_dirty=1 WHERE jid=NEW.jid AND OLD.jid<>NEW.jid AND preview_dirty=0 AND preview_ts<=NEW.ts;
END;
PRAGMA user_version = 2;
`

var (
	errOpen    = errors.New("no se pudo abrir la base cifrada, comprueba la clave y la integridad del archivo")
	errPrivate = errors.New("el archivo de datos y sus auxiliares deben ser archivos privados del usuario")
	errCipher  = errors.New("SQLCipher no está activo con la configuración requerida")
)

//go:embed schema.sql
var schema string

//go:embed display.sql
var migrateV2ToV3 string

type Store struct {
	db    *sql.DB
	epoch *cacheEpoch
	cache *storeCache
}

// Open expects a private directory and one owning process. A process that
// crashed after dispatch must never cause an automatic retransmission.
func Open(ctx context.Context, path string, key [32]byte) (*Store, error) {
	if key == [32]byte{} || path == "" || strings.ContainsRune(path, 0) || path == ":memory:" {
		return nil, model.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, errOpen
	}
	if err := prepareFiles(path); err != nil {
		return nil, err
	}
	epoch := &cacheEpoch{}
	db := sql.OpenDB(&connector{path: path, key: key, epoch: epoch})
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	s := &Store{db: db, epoch: epoch, cache: newStoreCache(epoch)}
	if err := s.initialize(ctx); err != nil {
		s.cache.wipe()
		db.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return s, nil
}

func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) Close() error {
	s.cache.wipe()
	return s.db.Close()
}

// Pre-create the file privately regardless of the user's umask. SQLite derives
// the mode of its WAL and shared memory files from that of the main database.
func prepareFiles(path string) error {
	// Windows sidecars inherit the parent DACL, regardless of Unix mode bits.
	if runtime.GOOS == "windows" {
		dir := filepath.Dir(path)
		if !privatefs.Local(path) {
			return errPrivate
		}
		fi, err := os.Lstat(dir)
		if err != nil || !privatefs.Directory(dir, fi) {
			return errPrivate
		}
	}
	missing := false
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		info, err := os.Lstat(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			if suffix == "" {
				missing = true
			}
			continue
		}
		if err != nil || !privatefs.File(path+suffix, info) {
			return errPrivate
		}
		if missing {
			// A partial restore is not a new account. Preserve its sidecars.
			return errOpen
		}
	}
	if missing {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil || file.Close() != nil {
			return errOpen
		}
	}
	return nil
}

// Keep the key out of persistent DSNs, errors, SQLite's URI buffer and global
// driver registrations. A new physical connection always sets the key before
// its first database read. sql.DB calls Close when the pool is closed.
type connector struct {
	path  string
	epoch *cacheEpoch
	mu    sync.Mutex
	key   [32]byte
}

func (c *connector) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }

func (c *connector) Close() error {
	c.mu.Lock()
	clear(c.key[:])
	c.mu.Unlock()
	return nil
}

// SQLCipher's native logger writes directly to stderr on key mismatch,
// before the driver can return an error. Configure it once on a blank in-memory
// handle. No profile key or application data ever touches this connection.
var quietCipher = sync.OnceValue(func() error {
	conn, err := (&sqlite3.SQLiteDriver{}).Open(":memory:")
	if err != nil {
		return errCipher
	}
	defer conn.Close()
	exec, ok := conn.(driver.ExecerContext)
	if !ok {
		return errCipher
	}
	if _, err := exec.ExecContext(context.Background(), "PRAGMA cipher_log_level=NONE", nil); err != nil {
		return errCipher
	}
	// Fail before opening the user's profile if link flags accidentally
	// substituted an unencrypted system SQLite library.
	if version, ok := pragma(context.Background(), conn, "cipher_version"); !ok || !strings.HasPrefix(version, "4.") {
		return errCipher
	}
	return nil
})

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := quietCipher(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	key := c.key
	c.mu.Unlock()
	if key == [32]byte{} {
		return nil, errOpen
	}
	params := url.Values{
		"mode":             {"rw"},
		"_key":             {"x'" + hex.EncodeToString(key[:]) + "'"},
		"_journal_mode":    {"WAL"},
		"_foreign_keys":    {"on"},
		"_busy_timeout":    {"5000"},
		"_txlock":          {"immediate"},
		"_secure_delete":   {"on"},
		"_synchronous":     {"FULL"},
		"_stmt_cache_size": {"128"},
		"_cache_size":      {"-32768"},
	}
	path := filepath.ToSlash(c.path)
	if runtime.GOOS == "windows" {
		// SQLite expects file:///C:/... . Keep URI punctuation in filenames
		// escaped, just as on Unix.
		path = "/" + path
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: params.Encode()}
	conn, err := c.Driver().Open(dsn.String())
	if err != nil {
		return nil, errOpen
	}
	if err := verifyConnection(ctx, conn); err != nil {
		conn.Close()
		return nil, err
	}
	if sc, ok := conn.(*sqlite3.SQLiteConn); ok && c.epoch != nil {
		epoch := c.epoch
		sc.RegisterCommitHook(func() int {
			epoch.onExternalCommit()
			return 0
		})
	}
	return conn, nil
}

func verifyConnection(ctx context.Context, conn driver.Conn) error {
	exec, ok := conn.(driver.ExecerContext)
	if !ok {
		return errCipher
	}
	if _, err := exec.ExecContext(ctx, "PRAGMA temp_store=MEMORY; PRAGMA trusted_schema=OFF", nil); err != nil {
		return errCipher
	}
	for _, check := range []struct{ pragma, value string }{
		{"cipher_status", "1"},
		{"cipher_use_hmac", "1"},
		{"cipher_plaintext_header_size", "0"},
		{"foreign_keys", "1"},
		{"journal_mode", "wal"},
		{"temp_store", "2"},
		{"trusted_schema", "0"},
		{"synchronous", "2"},
	} {
		if value, ok := pragma(ctx, conn, check.pragma); !ok || value != check.value {
			return fmt.Errorf("%w (%s)", errCipher, check.pragma)
		}
	}
	return nil
}

// Names come only from the fixed connection checks above.
func pragma(ctx context.Context, conn driver.Conn, name string) (string, bool) {
	q, ok := conn.(driver.QueryerContext)
	if !ok {
		return "", false
	}
	rows, err := q.QueryContext(ctx, "PRAGMA "+name, nil)
	if err != nil {
		return "", false
	}
	var values [1]driver.Value
	ok = len(rows.Columns()) == 1 && rows.Next(values[:]) == nil
	closed := rows.Close() == nil
	if !ok || !closed {
		return "", false
	}
	switch v := values[0].(type) {
	case string:
		return v, true
	case int64:
		switch v {
		case 0:
			return "0", true
		case 1:
			return "1", true
		case 2:
			return "2", true
		}
		return fmt.Sprint(v), true
	default:
		return fmt.Sprint(v), true
	}
}

// The default transaction mode is BEGIN IMMEDIATE. In WAL mode this serializes
// writers up front without blocking unrelated readers or risking a deferred
// read-to-write upgrade race in Reserve.
func (s *Store) write(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	s.epoch.inStoreWrite.Add(1)
	s.epoch.gen.Add(1)
	err = tx.Commit()
	s.epoch.gen.Add(1)
	s.epoch.inStoreWrite.Add(-1)
	s.cache.wipeIfPopulated()
	return err
}

func (s *Store) initialize(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return errOpen
	}
	if version == currentSchemaVersion {
		var needsWork bool
		if err := s.db.QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM wc_messages WHERE status=1)
				OR EXISTS(SELECT 1 FROM wc_overrides WHERE gc>0 AND gc<=unixepoch())
				OR EXISTS(SELECT 1 FROM wc_messages WHERE expires>0 AND expires<=unixepoch())
		`).Scan(&needsWork); err != nil {
			return err
		}
		if !needsWork {
			return nil
		}
	} else if version < 0 || version > currentSchemaVersion {
		return errors.New("la base de datos requiere una versión más reciente de WhatsCLI")
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return errOpen
		}
		switch version {
		case 0:
			if _, err := tx.ExecContext(ctx, schema+migrateV2ToV3); err != nil {
				return fmt.Errorf("no se pudo preparar el índice de mensajes: %w", err)
			}
			return nil
		case 1:
			if _, err := tx.ExecContext(ctx, migrateV1ToV2); err != nil {
				return fmt.Errorf("no se pudo actualizar el índice de mensajes: %w", err)
			}
			fallthrough
		case 2:
			if _, err := tx.ExecContext(ctx, migrateV2ToV3); err != nil {
				return fmt.Errorf("no se pudieron preparar las vistas previas: %w", err)
			}
		case currentSchemaVersion:
		default:
			return errors.New("la base de datos requiere una versión más reciente de WhatsCLI")
		}
		if _, err := tx.ExecContext(ctx, "UPDATE wc_messages SET status=2 WHERE status=1"); err != nil {
			return err
		}
		_, err := purge(ctx, tx)
		return err
	})
}

// Clear forgets WhatsCLI data on account changes. Whatsmeow exclusively owns
// its own session tables and may be using the same pool during sign-out.
func (s *Store) Clear(ctx context.Context) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			DELETE FROM wc_messages;
			DELETE FROM wc_overrides;
			DELETE FROM wc_expired;
			DELETE FROM wc_chats;
			DELETE FROM wc_aliases;
			DELETE FROM wc_sends;
			DELETE FROM wc_display;
			DELETE FROM sqlite_sequence WHERE name IN ('wc_messages','wc_chats');
			INSERT INTO wc_search(wc_search) VALUES('rebuild');`)
		return err
	})
}

// PurgeExpired is physical housekeeping. Queries independently enforce expiry,
// even if a cleanup job hasn't run yet.
func (s *Store) PurgeExpired(ctx context.Context) (int64, error) {
	var n int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		n, err = purge(ctx, tx)
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

func purge(ctx context.Context, tx *sql.Tx) (int64, error) {
	if _, err := tx.ExecContext(ctx, "DELETE FROM wc_overrides WHERE gc>0 AND gc<=unixepoch()"); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM wc_messages WHERE expires>0 AND expires<=unixepoch()")
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
