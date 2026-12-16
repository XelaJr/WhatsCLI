// Package app owns the lifetime of a profile, its transport and its optional
// local server. Print-only commands can open the cache without touching the
// network. The demo has no path to a real transport, database or keyring.
package app

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/demo"
	"github.com/XelaJr/WhatsCLI/internal/local"
	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/privatefs"
	"github.com/XelaJr/WhatsCLI/internal/service"
	"github.com/XelaJr/WhatsCLI/internal/store"
	"github.com/XelaJr/WhatsCLI/internal/vault"
	"github.com/XelaJr/WhatsCLI/internal/wa"
)

type Options struct {
	Dir       string
	Keys      vault.Keys
	Demo      bool
	Online    bool
	AllowPair bool
	Exclusive bool
	Share     bool
	ShareSend bool
	OneShot   bool
}

type Session struct {
	API       model.Access
	Display   model.DisplayStore
	ReadOnly  bool
	Remote    bool
	localReal bool
	profile   *vault.Profile
	tmp       string
	store     *store.Store
	wa        *wa.Client
	server    *local.Server
	remote    *local.Client
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

var (
	ErrDatabase = errors.New("no se pudo abrir la sesión cifrada, comprueba la clave, los permisos y el espacio disponible")
	ErrAccount  = errors.New("no se pudo cargar el dispositivo vinculado")
	ErrClose    = errors.New("no se pudo cerrar el almacén local correctamente")
	ErrLogout   = errors.New("no se confirmó la desvinculación, comprueba el móvil antes de volver a intentarlo")
)

func (o Options) dataDir() (string, error) {
	if o.Demo {
		base := o.Dir
		if base == "" {
			cache, err := os.UserCacheDir()
			if err != nil {
				return "", vault.ErrPath
			}
			base = filepath.Join(cache, "whatscli")
		}
		return filepath.Join(base, "demo"), nil
	}
	if o.Dir != "" {
		return o.Dir, nil
	}
	return vault.DefaultDir()
}

func Open(ctx context.Context, o Options) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o.Share = o.Share || o.ShareSend
	inner, cancel := context.WithCancel(ctx)
	s := &Session{cancel: cancel}
	if err := s.open(inner, o); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Session) open(ctx context.Context, o Options) error {
	dir, err := o.dataDir()
	if err != nil {
		return err
	}
	// A demo only needs a stable path when sharing an in-memory session
	// with other processes. Its encrypted data file is always temporary.
	p, err := vault.Open(dir, (!o.Demo && o.AllowPair) || (o.Demo && o.Share))
	if o.Demo && !o.Share && errors.Is(err, vault.ErrEmpty) {
		p = nil
		err = nil
	}
	if err != nil {
		return err
	}
	if p != nil {
		s.profile = p
		remote, err := claim(ctx, p, o)
		if err != nil {
			return err
		}
		if remote != nil {
			s.API = remote
			s.remote = remote
			s.ReadOnly = !remote.Writable
			s.Remote = true
			return nil
		}
	}
	var key [32]byte
	var path string
	if o.Demo {
		s.tmp, err = privatefs.TempDir()
		if err != nil {
			return vault.ErrPath
		}
		path = filepath.Join(s.tmp, "demo.db")
		rand.Read(key[:])
	} else {
		key, err = p.Unlock(ctx, o.Keys, o.AllowPair)
		if err != nil {
			return err
		}
		path = p.Database()
	}
	s.store, err = store.Open(ctx, path, key)
	clear(key[:])
	if err != nil {
		return ErrDatabase
	}

	core := service.New(s.store)
	s.API = core
	if o.Demo {
		core.Attach(demo.Transport{}, demo.Status())
		if err = demo.Seed(ctx, core, time.Now()); err != nil {
			return ErrDatabase
		}
	} else {
		s.localReal = true
		s.Display = s.store
		db := s.store.SessionDB()
		if !o.Online && !o.AllowPair {
			var devices int
			err := db.QueryRowContext(ctx, "SELECT count(*) FROM whatsmeow_device").Scan(&devices)
			if err != nil {
				if strings.Contains(err.Error(), "no such table") {
					devices = 0
				} else {
					return ErrAccount
				}
			}
			var linked bool
			switch devices {
			case 0:
				// A revoked device can leave stale cache rows, e.g. after a
				// crash. No second account may inherit those rows.
				if err := s.store.Clear(ctx); err != nil {
					return ErrDatabase
				}
			case 1:
				linked = true
			default:
				return ErrAccount
			}
			core.Attach(nil, model.Status{Linked: linked, State: "offline"})
		} else {
			s.wa, err = wa.New(ctx, db, core)
			if err != nil {
				return ErrAccount
			}
			linked := s.wa.Linked()
			if !linked {
				// A revoked device can leave stale cache rows, e.g. after a
				// crash. No second account may inherit those rows.
				if err := s.store.Clear(ctx); err != nil {
					return ErrDatabase
				}
			}
			core.Attach(s.wa, model.Status{Linked: linked, State: "offline"})
			if o.Online {
				if err = s.wa.Start(ctx, o.AllowPair); err != nil {
					return err
				}
			}
		}
	}
	if !o.OneShot {
		// Prime expiry metadata synchronously on the already-open connection so the
		// background expiry worker hits cache instead of opening a second connection.
		_, _ = s.store.NextExpiry(ctx)
		s.wg.Go(func() { core.RunExpiry(ctx) })
	}
	if o.Share {
		s.server, err = local.Listen(ctx, p.Socket(), core, o.ShareSend)
		if err != nil {
			return err
		}
	}
	return nil
}

