package wa

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

// NewMessageID is called before the message is reserved in the local outbox.
func (c *Client) NewMessageID() string {
	return c.wa.GenerateMessageID()
}

// Sends and logout share a slot. Attachment downloads and phone lookups
// have independent slots. Closing cancels and joins all three.
func (c *Client) begin(ctx context.Context, slot chan struct{}) (context.Context, func(), error) {
	c.lifecycle.Lock()
	if c.closed || c.ctx == nil || !c.state.Load().Online {
		c.lifecycle.Unlock()
		return nil, nil, model.ErrOffline
	}
	c.workers.Add(1)
	c.lifecycle.Unlock()
	select {
	case <-ctx.Done():
		c.workers.Done()
		return nil, nil, ctx.Err()
	case <-c.ctx.Done():
		c.workers.Done()
		return nil, nil, model.ErrOffline
	case slot <- struct{}{}:
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	end := func() {
		stop()
		cancel()
		<-slot
		c.workers.Done()
	}
	if ctx.Err() != nil || c.ctx.Err() != nil || !c.state.Load().Online || !c.api.IsLoggedIn() || !c.api.IsConnected() {
		end()
		return nil, nil, model.ErrOffline
	}
	return ctx, end, nil
}

func (c *Client) Logout(ctx context.Context) error {
	if !c.Linked() {
		return model.ErrUnlinked
	}
	ctx, end, err := c.begin(ctx, c.outbound)
	if err != nil {
		return err
	}
	defer end()
	if err := c.api.Logout(ctx); err != nil {
		return errors.New("no se pudo confirmar la desvinculación. Comprueba los dispositivos vinculados en el móvil")
	}
	c.loggedOut()
	return nil
}

// Send returns the timestamp from the server acknowledgement, never the
// local wall-clock time. An ambiguous timeout must not be blindly retried.
func (c *Client) Send(ctx context.Context, m model.Message, quoted *model.Message, expiration uint32) (int64, error) {
	ctx, end, err := c.begin(ctx, c.outbound)
	if err != nil {
		return 0, err
	}
	defer end()
	to := parseAddress(m.ChatID)
	if !isChat(to) || !validMessageID(m.ID) || strings.TrimSpace(m.Text) == "" || len(m.Text) > model.MaxTextBytes || !utf8.ValidString(m.Text) {
		return 0, model.ErrInvalid
	}
	payload, err := c.buildText(ctx, m, quoted, expiration)
	if err != nil {
		return 0, err
	}
	return c.dispatch(ctx, to, m.ID, payload)
}

func (c *Client) SendImage(ctx context.Context, m model.Message, quoted *model.Message, expiration uint32,
	photo model.ImageUpload) (int64, error) {
	ctx, end, err := c.begin(ctx, c.outbound)
	if err != nil {
		return 0, err
	}
	defer end()
	to := parseAddress(m.ChatID)
	if !isChat(to) || !validMessageID(m.ID) || m.Kind != "image" || m.Media == nil ||
		m.Media.UploadSHA256 == nil || photo.SaveReference == nil ||
		len(m.Media.Thumbnail) == 0 || len(m.Media.Thumbnail) > model.MaxThumbnailBytes ||
		len(photo.JPEG) == 0 || len(photo.JPEG) > model.MaxImageBytes ||
		len(photo.Caption) > model.MaxTextBytes || !utf8.ValidString(photo.Caption) {
		return 0, model.ErrInvalid
	}
	info, err := c.messageContext(ctx, m, quoted, expiration)
	if err != nil {
		return 0, err
	}
	if !c.state.Load().Synced {
		return 0, model.ErrSyncing
	}
	// Upload alone cannot deliver the photo. The recipient only receives
	// the key and authenticated path when the message is dispatched.
	res, err := c.api.Upload(ctx, photo.JPEG, whatsmeow.MediaImage)
	if err != nil || res.FileLength != uint64(len(photo.JPEG)) || !bytes.Equal(res.FileSHA256, m.Media.UploadSHA256[:]) {
		return 0, model.ErrUpload
	}
	im := &waE2E.ImageMessage{
		URL: &res.URL, DirectPath: &res.DirectPath, MediaKey: res.MediaKey,
		FileSHA256: res.FileSHA256, FileEncSHA256: res.FileEncSHA256, FileLength: &res.FileLength,
		Mimetype: new("image/jpeg"), Width: &photo.Width, Height: &photo.Height,
		JPEGThumbnail: m.Media.Thumbnail, ContextInfo: info, MediaKeyTimestamp: new(time.Now().Unix()),
	}
	if photo.Caption != "" {
		im.Caption = &photo.Caption
	}
	ref := previewSource(nil, im)
	if ref == nil || len(ref.Download) == 0 {
		return 0, model.ErrUpload
	}
	if err := photo.SaveReference(ctx, ref.Download); err != nil {
		return 0, err
	}
	return c.dispatch(ctx, to, m.ID, &waE2E.Message{ImageMessage: im})
}

func (c *Client) dispatch(ctx context.Context, to types.JID, id string, payload *waE2E.Message) (int64, error) {
	// A new import or reconnect can start between the service's initial
	// check and the outbox reservation. Reject before handing bytes over.
	if st := c.state.Load(); !st.Online {
		return 0, model.ErrOffline
	} else if !st.Synced {
		return 0, model.ErrSyncing
	}
	resp, err := c.api.SendMessage(ctx, to, payload, whatsmeow.SendRequestExtra{
		ID:               id,
		CheckPermissions: true,
	})
	switch {
	case errors.Is(err, whatsmeow.ErrRecipientNotOnWhatsApp):
		return 0, model.ErrNotFound
	case errors.Is(err, whatsmeow.ErrNoPermissionInGroup):
		return 0, model.ErrForbidden
	case err != nil || resp.ID != id || resp.Timestamp.Unix() <= 0:
		return 0, model.ErrUnknown
	}
	return resp.Timestamp.Unix(), nil
}

func (c *Client) buildText(ctx context.Context, m model.Message, quote *model.Message, expiration uint32) (*waE2E.Message, error) {
	info, err := c.messageContext(ctx, m, quote, expiration)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return &waE2E.Message{Conversation: &m.Text}, nil
	}
	return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: &m.Text, ContextInfo: info,
	}}, nil
}

