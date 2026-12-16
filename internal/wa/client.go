// Package wa connects a single linked WhatsApp device to the local message
// index. The caller owns the database and must keep it open until Close returns.
package wa

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const mediaWarmCooldown = 5 * time.Minute

func init() {
	// Make the linked client identifiable in the phone's device list.
	wastore.DeviceProps.Os = new("WhatsCLI")
}

// Authenticated requests are kept separate from pairing and event decoding
// so the complete send path can be exercised without access to an account.
type requests interface {
	historyAPI
	Download(context.Context, whatsmeow.DownloadableMessage) ([]byte, error)
	Upload(context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
	IsLoggedIn() bool
	IsConnected() bool
	SendMessage(context.Context, types.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	Logout(context.Context) error
	GetJoinedGroups(context.Context) ([]*types.GroupInfo, error)
}

type Client struct {
	wa   *whatsmeow.Client
	api  requests
	db   *sql.DB
	sink model.Sink
	book directory

	initialLink bool // true on the run that creates the session
	imports     chan struct{}
	state       atomic.Pointer[model.Status]
	stateMu     sync.Mutex
	// Protected by stateMu. A socket connection alone is insufficient to
	// send safely: pending history can carry locks, aliases and chat timers.
	offlineDone, bootstrapDone bool
	pendingImports             int
	lifecycle                  sync.Mutex
	ctx                        context.Context
	cancel                     context.CancelFunc
	closed                     bool
	workers                    sync.WaitGroup
	outbound                   chan struct{}
	downloads                  chan struct{}
	recoveries                 chan struct{}
	mediaRequest               atomic.Pointer[mediaRequest]
	groupsOnce                 sync.Once
	inflightMu                 sync.Mutex
	inflight                   map[[sha256.Size]byte]*imageFlight
	mediaWarmMu                sync.Mutex
	mediaWarmAt                time.Time
	mediaWarming               bool
}

// New opens an existing device or prepares a fresh device in memory. It does
// not contact WhatsApp, request pairing codes, or log transport contents.
func New(ctx context.Context, db *sql.DB, sink model.Sink) (*Client, error) {
	if db == nil || sink == nil {
		return nil, model.ErrInvalid
	}
	container := sqlstore.NewWithDB(db, "sqlite3", nil)
	if err := container.Upgrade(ctx); err != nil {
		return nil, errors.New("no se pudo preparar el almacén de WhatsApp")
	}
	devices, err := container.GetAllDevices(ctx)
	if err != nil {
		return nil, errors.New("no se pudo leer la sesión de WhatsApp")
	}
	var device *wastore.Device
	switch len(devices) {
	case 0:
		// In the pinned sqlstore schema these are the only user-data
		// tables without a cascading FK to whatsmeow_device. Do not reuse
		// identifiers or tokens from a previously unlinked account.
		if _, err := db.ExecContext(ctx, "DELETE FROM whatsmeow_lid_map; DELETE FROM whatsmeow_privacy_tokens"); err != nil {
			return nil, errors.New("no se pudo preparar un perfil de WhatsApp limpio")
		}
		device = container.NewDevice()
	case 1:
		device = devices[0]
	default:
		// Picking the first account would risk sending with the wrong identity.
		return nil, errors.New("hay varias sesiones de WhatsApp en este perfil")
	}
	transport := whatsmeow.NewClient(device, nil)
	var baseTransport http.RoundTripper = http.DefaultTransport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		t := dt.Clone()
		t.MaxIdleConns = 16
		t.MaxIdleConnsPerHost = 8
		t.ForceAttemptHTTP2 = true
		t.ReadBufferSize = 64 << 10
		t.WriteBufferSize = 16 << 10
		t.IdleConnTimeout = 90 * time.Second
		baseTransport = t
	}
	transport.SetMediaHTTPClient(&http.Client{Transport: previewTransport{baseTransport}})
	transport.InitialAutoReconnect = device.ID != nil
	// Defer acknowledgement of incoming messages until Apply succeeds. Never
	// persist the library's additional retry/decrypted payload caches.
	transport.SynchronousAck = true
	transport.ManualHistorySyncDownload = true
	transport.DisableManualHistorySyncReceipt = true
	transport.SetMaxParallelRetryReceiptHandling(4)
	// Include lock and deletion actions even during an app-state snapshot.
	transport.EmitAppStateEventsOnFullSync = true
	c := &Client{
		wa:            transport,
		api:           transport,
		db:            db,
		sink:          sink,
		initialLink:   device.ID == nil,
		bootstrapDone: device.ID != nil,
		imports:       make(chan struct{}, 1),
		outbound:      make(chan struct{}, 1),
		downloads:     make(chan struct{}, 4),
		recoveries:    make(chan struct{}, 1),
		book:          directory{lids: container.LIDMap},
	}
	if err := c.prepareImports(ctx); err != nil {
		return nil, errors.New("no se pudo abrir la cola de sincronización de WhatsApp")
	}
	c.state.Store(&model.Status{State: "offline", Linked: device.ID != nil})
	return c, nil
}

func (c *Client) Linked() bool { return c.state.Load().Linked }

// Start initiates one connection in the background. The supplied context must
// remain live for the whole connection, including any reconnects.
func (c *Client) Start(ctx context.Context, allowPair bool) error {
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	if c.closed || c.ctx != nil {
		return errors.New("el cliente de WhatsApp ya se ha iniciado o cerrado")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.initialLink && !allowPair {
		return model.ErrUnlinked
	}
	c.ctx, c.cancel = context.WithCancel(ctx)
	c.wa.BackgroundEventCtx = c.ctx
	c.wa.AddEventHandlerWithSuccessStatus(c.onEvent)
	var codes <-chan whatsmeow.QRChannelItem
	if c.initialLink {
		var err error
		// GetQRChannel must be installed before ConnectContext.
		codes, err = c.wa.GetQRChannel(c.ctx)
		if err != nil {
			c.cancel()
			return errors.New("no se pudo preparar la vinculación")
		}
	}
	c.update(func(s *model.Status) { s.State = "connecting" })
	c.workers.Go(c.runImports)
	c.workers.Go(func() {
		if lids, ok := c.book.lids.(*sqlstore.CachedLIDMap); ok {
			_ = lids.FillCache(c.ctx)
		}
		if !c.initialLink {
			c.syncContacts(false)
		}
		if c.ctx.Err() != nil {
			return
		}
		if err := c.wa.ConnectContext(c.ctx); err != nil {
			c.fail("No se pudo conectar. Comprueba la red y vuelve a abrir WhatsCLI.")
			return
		}
		for codes != nil {
			select {
			case <-c.ctx.Done():
				return
			case event, open := <-codes:
				if !open || !c.onQR(event) {
					return
				}
			}
		}
	})
	return nil
}

// Close stops the transport without unlinking or closing the caller's database.
func (c *Client) Close() {
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	if c.cancel != nil {
		c.cancel()
	}
	c.wa.Disconnect()
	// Removing handlers waits for in-flight dispatch and prevents more
	// background work from being added while we join the workers.
	c.wa.RemoveEventHandlers()
	c.workers.Wait()
	c.update(func(s *model.Status) {
		*s = model.Status{State: "offline", Linked: s.Linked}
	})
}

// update serializes event callbacks and QR rotation. Keep the published
// snapshot immutable so Linked and Send can also be called by another thread.
func (c *Client) update(change func(*model.Status)) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	prev := c.state.Load()
	next := *prev
	change(&next)
	next.Synced = next.Online && c.offlineDone && c.bootstrapDone && c.pendingImports == 0
	if next == *prev {
		return
	}
	snap := next
	c.state.Store(&snap)
	c.sink.SetStatus(next)
}

func (c *Client) fail(detail string) {
	if c.ctx.Err() != nil {
		return
	}
	c.update(func(s *model.Status) {
		if s.State != "logged_out" && s.State != "error" {
			*s = model.Status{State: "error", Detail: detail, Linked: s.Linked}
		}
	})
}

func (c *Client) onQR(event whatsmeow.QRChannelItem) bool {
	// A buffered code or timeout can race PairSuccess/Connected. Never
	// replace an authenticated state with stale credentials.
	if c.Linked() || c.ctx.Err() != nil {
		return false
	}
	switch event.Event {
	case whatsmeow.QRChannelEventCode:
		c.update(func(s *model.Status) {
			if !s.Linked && (s.State == "connecting" || s.State == "pairing") {
				*s = model.Status{State: "pairing", QR: event.Code}
			}
		})
		return true
	case whatsmeow.QRChannelSuccess.Event:
		c.paired()
	case whatsmeow.QRChannelTimeout.Event:
		c.qrFailed("El QR ha caducado. Vuelve a abrir WhatsCLI para obtener otro.")
	case whatsmeow.QRChannelClientOutdated.Event:
		c.qrFailed("WhatsApp requiere una versión más reciente de WhatsCLI.")
	case whatsmeow.QRChannelScannedWithoutMultidevice.Event:
		c.update(func(s *model.Status) {
			if s.State == "pairing" {
				s.Detail = "Activa los dispositivos vinculados en el móvil y vuelve a escanear."
			}
		})
		return true
	case whatsmeow.QRChannelEventPasskeyRequest, whatsmeow.QRChannelEventPasskeyResponse:
		c.qrFailed("La vinculación requiere una llave de acceso que WhatsCLI no admite.")
	default:
		c.qrFailed("No se pudo vincular el dispositivo. Vuelve a abrir WhatsCLI.")
	}
	return false
}

func (c *Client) qrFailed(detail string) {
	c.update(func(s *model.Status) {
		if !s.Linked && (s.State == "connecting" || s.State == "pairing") {
			*s = model.Status{State: "error", Detail: detail}
		}
	})
}

func (c *Client) paired() {
	c.update(func(s *model.Status) {
		if !s.Linked && s.State != "logged_out" {
			*s = model.Status{State: "connecting", Linked: true, Detail: "Vinculado. Conectando…"}
		}
	})
}

func (c *Client) loggedOut() {
	c.update(func(s *model.Status) {
		*s = model.Status{State: "logged_out", Detail: "Dispositivo desvinculado."}
	})
}

// Connection events report only safe, actionable messages. Raw errors can
// include identifiers, handshake material and message data.
func (c *Client) connectionEvent(raw any) {
	switch raw.(type) {
	case *events.PairSuccess:
		c.paired()
	case *events.Connected:
		if !c.api.IsLoggedIn() || !c.api.IsConnected() {
			// A post-login callback can arrive after the socket has closed.
			return
		}
		c.update(func(s *model.Status) {
			if s.State != "logged_out" && s.State != "error" {
				*s = model.Status{State: "online", Linked: true, Online: true}
			}
		})
		if c.state.Load().Online {
			c.resumeImports()
			c.groupsOnce.Do(func() { c.workers.Go(c.loadGroups) })
		}
	case *events.OfflineSyncPreview:
		c.update(func(*model.Status) { c.offlineDone = false })
	case *events.OfflineSyncCompleted:
		if c.api.IsConnected() && c.api.IsLoggedIn() {
			// This can arrive before Connected, which runs in a goroutine.
			c.update(func(*model.Status) { c.offlineDone = true })
		}
	case *events.Disconnected:
		c.update(func(s *model.Status) {
			c.offlineDone = false
			if s.Online {
				// The initial bootstrap only runs once. Reconnecting an
				// authenticated session must not wait for a second bootstrap.
				c.bootstrapDone = true
			}
			if s.Linked && s.State != "error" {
				*s = model.Status{State: "disconnected", Linked: true, Detail: "Reconectando…"}
			}
		})
	case *events.LoggedOut:
		c.loggedOut()
	case *events.ClientOutdated:
		c.fail("WhatsApp requiere una versión más reciente de WhatsCLI.")
	case *events.TemporaryBan:
		c.fail("WhatsApp ha suspendido temporalmente esta cuenta. Consulta la aplicación oficial.")
	case *events.StreamReplaced:
		c.fail("La sesión se ha abierto en otro cliente. Cierra las demás instancias.")
	case events.PermanentDisconnect:
		c.fail("WhatsApp ha rechazado la conexión. Consulta la aplicación oficial.")
	case *events.IdentityChange:
		c.update(func(s *model.Status) {
			if s.Online {
				s.Detail = "Ha cambiado un código de seguridad. Verifícalo en el móvil."
			}
		})
	}
}

func (c *Client) loadGroups() {
	// A short command using an existing session should not have to request
	// every group's participants before it can exit.
	if !c.initialLink {
		select {
		case <-time.After(3 * time.Second):
		case <-c.ctx.Done():
			return
		}
	}
	ctx, cancel := context.WithTimeout(c.ctx, 30*time.Second)
	defer cancel()
	groups, err := c.api.GetJoinedGroups(ctx)
	if err != nil {
		return // names also arrive via history sync and GroupInfo
	}
	b := model.Batch{}
	for _, g := range groups {
		if g == nil || !isChat(g.JID) {
			continue
		}
		b.Chats = append(b.Chats, groupChat(g.JID, &g.GroupName, &g.GroupEphemeral, time.Now()))
		if len(b.Chats) >= batchSize && !c.flush(&b) {
			return
		}
	}
	c.flush(&b)
}