func connectRemote(ctx context.Context, path string, o Options) (*local.Client, error) {
	if o.OneShot && !o.Online {
		return local.ConnectOneShot(ctx, path, o.Demo)
	}
	remote, err := local.Connect(ctx, path)
	if err != nil {
		return nil, err
	}
	if remote.Demo != o.Demo {
		_ = remote.Close()
		return nil, model.ErrForbidden
	}
	return remote, nil
}

// claim can join an opt-in shared owner or wait briefly for another short
// command to finish. Nothing falls back to a second network connection.
func claim(ctx context.Context, p *vault.Profile, o Options) (*local.Client, error) {
	if !o.Exclusive && !o.Share {
		if remote, err := connectRemote(ctx, p.Socket(), o); err == nil {
			return remote, nil
		} else if errors.Is(err, model.ErrForbidden) {
			return nil, err
		}
	}
	for i := 0; ; i++ {
		err := p.Lock()
		if err == nil {
			return nil, nil
		}
		if !errors.Is(err, vault.ErrBusy) || o.Exclusive || o.Share {
			return nil, err
		}
		if remote, err := connectRemote(ctx, p.Socket(), o); err == nil {
			return remote, nil
		} else if errors.Is(err, model.ErrForbidden) {
			return nil, err
		}
		if i >= 5 {
			return nil, vault.ErrBusy
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(i+1) * 20 * time.Millisecond):
		}
	}
}

func (s *Session) Logout(ctx context.Context) error {
	if !s.localReal || s.server != nil {
		return model.ErrForbidden
	}
	if err := service.WaitReady(ctx, s.API, false); err != nil {
		return err
	}
	if s.wa == nil {
		return model.ErrOffline
	}
	if err := s.wa.Logout(ctx); err != nil {
		return ErrLogout
	}
	return nil
}

// Forget removes local data only. It also works if a user has lost a
// passphrase. The CLI requires explicit confirmation before this call.
func Forget(dir string) error {
	dir, err := (Options{Dir: dir}).dataDir()
	if err != nil {
		return err
	}
	p, err := vault.Open(dir, false)
	if err != nil {
		return err
	}
	if err = p.Lock(); err != nil {
		return err
	}
	defer p.Close()
	return p.Erase()
}

// LockForUpdate reserves an existing profile without unlocking the vault
// or opening its database. There is nothing to reserve on a fresh install.
// The caller closes a non-nil profile after replacing the executable.
func LockForUpdate(dir string) (*vault.Profile, error) {
	dir, err := (Options{Dir: dir}).dataDir()
	if err != nil {
		return nil, err
	}
	p, err := vault.Open(dir, false)
	if errors.Is(err, vault.ErrEmpty) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err = p.Lock(); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		if s.server != nil {
			s.server.Close()
		}
		if s.remote != nil {
			_ = s.remote.Close()
		}
		if s.wa != nil {
			s.wa.Close()
		}
		s.wg.Wait()
		if s.store != nil {
			if s.store.Close() != nil {
				s.closeErr = ErrClose
			}
		}
		if s.tmp != "" && os.RemoveAll(s.tmp) != nil {
			s.closeErr = ErrClose
		}
		if s.profile != nil {
			if s.localReal && !s.Remote && s.closeErr == nil {
				st, _ := s.API.Status(context.Background())
				if st.State == "logged_out" {
					s.closeErr = s.profile.Erase()
				}
			}
			if err := s.profile.Close(); err != nil && s.closeErr == nil {
				s.closeErr = ErrClose
			}
		}
	})
	return s.closeErr
}