func (c *Client) messageContext(ctx context.Context, m model.Message, quote *model.Message, expiration uint32) (*waE2E.ContextInfo, error) {
	if (quote == nil) != (m.ReplyTo == "") {
		return nil, model.ErrInvalid
	}
	if expiration == 0 && quote == nil {
		return nil, nil
	}
	info := &waE2E.ContextInfo{}
	if expiration != 0 {
		info.Expiration = &expiration
	}
	if quote != nil {
		if m.ChatID != quote.ChatID || quote.ID != m.ReplyTo || !validMessageID(quote.ID) ||
			quote.Kind == "deleted" || (quote.ExpiresAt > 0 && quote.ExpiresAt <= time.Now().Unix()) {
			return nil, model.ErrInvalid
		}
		sender := parseAddress(quote.SenderID)
		if quote.FromMe {
			sender = c.wa.Store.GetJID().ToNonAD()
		}
		if !isChat(sender) || sender.Server == types.GroupServer {
			return nil, model.ErrInvalid
		}
		// Current Web devices address participants by LID where available.
		if sender.Server == types.DefaultUserServer && c.book.lids != nil {
			if lid, err := c.book.lids.GetLIDForPN(ctx, sender); err == nil && isChat(lid) && lid.Server == types.HiddenUserServer {
				sender = lid
			}
		}
		info.StanzaID = &quote.ID
		info.Participant = new(sender.String())
		// Refer to restricted or expiring messages by ID only. Copying their
		// body into a normal reply could extend its lifetime.
		if quote.ExpiresAt == 0 && quote.Kind == "text" {
			info.QuotedMessage = &waE2E.Message{Conversation: &quote.Text}
		} else {
			info.QuotedMessage = &waE2E.Message{Conversation: new("")}
		}
	}
	return info, nil
}

func validMessageID(id string) bool {
	if id == "" || len(id) > 256 {
		return false
	}
	for i := range len(id) {
		if id[i] < 0x21 || id[i] > 0x7e {
			return false
		}
	}
	return true
}
