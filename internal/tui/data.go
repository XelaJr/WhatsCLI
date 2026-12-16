package tui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/skip2/go-qrcode"
)

type fields uint8

const (
	connection fields = 1 << iota
	contacts
	messages
	all = connection | contacts | messages
)

type snapshot struct {
	fields                       fields
	generation                   uint64
	status                       model.Status
	qrBitmap                     [][]bool
	hasQRBitmap                  bool
	chatQueries                  [2]model.ChatQuery
	query                        model.MessageQuery
	speculative                  bool
	chats                        [2]model.Chats
	page                         model.Messages
	outsidePage                  *model.Chat
	statusErr, chatsErr, pageErr error
}

var errRecipient = errors.New("ha cambiado el identificador del chat")

func (s *snapshot) readMessages(ctx context.Context, api model.API) {
	// A conversation can move out of its page because of incoming traffic.
	// Check its exact identity before continuing to show a cached header.
	if access, ok := api.(model.Access); ok && s.fields&contacts != 0 && s.chatsErr == nil {
		match := func(chat model.Chat) bool { return chat.ID == s.query.ChatID }
		if !slices.ContainsFunc(s.chats[0].Items, match) && !slices.ContainsFunc(s.chats[1].Items, match) {
			chat, err := access.Chat(ctx, s.query.ChatID)
			if err != nil {
				s.pageErr = err
				return
			}
			if !match(chat) {
				s.pageErr = errRecipient
				return
			}
			chat.Preview = ""
			s.outsidePage = &chat
		}
	}
	s.page, s.pageErr = api.Messages(ctx, s.query)
	for _, m := range s.page.Items {
		if m.ChatID != s.query.ChatID {
			// A reconciled alias may be valid for reading from the store
			// while being a different send target. Require a new selection.
			s.pageErr = errRecipient
			return
		}
	}
}

func dropConversation(err error) bool {
	return errors.Is(err, model.ErrLocked) || errors.Is(err, model.ErrNotFound) ||
		errors.Is(err, model.ErrForbidden) || errors.Is(err, errRecipient)
}

func (a *app) chatQueries() (q [2]model.ChatQuery) {
	for i, filter := range []string{"direct", "group"} {
		q[i] = model.ChatQuery{
			Query: strings.TrimSpace(a.search.value), Filter: filter,
			Limit: 100, Cursor: a.chats[i].current(),
		}
	}
	return
}

func (a *app) messageQuery() model.MessageQuery {
	return model.MessageQuery{
		ChatID: a.selected.ID, Query: strings.TrimSpace(a.history.search.value),
		Limit: 100, Cursor: a.history.current(),
	}
}

// At most one read is in flight. New selections and notifications coalesce
// into a fresh request, and the UI checks the entire query before applying a
// response, including the recipient and cursor.
func (a *app) fetch() {
	s := snapshot{fields: a.want, chatQueries: a.chatQueries(), query: a.messageQuery(), generation: a.generation}
	a.want, a.reading = 0, true
	// Continue to observe revocations and deletions while our own desktop
	// viewer has focus. The hidden terminal still never marks a message read.
	if a.opts.LoginOnly || a.obscured() && a.window == nil {
		s.fields = connection
	}
	lastQR := a.status.QR
	startGroup := a.group
	selectLast := a.selectLast
	a.wg.Go(func() {
		ctx, cancel := context.WithTimeout(a.ctx, 6*time.Second)
		defer cancel()
		s.status, s.statusErr = a.api.Status(ctx)
		if s.statusErr == nil && !s.status.Linked && s.status.State == "pairing" &&
			s.status.QR != "" && s.status.QR != lastQR && len(s.status.QR) < 4096 {
			if q, err := qrcode.New(s.status.QR, qrcode.Low); err == nil {
				s.qrBitmap = q.Bitmap()
				s.hasQRBitmap = true
			}
		}
		if s.statusErr == nil && (s.status.Linked || s.status.Demo) && s.status.State != "logged_out" {
			var wg sync.WaitGroup
			var chatsErr [2]error
			if s.fields&contacts != 0 {
				for i, q := range s.chatQueries {
					wg.Add(1)
					go func(idx int, cq model.ChatQuery) {
						defer wg.Done()
						s.chats[idx], chatsErr[idx] = a.api.Chats(ctx, cq)
					}(i, q)
				}
			}
			// Run Messages concurrently with Chats when ChatID is already known.
			needOutsideCheck := false
			if s.fields&messages != 0 && s.query.ChatID != "" {
				if _, ok := a.api.(model.Access); ok && s.fields&contacts != 0 {
					needOutsideCheck = true
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					s.page, s.pageErr = a.api.Messages(ctx, s.query)
					for _, m := range s.page.Items {
						if m.ChatID != s.query.ChatID {
							s.pageErr = errRecipient
							return
						}
					}
				}()
			}
			wg.Wait()
			if chatsErr[0] != nil {
				s.chatsErr = chatsErr[0]
			} else if chatsErr[1] != nil {
				s.chatsErr = chatsErr[1]
			}
			if needOutsideCheck && s.chatsErr == nil {
				match := func(chat model.Chat) bool { return chat.ID == s.query.ChatID }
				if !slices.ContainsFunc(s.chats[0].Items, match) && !slices.ContainsFunc(s.chats[1].Items, match) {
					if access, ok := a.api.(model.Access); ok {
						chat, err := access.Chat(ctx, s.query.ChatID)
						if err != nil {
							s.pageErr = err
						} else if !match(chat) {
							s.pageErr = errRecipient
						} else {
							chat.Preview = ""
							s.outsidePage = &chat
						}
					}
				}
			}
			// Eliminate the 2-round-trip startup waterfall: when no chat is selected yet
			// and contacts just arrived, speculatively fetch the auto-selected chat's messages.
			if s.fields&messages != 0 && s.fields&contacts != 0 && s.chatsErr == nil && s.query.ChatID == "" {
				g := startGroup
				if len(s.chats[g].Items) == 0 {
					g = 1 - g
				}
				if items := s.chats[g].Items; len(items) > 0 {
					idx := 0
					if selectLast {
						idx = len(items) - 1
					}
					s.query.ChatID = items[idx].ID
					s.speculative = true
					s.readMessages(ctx, a.api)
				}
			}
		}
		select {
		case a.reads <- s:
		case <-a.ctx.Done():
		}
	})
}

