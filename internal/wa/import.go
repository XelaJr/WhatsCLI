package wa

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

type historyAPI interface {
	DownloadHistorySync(context.Context, *waE2E.HistorySyncNotification, bool) (*waHistorySync.HistorySync, error)
	DeleteMedia(context.Context, whatsmeow.MediaType, string, []byte, string) error
	SendProtocolMessageReceipt(context.Context, types.MessageID, types.ReceiptType) error
	SendHistorySyncServerErrorReceipt(context.Context, types.MessageID, []byte) error
}

// The default download loop acknowledges a notification before downloading,
// then deletes the remote blob whether or not its consumer committed it.
// Short-lived CLI sessions can exit in between. Journal only the download
// references in the same encrypted database as the session. A device removal
// must also invalidate all references to that device's history.
func (c *Client) prepareImports(ctx context.Context) error {
	_, err := c.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS whatscli_imports (
		seq INTEGER PRIMARY KEY,
		owner TEXT NOT NULL REFERENCES whatsmeow_device(jid) ON DELETE CASCADE ON UPDATE CASCADE,
		mid TEXT NOT NULL,
		ref BLOB NOT NULL,
		UNIQUE(owner, mid)
	)`)
	if err != nil {
		return err
	}
	return c.db.QueryRowContext(ctx, "SELECT count(*) FROM whatscli_imports").Scan(&c.pendingImports)
}

func (c *Client) resumeImports() {
	select {
	case c.imports <- struct{}{}:
	default: // another wake-up is already pending
	}
}

const importRetry = "No se pudo descargar parte del historial. Reintentando…"

func (c *Client) importDone() {
	c.update(func(s *model.Status) {
		c.pendingImports--
		if s.Detail == importRetry {
			s.Detail = ""
		}
	})
}

func (c *Client) importFailure() bool {
	c.fail("No se pudo sincronizar el historial. Comprueba el espacio disponible y vuelve a abrir WhatsCLI.")
	c.cancel()
	return false
}

// Only the phone's authenticated protocol messages can reach this function.
// An inline bootstrap is applied before the acknowledgement. It can contain
// secrets and is never copied into the journal.
func (c *Client) acceptHistory(mid string, n *waE2E.HistorySyncNotification) bool {
	if !validMessageID(mid) || !c.Linked() {
		return false
	}
	switch {
	case n.GetSyncType() == waE2E.HistorySyncType_NO_HISTORY:
		c.update(func(*model.Status) { c.bootstrapDone = true })
	case n.InitialHistBootstrapInlinePayload != nil:
		c.update(func(*model.Status) { c.pendingImports++ })
		h, err := c.api.DownloadHistorySync(c.ctx, n, true)
		if err != nil {
			return c.importFailure()
		}
		if !c.history(h) {
			return false
		}
		c.importDone()
	case n.GetDirectPath() != "":
		if !strings.HasPrefix(n.GetDirectPath(), "/") || len(n.GetDirectPath()) > 16384 ||
			len(n.GetEncHandle()) > 4096 || len(n.MediaKey) != 32 || len(n.FileSHA256) != 32 || len(n.FileEncSHA256) != 32 {
			return false
		}
		// Copy an allowlist, excluding inline content, metadata and unknown fields.
		ref, err := proto.Marshal(&waE2E.HistorySyncNotification{
			FileSHA256: n.FileSHA256, FileEncSHA256: n.FileEncSHA256,
			DirectPath: n.DirectPath, MediaKey: n.MediaKey, EncHandle: n.EncHandle,
		})
		if err != nil {
			return false
		}
		// Pause sending before the journal write can block. Pending history
		// may carry locks or a disappearing timer for the destination.
		c.update(func(*model.Status) { c.pendingImports++ })
		res, err := c.db.ExecContext(c.ctx, `INSERT INTO whatscli_imports(owner,mid,ref)
			SELECT jid, ?, ? FROM whatsmeow_device WHERE true
			ON CONFLICT(owner,mid) DO NOTHING`, mid, ref)
		if err != nil {
			return c.importFailure()
		}
		if count, err := res.RowsAffected(); err != nil {
			return c.importFailure()
		} else if count == 0 {
			// A duplicate does not complete the original import or its retry.
			c.update(func(*model.Status) { c.pendingImports-- })
		}
		c.resumeImports()
	}
	// This protocol receipt goes to our own phone, never to a chat.
	return c.api.SendProtocolMessageReceipt(c.ctx, mid, types.ReceiptTypeHistorySync) == nil
}

// Process one encrypted reference at a time, keeping RAM bounded by one
// downloaded blob. On cancellation the entire chunk is safe to replay. All
// message mutations in the index are idempotent.
func (c *Client) runImports() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.imports:
		}
		delay := time.Second
		for c.ctx.Err() == nil && c.state.Load().Online {
			var seq int64
			var mid string
			var ref []byte
			err := c.db.QueryRowContext(c.ctx, "SELECT seq,mid,ref FROM whatscli_imports ORDER BY seq LIMIT 1").Scan(&seq, &mid, &ref)
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			n := &waE2E.HistorySyncNotification{}
			if err != nil || proto.Unmarshal(ref, n) != nil {
				c.importFailure()
				return
			}
			downloaded, done := c.downloadHistory(mid, n)
			if !done {
				c.update(func(s *model.Status) {
					if s.Online && s.Detail == "" {
						s.Detail = importRetry
					}
				})
				select {
				case <-c.ctx.Done():
					return
				case <-time.After(delay):
					delay = min(30*time.Second, delay*2)
				}
				continue
			}
			if _, err = c.db.ExecContext(c.ctx, "DELETE FROM whatscli_imports WHERE seq=?", seq); err != nil {
				c.importFailure()
				return
			}
			c.importDone()
			if downloaded {
				// Delete the remote copy asynchronously after committing the local
				// index AND retiring the reference so subsequent chunks don't stall.
				directPath, encHash, encHandle := n.GetDirectPath(), n.FileEncSHA256, n.GetEncHandle()
				c.workers.Go(func() {
					ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
					defer cancel()
					_ = c.api.DeleteMedia(ctx, whatsmeow.MediaHistory, directPath, encHash, encHandle)
				})
			}
			delay = time.Second
		}
	}
}

func (c *Client) downloadHistory(mid string, n *waE2E.HistorySyncNotification) (downloaded, done bool) {
	ctx, cancel := context.WithTimeout(c.ctx, 2*time.Minute)
	defer cancel()
	h, err := c.api.DownloadHistorySync(ctx, n, true)
	if err != nil {
		switch {
		case errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403),
			errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404),
			errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410):
			// A stale URL will not improve with retries. Ask the phone for
			// a fresh upload instead of blocking subsequent chunks forever.
			return false, c.api.SendHistorySyncServerErrorReceipt(ctx, mid, n.MediaKey) == nil
		default:
			return false, false
		}
	}
	return true, c.history(h)
}
