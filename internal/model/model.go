// Package model defines the local API and the data exchanged between the
// terminal, the WhatsApp connection and the encrypted message index.
// Times are Unix seconds. IDs are opaque WhatsApp identifiers (JIDs for chats).
package model

import (
	"context"
	"crypto/sha256"
	"errors"
)

var (
	ErrInvalid   = errors.New("datos no válidos")
	ErrNotFound  = errors.New("no se ha encontrado el chat o mensaje")
	ErrConflict  = errors.New("la clave de envío ya se usó para otro mensaje")
	ErrSyncing   = errors.New("sincronización pendiente, inténtalo en unos segundos")
	ErrOffline   = errors.New("sin conexión con WhatsApp")
	ErrUnlinked  = errors.New("dispositivo sin vincular")
	ErrLocked    = errors.New("chat bloqueado")
	ErrRejected  = errors.New("el envío anterior fue rechazado, revisa el destino y usa una nueva clave si quieres intentarlo de nuevo")
	ErrUnknown   = errors.New("envío sin confirmar, comprueba el chat antes de volver a enviar")
	ErrUpload    = errors.New("no se pudo subir la imagen")
	ErrForbidden = errors.New("operación no autorizada")
)

const MaxTextBytes = 16 * 1024

type Status struct {
	State  string `json:"state"` // offline, connecting, pairing, online, disconnected, logged_out, error
	Linked bool   `json:"linked"`
	Online bool   `json:"online"`
	Synced bool   `json:"synced"`
	Demo   bool   `json:"demo"`
	Detail string `json:"detail,omitempty"` // short, safe Spanish description
	QR     string `json:"-"`                // ephemeral, interactive surface only
}

type Chat struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Preview      string  `json:"preview,omitempty"`
	Expiration   *uint32 `json:"expiration,omitempty"`
	Timestamp    int64   `json:"timestamp"`
	TimerVersion int64   `json:"-"`
	Unread       int     `json:"unread"`
	// Higher priority names win. 0 fallback, 1 push name, 2 group title, 3 saved contact.
	NamePriority int  `json:"-"`
	Group        bool `json:"group"`
}