func (a *app) apply(s snapshot) bool {
	if s.generation != a.generation {
		return false
	}
	if errors.Is(s.statusErr, model.ErrUnlinked) || errors.Is(s.chatsErr, model.ErrUnlinked) || errors.Is(s.pageErr, model.ErrUnlinked) {
		s.statusErr = nil
		s.status = model.Status{State: "logged_out", Detail: "Dispositivo desvinculado."}
	}
	if s.statusErr != nil {
		a.cancelPaste()
		a.drag = textDrag{}
		a.status = model.Status{State: "error", Detail: "No se pudo consultar la sesión. Pulsa Ctrl+L para reintentar."}
		a.qr, a.loginDone, a.loginTimeout = nil, nil, nil
		a.revalidating = false
		return true
	}
	if s.status.State != "pairing" || s.status.Linked {
		s.status.QR = ""
	}
	if a.status.QR != s.status.QR || s.status.Linked {
		a.qr = nil
		if !s.status.Linked && s.status.QR != "" && len(s.status.QR) < 4096 {
			if s.hasQRBitmap {
				a.qr = s.qrBitmap
			} else if q, err := qrcode.New(s.status.QR, qrcode.Low); err == nil {
				a.qr = q.Bitmap()
			}
		}
	}
	if !a.status.Synced && s.status.Synced {
		a.history.retryPreviews()
	}
	a.status = s.status
	if a.opts.LoginOnly {
		a.revalidating = false
		if !s.status.Online {
			a.loginDone, a.loginTimeout = nil, nil
		} else {
			if a.loginTimeout == nil {
				a.loginTimeout = time.After(25 * time.Second)
			}
			if s.status.Synced {
				a.loginDone = time.After(2500 * time.Millisecond)
			} else {
				a.loginDone = nil
			}
		}
		return true
	}
	if !a.interactive() {
		a.cancelPaste()
		a.chatView, a.help = chatView{}, false
		a.viewCache = viewCache{}
		a.notice, a.expiryAt = "", nil
		a.revalidating = false
		return true
	}
	if a.obscured() && a.window == nil {
		return false
	}
	if a.revalidating {
		if s.chatsErr != nil || (s.pageErr != nil && !dropConversation(s.pageErr)) {
			a.notify("No se pudo actualizar. Ctrl+L para reintentar.")
			return true
		}
		a.revalidating = false
	}
	if s.fields&contacts != 0 && s.chatQueries == a.chatQueries() {
		if s.chatsErr != nil {
			a.notify(queryError(s.chatsErr))
		} else {
			a.setChats(s.chats)
		}
	}
	if s.fields&messages != 0 && s.query.ChatID != "" && s.query == a.messageQuery() {
		if s.speculative {
			// Speculative startup fetch already satisfied the messages request
			// scheduled by setChats()->choose().
			a.want &^= messages
		}
		if s.pageErr == nil {
			if s.outsidePage != nil {
				a.selected = *s.outsidePage
			}
			a.history.set(s.page)
			a.hydrateHistoryPreviews()
			a.expiryAt = expiration(s.page.Items)
			return true
		}
		a.notify(queryError(s.pageErr))
		a.history.loading = false
		if dropConversation(s.pageErr) {
			a.cancelPaste()
			a.drag = textDrag{}
			c := &a.chats[a.group]
			c.items = slices.DeleteFunc(c.items, func(chat model.Chat) bool { return chat.ID == a.selected.ID })
			a.chatsRev++
			delete(a.drafts, a.selected.ID)
			a.viewCache = viewCache{}
			a.previewCache.clear()
			if a.p.graphics != nil {
				a.p.graphics.purgeNext = true
			}
			a.history, a.selected, a.selectedIdx, a.focus = timeline{}, model.Chat{}, -1, list
		}
	}
	return true
}

