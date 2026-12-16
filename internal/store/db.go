// Package store owns the encrypted WhatsCLI cache. Whatsmeow uses a separate
// connection pool (SessionDB) against the same SQLCipher database file so its
// session commits never interfere with WhatsCLI's query cache.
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
	"sync/atomic"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/privatefs"
	sqlite3 "github.com/omnilium/go-sqlcipher"
)

const currentSchemaVersion = 4

// bgCtx is passed to bounded, fast SQLite statements after checking ctx.Err()
// so go-sqlcipher avoids spawning a watchdog goroutine + channel per exec/row.
var bgCtx = context.Background()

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

const freshV4Finalize = `
DROP TRIGGER IF EXISTS wc_media_remove;
CREATE TRIGGER wc_media_remove AFTER UPDATE OF kind ON wc_messages
WHEN OLD.kind IN ('image','sticker') AND NEW.kind<>OLD.kind BEGIN
    DELETE FROM wc_media WHERE seq=OLD.seq;
    UPDATE wc_messages SET has_media=0 WHERE seq=OLD.seq AND has_media<>0;
END;
PRAGMA user_version = 4;
`

const migrateV3ToV4SQL = `
CREATE INDEX IF NOT EXISTS wc_chats_meta ON wc_chats(jid,name,locked) WHERE locked<>0 OR (name_rank>=3 AND name<>'');
DROP INDEX IF EXISTS wc_messages_sender;
CREATE INDEX IF NOT EXISTS wc_messages_sender_nonempty ON wc_messages(sender_id) WHERE sender_id<>'';
DROP TRIGGER IF EXISTS wc_media_remove;
CREATE TRIGGER wc_media_remove AFTER UPDATE OF kind ON wc_messages
WHEN OLD.kind IN ('image','sticker') AND NEW.kind<>OLD.kind BEGIN
    DELETE FROM wc_media WHERE seq=OLD.seq;
    UPDATE wc_messages SET has_media=0 WHERE seq=OLD.seq AND has_media<>0;
END;
INSERT INTO wc_search(wc_search) VALUES('automerge=8');
PRAGMA user_version = 4;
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
	db *sql.DB // dedicated writer pool (MaxOpenConns=1, returned by DB())

	readMu   sync.Mutex
	readConn *connector
	readDB   atomic.Pointer[sql.DB] // lazily opened read-only pool (MaxOpenConns=2, _query_only=1)

	sessionMu   sync.Mutex
	sessionConn *connector
	sessionDB   atomic.Pointer[sql.DB] // lazily opened on first SessionDB() call
	closed      bool

	writeMu            sync.Mutex
	writeAliases       map[string]string
	writeAliasesLoaded bool
	writeAliasesExt    uint64
	writePending       []preparedMsg
	writeSeen          map[msgKey]struct{}
	writeArgs          []any
	writeMedia         []pendingMediaItem
	writeMediaHandled  []bool

	hasOverrides atomic.Bool
	overridesExt atomic.Uint64

	metaLoadMu sync.Mutex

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

	writeConn := &connector{
		path:      path,
		key:       key,
		epoch:     epoch,
		txLock:    "immediate",
		cacheSize: "-16384",
	}
	writeDB := sql.OpenDB(writeConn)
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)

	readConn := &connector{
		path:       path,
		key:        key,
		queryOnly:  true,
		txLock:     "deferred",
		cacheSize:  "-32768",
		extraQuery: "&_query_only=1",
	}

	sessionConn := &connector{
		path:      path,
		key:       key,
		txLock:    "immediate",
		cacheSize: "-4096",
	}

	s := &Store{
		db:          writeDB,
		readConn:    readConn,
		sessionConn: sessionConn,
		epoch:       epoch,
		cache:       newStoreCache(epoch),
	}
	s.hasOverrides.Store(true)
	if err := s.initialize(ctx); err != nil {
		s.cache.wipe()
		_ = sessionConn.Close()
		_ = readConn.Close()
		_ = writeDB.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return s, nil
}

func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) reader() *sql.DB {
	if db := s.readDB.Load(); db != nil {
		return db
	}
	s.readMu.Lock()
	defer s.readMu.Unlock()
	if db := s.readDB.Load(); db != nil {
		return db
	}
	db := sql.OpenDB(s.readConn)
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(2)
	s.sessionMu.Lock()
	closed := s.closed
	s.sessionMu.Unlock()
	if closed {
		_ = db.Close()
		return db
	}
	s.readDB.Store(db)
	return db
}

// SessionDB returns a dedicated lazily-initialized connection pool for
// whatsmeow's session tables without a commit hook, so Signal/prekey commits
// never invalidate WhatsCLI's query cache.
func (s *Store) SessionDB() *sql.DB {
	if db := s.sessionDB.Load(); db != nil {
		return db
	}
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	if db := s.sessionDB.Load(); db != nil {
		return db
	}
	db := sql.OpenDB(s.sessionConn)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if s.closed {
		_ = db.Close()
		return db
	}
	s.sessionDB.Store(db)
	return db
}

func (s *Store) Close() error {
	s.cache.wipe()
	s.sessionMu.Lock()
	s.closed = true
	sdb := s.sessionDB.Swap(nil)
	s.sessionMu.Unlock()

	s.readMu.Lock()
	rdb := s.readDB.Swap(nil)
	s.readMu.Unlock()

	var firstErr error
	if sdb != nil {
		if err := sdb.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	_ = s.sessionConn.Close()
	if rdb != nil {
		if err := rdb.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	_ = s.readConn.Close()
	if err := s.db.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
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
	path       string
	epoch      *cacheEpoch
	queryOnly  bool
	txLock     string
	cacheSize  string
	extraQuery string
	mu         sync.Mutex
	key        [32]byte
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
	if _, err := exec.ExecContext(bgCtx, "PRAGMA cipher_log_level=NONE", nil); err != nil {
		return errCipher
	}
	// Fail before opening the user's profile if link flags accidentally
	// substituted an unencrypted system SQLite library.
	if version, ok := pragma(bgCtx, conn, "cipher_version"); !ok || !strings.HasPrefix(version, "4.") {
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
	defer clear(key[:])
	if key == [32]byte{} {
		return nil, errOpen
	}
	var hexBuf [64]byte
	hex.Encode(hexBuf[:], key[:])
	defer clear(hexBuf[:])

	path := filepath.ToSlash(c.path)
	if runtime.GOOS == "windows" {
		// SQLite expects file:///C:/... . Keep URI punctuation in filenames
		// escaped, just as on Unix.
		path = "/" + path
	}
	base := (&url.URL{Scheme: "file", Path: path}).String()
	var dsn strings.Builder
	dsn.Grow(len(base) + 192)
	dsn.WriteString(base)
	dsn.WriteString("?mode=rw&_mutex=no&_journal_mode=WAL&_foreign_keys=on&_busy_timeout=5000&_txlock=")
	dsn.WriteString(c.txLock)
	dsn.WriteString("&_secure_delete=on&_synchronous=FULL&_stmt_cache_size=128&_cache_size=")
	dsn.WriteString(c.cacheSize)
	dsn.WriteString(c.extraQuery)
	dsn.WriteString("&_key=x%27")
	dsn.Write(hexBuf[:])
	dsn.WriteString("%27")
	conn, err := c.Driver().Open(dsn.String())
	if err != nil {
		return nil, errOpen
	}
	if err := verifyConnection(ctx, conn, c.queryOnly); err != nil {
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

func verifyConnection(ctx context.Context, conn driver.Conn, queryOnly bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	exec, ok := conn.(driver.ExecerContext)
	if !ok {
		return errCipher
	}
	setup := "PRAGMA temp_store=MEMORY; PRAGMA trusted_schema=OFF; PRAGMA wal_autocheckpoint=4000; PRAGMA journal_size_limit=33554432"
	if queryOnly {
		setup = "PRAGMA temp_store=MEMORY; PRAGMA trusted_schema=OFF"
	}
	if _, err := exec.ExecContext(bgCtx, setup, nil); err != nil {
		return errCipher
	}
	for _, check := range [...]struct{ pragma, value string }{
		{"cipher_status", "1"},
		{"cipher_use_hmac", "1"},
		{"cipher_plaintext_header_size", "0"},
	} {
		if value, ok := pragma(bgCtx, conn, check.pragma); !ok || value != check.value {
			return fmt.Errorf("%w (%s)", errCipher, check.pragma)
		}
	}
	q, ok := conn.(driver.QueryerContext)
	if !ok {
		return errCipher
	}
	rows, err := q.QueryContext(bgCtx, `
		SELECT f.foreign_keys, j.journal_mode, t.temp_store, s.trusted_schema, y.synchronous
		FROM pragma_foreign_keys f, pragma_journal_mode j, pragma_temp_store t, pragma_trusted_schema s, pragma_synchronous y
	`, nil)
	if err != nil {
		return errCipher
	}
	var vals [5]driver.Value
	nextErr := rows.Next(vals[:])
	closeErr := rows.Close()
	if nextErr != nil || closeErr != nil {
		return errCipher
	}
	if v, ok := vals[0].(int64); !ok || v != 1 {
		return fmt.Errorf("%w (foreign_keys)", errCipher)
	}
	if v, ok := vals[1].(string); !ok || v != "wal" {
		return fmt.Errorf("%w (journal_mode)", errCipher)
	}
	if v, ok := vals[2].(int64); !ok || v != 2 {
		return fmt.Errorf("%w (temp_store)", errCipher)
	}
	if v, ok := vals[3].(int64); !ok || v != 0 {
		return fmt.Errorf("%w (trusted_schema)", errCipher)
	}
	if v, ok := vals[4].(int64); !ok || v != 2 {
		return fmt.Errorf("%w (synchronous)", errCipher)
	}
	if queryOnly {
		if value, ok := pragma(bgCtx, conn, "query_only"); !ok || value != "1" {
			return fmt.Errorf("%w (query_only)", errCipher)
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

func (s *Store) setHasOverrides(has bool, ext uint64) {
	s.overridesExt.Store(ext)
	s.hasOverrides.Store(has)
}

func (s *Store) maybeHasOverrides() bool {
	if s.hasOverrides.Load() {
		return true
	}
	return s.overridesExt.Load() != s.epoch.extGen.Load()
}

// ensureWriteAliases loads wc_aliases once under writeMu and refreshes if an
// external commit occurred on s.DB().
func (s *Store) ensureWriteAliases(tx *sql.Tx) (map[string]string, error) {
	ext := s.epoch.extGen.Load()
	if s.writeAliasesLoaded && s.writeAliasesExt == ext {
		return s.writeAliases, nil
	}
	rows, err := tx.QueryContext(bgCtx, "SELECT source,target FROM wc_aliases")
	if err != nil {
		return nil, err
	}
	var aliases map[string]string
	for rows.Next() {
		var src, dst string
		if err := rows.Scan(&src, &dst); err != nil {
			rows.Close()
			return nil, err
		}
		if aliases == nil {
			aliases = make(map[string]string, 8)
		}
		aliases[src] = dst
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	s.writeAliases = aliases
	s.writeAliasesLoaded = true
	s.writeAliasesExt = ext
	return s.writeAliases, nil
}

func (s *Store) resolveTx(tx *sql.Tx, id string) (string, error) {
	if !validID(id) {
		return "", model.ErrInvalid
	}
	aliases, err := s.ensureWriteAliases(tx)
	if err != nil {
		return "", err
	}
	if target, ok := aliases[id]; ok {
		return target, nil
	}
	return id, nil
}

// The default transaction mode is BEGIN IMMEDIATE. Serializing writers in Go
// via writeMu avoids SQLite busy_timeout sleeps under concurrent writes.
func (s *Store) write(ctx context.Context, f func(*sql.Tx) (writeScope, func(), error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	scope, onCommit, err := f(tx)
	if err != nil {
		return err
	}
	if scope.isEmpty() {
		s.epoch.inStoreWrite.Add(1)
		err = tx.Commit()
		s.epoch.inStoreWrite.Add(-1)
		if err == nil && onCommit != nil {
			onCommit()
		}
		return err
	}
	s.epoch.beginCommit(&scope)
	err = tx.Commit()
	if err == nil {
		if onCommit != nil {
			onCommit()
		}
		s.cache.invalidate(&scope)
	}
	s.epoch.endCommit(&scope)
	return err
}

func minPositive(a, b int64) int64 {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	if a < b {
		return a
	}
	return b
}

func migrateV3ToV4(tx *sql.Tx) error {
	var hasMediaCol bool
	if err := tx.QueryRowContext(bgCtx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('wc_messages') WHERE name='has_media')").Scan(&hasMediaCol); err != nil {
		return err
	}
	if !hasMediaCol {
		if _, err := tx.ExecContext(bgCtx, "ALTER TABLE wc_messages ADD COLUMN has_media INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(bgCtx, "UPDATE wc_messages SET has_media=1 WHERE seq IN (SELECT seq FROM wc_media)"); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(bgCtx, `
			UPDATE wc_messages SET has_media=CASE WHEN EXISTS(SELECT 1 FROM wc_media WHERE seq=wc_messages.seq) THEN 1 ELSE 0 END
			WHERE kind IN ('image','sticker') OR has_media<>0
		`); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(bgCtx, migrateV3ToV4SQL)
	return err
}

func (s *Store) initialize(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var version int
	if err := s.db.QueryRowContext(bgCtx, "PRAGMA user_version").Scan(&version); err != nil {
		return errOpen
	}
	if version == currentSchemaVersion {
		var hasPending bool
		var minExp, gcOrAbsent, sqlNow int64
		if err := s.db.QueryRowContext(bgCtx, `
			SELECT
				EXISTS(SELECT 1 FROM wc_messages WHERE status=1),
				coalesce((SELECT min(expires) FROM wc_messages WHERE expires>0), 0),
				CASE WHEN EXISTS(SELECT 1 FROM wc_overrides)
				     THEN coalesce((SELECT min(gc) FROM wc_overrides WHERE gc>0), 0)
				     ELSE -1 END,
				unixepoch()
		`).Scan(&hasPending, &minExp, &gcOrAbsent, &sqlNow); err != nil {
			return err
		}
		hasOverrides := gcOrAbsent >= 0
		var minGC int64
		if gcOrAbsent > 0 {
			minGC = gcOrAbsent
		}
		needsWork := hasPending || (minExp > 0 && minExp <= sqlNow) || (minGC > 0 && minGC <= sqlNow)
		if !needsWork {
			ext := s.epoch.extGen.Load()
			s.setHasOverrides(hasOverrides, ext)
			s.cache.setNextExpiry(s.epoch.expiryGen.Load(), ext, minPositive(minExp, minGC))
			return nil
		}
	} else if version < 0 || version > currentSchemaVersion {
		return errors.New("la base de datos requiere una versión más reciente de WhatsCLI")
	}
	return s.write(ctx, func(tx *sql.Tx) (writeScope, func(), error) {
		var version int
		if err := tx.QueryRowContext(bgCtx, "PRAGMA user_version").Scan(&version); err != nil {
			return writeScope{}, nil, errOpen
		}
		switch version {
		case 0:
			if _, err := tx.ExecContext(bgCtx, schema+migrateV2ToV3+freshV4Finalize); err != nil {
				return writeScope{}, nil, fmt.Errorf("no se pudo preparar el índice de mensajes: %w", err)
			}
			ext := s.epoch.extGen.Load()
			return writeScope{all: true}, func() {
				s.writeAliases = nil
				s.writeAliasesLoaded = true
				s.writeAliasesExt = ext
				s.setHasOverrides(false, ext)
			}, nil
		case 1:
			if _, err := tx.ExecContext(bgCtx, migrateV1ToV2); err != nil {
				return writeScope{}, nil, fmt.Errorf("no se pudo actualizar el índice de mensajes: %w", err)
			}
			fallthrough
		case 2:
			if _, err := tx.ExecContext(bgCtx, migrateV2ToV3); err != nil {
				return writeScope{}, nil, fmt.Errorf("no se pudieron preparar las vistas previas: %w", err)
			}
			fallthrough
		case 3:
			if err := migrateV3ToV4(tx); err != nil {
				return writeScope{}, nil, fmt.Errorf("no se pudo actualizar el índice de mensajes: %w", err)
			}
		case currentSchemaVersion:
		default:
			return writeScope{}, nil, errors.New("la base de datos requiere una versión más reciente de WhatsCLI")
		}
		if _, err := tx.ExecContext(bgCtx, "UPDATE wc_messages SET status=2 WHERE status=1"); err != nil {
			return writeScope{}, nil, err
		}
		if _, _, err := purge(tx); err != nil {
			return writeScope{}, nil, err
		}
		var hasOverrides bool
		if err := tx.QueryRowContext(bgCtx, "SELECT EXISTS(SELECT 1 FROM wc_overrides)").Scan(&hasOverrides); err != nil {
			return writeScope{}, nil, err
		}
		ext := s.epoch.extGen.Load()
		return writeScope{all: true}, func() {
			s.setHasOverrides(hasOverrides, ext)
		}, nil
	})
}

// Clear forgets WhatsCLI data on account changes. Whatsmeow exclusively owns
// its own session tables and may be using the same database during sign-out.
func (s *Store) Clear(ctx context.Context) error {
	return s.write(ctx, func(tx *sql.Tx) (writeScope, func(), error) {
		_, err := tx.ExecContext(bgCtx, `
			DELETE FROM wc_messages;
			DELETE FROM wc_overrides;
			DELETE FROM wc_expired;
			DELETE FROM wc_chats;
			DELETE FROM wc_aliases;
			DELETE FROM wc_sends;
			DELETE FROM wc_display;
			DELETE FROM sqlite_sequence WHERE name IN ('wc_messages','wc_chats');
			INSERT INTO wc_search(wc_search) VALUES('rebuild');`)
		if err != nil {
			return writeScope{}, nil, err
		}
		ext := s.epoch.extGen.Load()
		return writeScope{all: true}, func() {
			s.writeAliases = nil
			s.writeAliasesLoaded = true
			s.writeAliasesExt = ext
			s.setHasOverrides(false, ext)
		}, nil
	})
}

// PurgeExpired is physical housekeeping. Queries independently enforce expiry,
// even if a cleanup job hasn't run yet.
func (s *Store) PurgeExpired(ctx context.Context) (int64, error) {
	var n int64
	err := s.write(ctx, func(tx *sql.Tx) (writeScope, func(), error) {
		var err error
		var overridesDeleted int64
		n, overridesDeleted, err = purge(tx)
		if err != nil {
			return writeScope{}, nil, err
		}
		if n == 0 && overridesDeleted == 0 {
			return writeScope{}, nil, nil
		}
		scope := writeScope{expiry: true}
		if n > 0 {
			scope.chatsList = true
			scope.allChats = true
			scope.allMessages = true
		}
		var hasOverrides bool
		var checkOverrides bool
		if overridesDeleted > 0 {
			if err := tx.QueryRowContext(bgCtx, "SELECT EXISTS(SELECT 1 FROM wc_overrides)").Scan(&hasOverrides); err != nil {
				return writeScope{}, nil, err
			}
			checkOverrides = true
		}
		ext := s.epoch.extGen.Load()
		return scope, func() {
			if checkOverrides {
				s.setHasOverrides(hasOverrides, ext)
			}
		}, nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

func purge(tx *sql.Tx) (msgsDeleted, overridesDeleted int64, err error) {
	res1, err := tx.ExecContext(bgCtx, "DELETE FROM wc_overrides WHERE gc>0 AND gc<=unixepoch()")
	if err != nil {
		return 0, 0, err
	}
	overridesDeleted, _ = res1.RowsAffected()
	res2, err := tx.ExecContext(bgCtx, "DELETE FROM wc_messages WHERE expires>0 AND expires<=unixepoch()")
	if err != nil {
		return 0, 0, err
	}
	msgsDeleted, err = res2.RowsAffected()
	return msgsDeleted, overridesDeleted, err
}