type Message struct {
	ID        string `json:"id"`
	ChatID    string `json:"chat_id"`
	SenderID  string `json:"sender_id,omitempty"`
	Sender    string `json:"sender,omitempty"`
	Kind      string `json:"kind"` // text, image, audio, video, document, sticker, deleted, ...
	Text      string `json:"text"`
	Status    string `json:"status,omitempty"` // pending, unknown, sent, delivered, read, failed
	ReplyTo   string `json:"reply_to,omitempty"`
	Timestamp int64  `json:"timestamp"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	FromMe    bool   `json:"from_me"`
	Edited    bool   `json:"edited,omitempty"`
	// A text-only image or sticker has no thumbnail or download reference.
	// A later history sync can fill it in without changing the message text.
	MediaMissing bool `json:"-"`
	// Input only. Regular reads, including search and replies, never fetch
	// preview bytes or download credentials from the encrypted store.
	Media *Media `json:"-"`
}

type Media struct {
	Thumbnail []byte `json:"-"`
	Download  []byte `json:"-"`
	// Input to outbox reservation only. Omitted on ordinary reads.
	UploadSHA256 *[sha256.Size]byte `json:"-"`
}

const (
	MaxThumbnailBytes = 64 << 10
	MaxImageBytes     = 8 << 20
	MaxImagePixels    = 12 << 20
	MaxSendImageSide  = 4096
)

// ImageSender is restricted to the profile owner's terminal, like ImageSource.
// Text is the optional caption. The JPEG never travels over the shared socket.
type ImageSender interface {
	SendImage(context.Context, SendRequest, []byte) (Message, error)
}

// ImageUpload is ephemeral. Only the thumbnail and an authenticated download
// reference belong in the message index for a linked account.
type ImageUpload struct {
	JPEG          []byte `json:"-"`
	Caption       string
	Width, Height uint32
	// Call after upload and before dispatch. A rejected or expired
	// reservation must not send the media key to the recipient.
	SaveReference func(context.Context, []byte) error `json:"-"`
}

// Display's zero value preserves the original, private terminal defaults.
type Display struct {
	ShowMedia   bool
	KeepVisible bool
}

// DisplayStore is local to the profile owner. Display preferences do not
// travel over the shared socket or change a different terminal's settings.
type DisplayStore interface {
	Display(context.Context) (Display, error)
	SaveDisplay(context.Context, Display) error
}

type ImageSize uint8

const (
	PreviewSize ImageSize = iota // prefer an embedded thumbnail
	FullSize                     // require the attachment delivered by WhatsApp
)

type ImageData struct {
	Bytes       []byte    `json:"-"`
	Size        ImageSize `json:"-"` // actual source, even if a preview required a download
	CanDownload bool      `json:"-"` // embedded thumbnail also has an attachment reference
}

// ImageSource is intentionally separate from API and Access. Only the local
// terminal can request image bytes, not shared clients or agents.
type ImageSource interface {
	LoadImage(context.Context, Message, ImageSize) (ImageData, error)
}

// MediaRecovery is confined to the profile owner's terminal. The phone
// lookup is separate from loading pixels and cannot be invoked over IPC.
type MediaRecovery interface {
	RecoverMedia(context.Context, []Message) error
}

const MaxMediaRecovery = 8

func (m Message) MissingImage() bool {
	return m.MediaMissing && !m.Edited && (m.Kind == "image" || m.Kind == "sticker")
}

// Match the original envelope, irrespective of receipts or contact renames.
func (m Message) SameAttachment(other Message) bool {
	return m.ChatID == other.ChatID && m.ID == other.ID && m.Kind == other.Kind &&
		m.FromMe == other.FromMe && m.SenderID == other.SenderID && m.Timestamp == other.Timestamp &&
		m.ExpiresAt == other.ExpiresAt && m.Edited == other.Edited
}

type Receipt struct {
	ChatID string
	IDs    []string
	Status string
}

type Batch struct {
	MarkRead    map[string]int64
	ClearBefore map[string]int64
	Locked      map[string]bool
	Restricted  map[string]bool
	Contacts    []Chat
	History     bool // history batches never increment unread counters per message
	Chats       []Chat
	Messages    []Message
	Receipts    []Receipt
	Aliases     map[string]string // old JID -> canonical JID
}

type ChatQuery struct {
	Query  string `json:"query,omitempty"`
	Filter string `json:"filter,omitempty"` // empty for all, direct, group, unread
	Limit  int    `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}
type Chats struct {
	Items []Chat `json:"items"` // newest first
	Next  string `json:"next,omitempty"`
}
type MessageQuery struct {
	ChatID string `json:"chat_id,omitempty"` // optional for non-empty searches
	Query  string `json:"query,omitempty"`
	Limit  int    `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}
type Messages struct {
	Items []Message `json:"items"`          // chronological within each page
	Next  string    `json:"next,omitempty"` // older messages
}
type SendRequest struct {
	ChatID  string `json:"chat_id"`
	Text    string `json:"text"`
	ReplyTo string `json:"reply_to,omitempty"`
	Key     string `json:"key,omitempty"` // optional idempotency key
}

type Reader interface {
	Chats(context.Context, ChatQuery) (Chats, error)
	Messages(context.Context, MessageQuery) (Messages, error)
}
type API interface {
	Reader
	Status(context.Context) (Status, error)
	Send(context.Context, SendRequest) (Message, error)
	MarkRead(context.Context, string) error    // local only
	Subscribe(context.Context) <-chan struct{} // coalesced change notifications
}

// Access provides exact chat lookup to command line and scoped MCP clients.
type Access interface {
	API
	Chat(context.Context, string) (Chat, error)
}

type Sink interface {
	Apply(context.Context, Batch) error
	SetStatus(Status)
}