func expiration(items []model.Message) <-chan time.Time {
	var soonest int64
	now := time.Now()
	nowUnix := now.Unix()
	for _, m := range items {
		if t := m.ExpiresAt; t > nowUnix && (soonest == 0 || t < soonest) {
			soonest = t
		}
	}
	if soonest > 0 {
		return time.After(time.Unix(soonest, 0).Sub(now))
	}
	return nil
}

func queryError(err error) string {
	switch {
	case errors.Is(err, model.ErrInvalid):
		return "Revisa la búsqueda. Usa un máximo de 16 palabras y 256 bytes."
	case errors.Is(err, errRecipient):
		return "Ha cambiado el identificador. Vuelve a elegir el destinatario."
	case errors.Is(err, model.ErrLocked), errors.Is(err, model.ErrForbidden):
		return "Este chat está bloqueado."
	case errors.Is(err, model.ErrNotFound):
		return "El chat o mensaje ya no está disponible."
	default:
		return "No se pudo leer el historial. Pulsa Ctrl+L para reintentar."
	}
}

func (a *app) setChats(chats [2]model.Chats) {
	a.chatsRev++
	for i, page := range chats {
		items := page.Items
		// Only clone if any item actually carries a Preview we must scrub
		// without mutating caller-owned test slices.
		needScrub := false
		for j := range items {
			if items[j].Preview != "" {
				needScrub = true
				break
			}
		}
		if needScrub {
			items = slices.Clone(items)
			for j := range items {
				items[j].Preview = ""
			}
		}
		a.chats[i].items, a.chats[i].next = items, page.Next
	}
	// A new message may reorder either list or move a conversation off the
	// current page. Never change a draft's recipient due to a refresh.
	if a.selected.ID != "" {
		if i := a.index(); i >= 0 {
			a.selected = a.chats[a.group].items[i]
		}
		return
	}
	if len(a.chats[a.group].items) == 0 {
		a.group = 1 - a.group
	}
	items := a.chats[a.group].items
	if len(items) == 0 {
		a.openWhenLoaded = false
		return
	}
	i := 0
	if a.selectLast {
		i = len(items) - 1
	}
	a.selectLast = false
	a.choose(a.group, i)
	if a.openWhenLoaded {
		a.open()
	}
}

func (a *app) markVisible() {
	if a.opts.ReadOnly || !a.interactive() || !a.chatActive() || a.focus != composer || a.marking != "" || a.markFailed == a.selected.ID ||
		a.layout.tooSmall || a.selected.ID == "" || a.selected.Unread < 1 ||
		a.history.loading || a.history.search.value != "" || a.history.scroll > 0 ||
		a.history.current() != "" || len(a.history.items) == 0 {
		return
	}
	chat := a.selected
	a.marking = chat.ID
	a.wg.Go(func() {
		ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
		defer cancel()
		a.marks <- markResult{chat, a.api.MarkRead(ctx, chat.ID)}
	})
}

type markResult struct {
	chat model.Chat
	err  error
}

func (a *app) marked(r markResult) bool {
	a.marking = ""
	if r.chat.ID != a.selected.ID || r.chat.Timestamp != a.selected.Timestamp {
		return false
	}
	if r.err != nil {
		a.notify("No se pudo actualizar el contador local de mensajes.")
		a.markFailed = r.chat.ID
		return true
	}
	a.selected.Unread = 0
	if i := a.index(); i >= 0 {
		a.chats[a.group].items[i].Unread = 0
		a.chatsRev++
	}
	return true
}

type composition struct {
	editor
	photos               draftPhotos
	replyTo, key, issue  string
	replyAt, replyExpiry int64
}

type draft struct {
	composition
	pending      bool
	pendingBytes int
	unsent       []composition
}

func (a *app) draft() *draft {
	if a.drafts == nil {
		a.drafts = make(map[string]*draft)
	}
	d := a.drafts[a.selected.ID]
	if d == nil {
		d = &draft{}
		a.drafts[a.selected.ID] = d
	}
	return d
}

func (d *draft) recover() {
	if len(d.unsent) == 0 {
		return
	}
	if d.value != "" || d.replyTo != "" || d.photos[0] != nil {
		d.unsent = append(d.unsent, d.composition)
	}
	d.composition = d.unsent[0]
	d.unsent[0] = composition{}
	d.unsent = d.unsent[1:]
}

type sendResult struct {
	chatID  string
	draft   *draft
	content composition
	err     error
}

const syncingNotice = "Sincronizando. Conservamos tu borrador."

func sendKey() string {
	var nonce [16]byte
	rand.Read(nonce[:])
	return "tui-" + hex.EncodeToString(nonce[:])
}

func (a *app) send() {
	if a.opts.ReadOnly || !a.chatActive() || a.focus != composer || a.selected.ID == "" || !a.interactive() || a.layout.tooSmall {
		return
	}
	d := a.draft()
	sender, ok := a.api.(model.ImageSender)
	if d.photos[0] != nil && !ok {
		a.notify("Envía fotos desde la ventana que comparte la sesión.")
		return
	}
	if d.photos[0] == nil && strings.TrimSpace(d.value) == "" {
		return
	}
	if !a.status.Online && !a.status.Demo {
		a.notify("Sin conexión. Conservamos tu borrador en esta ventana.")
		return
	}
	if !a.status.Synced {
		a.notify(syncingNotice)
		return
	}
	if d.pending {
		a.notify("Espera a que termine el envío anterior.")
		return
	}
	if d.replyTo != "" && d.replyExpiry > 0 && d.replyExpiry <= time.Now().Unix() {
		a.notify("El mensaje ha caducado. Pulsa Esc para cancelar la respuesta.")
		return
	}
	if d.key == "" {
		d.key = sendKey()
	}
	r := sendResult{chatID: a.selected.ID, draft: d, content: d.composition}
	d.pendingBytes = d.photos.bytes()
	d.pending, d.composition = true, composition{}
	a.wg.Go(func() {
		// Photos are separate messages. Keep only the unsent suffix if
		// interrupted, with the exact key of its first unconfirmed photo.
		for {
			c := r.content
			req := model.SendRequest{ChatID: r.chatID, Text: c.value, Key: c.key, ReplyTo: c.replyTo}
			if c.photos[0] == nil {
				ctx, cancel := context.WithTimeout(a.ctx, 45*time.Second)
				_, r.err = a.api.Send(ctx, req)
				cancel()
				break
			}
			ctx, cancel := context.WithTimeout(a.ctx, 100*time.Second)
			_, r.err = sender.SendImage(ctx, req, c.photos[0].jpeg)
			cancel()
			if r.err != nil || c.photos[1] == nil {
				break
			}
			c.photos.remove(0)
			r.content = composition{photos: c.photos, key: sendKey()}
		}
		select {
		case a.sends <- r:
		case <-a.ctx.Done():
		}
	})
}

// Only an explicit rejection permits a new key. Timeouts, lost acknowledgements
// and unrecognized failures must keep the original operation id on a retry.
func recoverSend(c composition, err error) composition {
	c.issue = "Sin confirmar. Comprueba el chat antes de reenviar."
	switch {
	case errors.Is(err, model.ErrUnknown):
		return c
	case errors.Is(err, model.ErrSyncing):
		c.issue = syncingNotice
	case errors.Is(err, model.ErrOffline):
		c.issue = "Sin conexión. Mensaje sin enviar."
	case errors.Is(err, model.ErrUpload):
		c.issue = "No se pudo subir la foto. Intro para reintentar."
	case errors.Is(err, model.ErrRejected):
		c.issue = "Envío rechazado. Revisa el destino antes de reintentar."
	case errors.Is(err, model.ErrForbidden):
		c.issue = "Envío no autorizado. Revisa los permisos de la sesión."
	case errors.Is(err, model.ErrInvalid), errors.Is(err, model.ErrNotFound), errors.Is(err, model.ErrLocked):
		c.issue = "No se puede enviar. Revisa el texto y el destinatario."
	default:
		return c
	}
	c.key = ""
	return c
}

// Never overwrite what was typed during the network call.
func (a *app) sent(r sendResult) {
	d := a.drafts[r.chatID]
	if d == nil || d != r.draft {
		return
	}
	d.pending, d.pendingBytes = false, 0
	if r.err != nil {
		r.content = recoverSend(r.content, r.err)
		if d.value == "" && d.replyTo == "" && d.photos[0] == nil {
			d.composition = r.content
		} else {
			d.unsent = append(d.unsent, r.content)
		}
	} else if a.selected.ID == r.chatID && a.focus == composer {
		a.newest()
	}
	a.want |= all
}
