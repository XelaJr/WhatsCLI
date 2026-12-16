package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/app"
	"github.com/XelaJr/WhatsCLI/internal/local"
	"github.com/XelaJr/WhatsCLI/internal/mcpserver"
	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/update"
	"github.com/XelaJr/WhatsCLI/internal/vault"
)

type failure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
type envelope struct {
	Version int      `json:"v"`
	OK      bool     `json:"ok"`
	Demo    bool     `json:"demo,omitempty"`
	Data    any      `json:"data,omitempty"`
	Error   *failure `json:"error,omitempty"`
}
type sendResult struct {
	DryRun    bool   `json:"dry_run"`
	ChatID    string `json:"chat_id"`
	Name      string `json:"name"`
	Group     bool   `json:"group"`
	ID        string `json:"id,omitempty"`
	Status    string `json:"status,omitempty"`
	Timestamp int64  `json:"timestamp,omitempty"`
	Bytes     int    `json:"bytes"`
}

type output struct {
	json, demo  bool
	out, stderr io.Writer
}

func (p output) writeJSON(v envelope) error {
	v.Version = 1
	v.Demo = p.demo
	raw, err := json.Marshal(v)
	if err != nil {
		return model.ErrInternal
	}
	// encoding/json already escapes ASCII controls < 0x20. Escape 0x7f, C1 and
	// bidi controls too, without changing the value decoded by JSON consumers.
	// Fast path avoids extra copies and rune decoding: among UTF-8 sequences
	// >= 0x80, only lead bytes 0xc2 (U+0080..009F), 0xd8 (U+061C), and 0xe2
	// (U+200E..200F, U+202A..202E, U+2066..2069) can be C1 or bidi controls,
	// and none of those bytes can appear as UTF-8 continuation bytes.
	n := len(raw)
	i := 0
	for i < n {
		b := raw[i]
		if b < ' ' || b == 0x7f {
			break
		}
		if b == 0xc2 {
			if i+1 < n && raw[i+1] <= 0x9f {
				break
			}
			i += 2
			continue
		}
		if b == 0xd8 {
			if i+1 < n && raw[i+1] == 0x9c {
				break
			}
			i += 2
			continue
		}
		if b == 0xe2 {
			if i+2 < n {
				b1, b2 := raw[i+1], raw[i+2]
				if (b1 == 0x80 && (b2 == 0x8e || b2 == 0x8f || (b2 >= 0xaa && b2 <= 0xae))) ||
					(b1 == 0x81 && b2 >= 0xa6 && b2 <= 0xa9) {
					break
				}
			}
			i += 3
			continue
		}
		i++
	}
	if i >= n {
		raw = append(raw, '\n')
		_, err = p.out.Write(raw)
		return err
	}
	var buf strings.Builder
	buf.Grow(n + 16)
	buf.Write(raw[:i])
	for i < n {
		r, sz := utf8.DecodeRune(raw[i:])
		i += sz
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			fmt.Fprintf(&buf, "\\u%04x", r)
		} else {
			buf.WriteRune(r)
		}
	}
	buf.WriteByte('\n')
	_, err = io.WriteString(p.out, buf.String())
	return err
}

func safe(value string) string {
	n := len(value)
	i := 0
	for i < n {
		b := value[i]
		if b < ' ' || b == 0x7f {
			break
		}
		// Unlike JSON output, this text may not be valid UTF-8. Never skip
		// the bytes after a lead byte: each one is checked on its own turn,
		// so a control byte cannot hide behind a truncated sequence.
		if b == 0xc2 {
			if i+1 < n && value[i+1] >= 0x80 && value[i+1] <= 0x9f {
				break
			}
		} else if b == 0xd8 {
			if i+1 < n && value[i+1] == 0x9c {
				break
			}
		} else if b == 0xe2 && i+2 < n {
			b1, b2 := value[i+1], value[i+2]
			if (b1 == 0x80 && (b2 == 0x8e || b2 == 0x8f || (b2 >= 0xa8 && b2 <= 0xae))) ||
				(b1 == 0x81 && b2 >= 0xa6 && b2 <= 0xa9) {
				break
			}
		}
		i++
	}
	if i >= n {
		return value
	}
	var b strings.Builder
	b.Grow(n)
	b.WriteString(value[:i])
	for _, r := range value[i:] {
		if r == '\n' {
			b.WriteRune('↵')
		} else if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == '\u2028' || r == '\u2029' {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func appendDate(b *strings.Builder, ts int64) {
	if ts == 0 {
		b.WriteString("—")
		return
	}
	t := time.Unix(ts, 0).Local()
	y, m, d := t.Date()
	h, min, _ := t.Clock()
	yy := y % 100
	if yy < 0 {
		yy += 100
	}
	var buf [14]byte
	buf[0] = byte('0' + d/10)
	buf[1] = byte('0' + d%10)
	buf[2] = '/'
	buf[3] = byte('0' + int(m)/10)
	buf[4] = byte('0' + int(m)%10)
	buf[5] = '/'
	buf[6] = byte('0' + yy/10)
	buf[7] = byte('0' + yy%10)
	buf[8] = ' '
	buf[9] = byte('0' + h/10)
	buf[10] = byte('0' + h%10)
	buf[11] = ':'
	buf[12] = byte('0' + min/10)
	buf[13] = byte('0' + min%10)
	b.Write(buf[:])
}

func (p output) emit(v any) error {
	if p.json {
		return p.writeJSON(envelope{OK: true, Data: v})
	}
	var b strings.Builder
	switch d := v.(type) {
	case string:
		b.Grow(len(d) + 64)
	case model.Chats:
		b.Grow(len(d.Items)*96 + 96)
	case model.Messages:
		b.Grow(len(d.Items)*128 + 96)
	default:
		b.Grow(128)
	}
	if p.demo {
		b.WriteString("DEMO · Solo datos ficticios. Sin envíos reales.\n")
	}
	var next string
	switch d := v.(type) {
	case string:
		b.WriteString(d)
		if !strings.HasSuffix(d, "\n") {
			b.WriteByte('\n')
		}
	case model.Status:
		switch {
		case !d.Linked:
			b.WriteString("Sin vincular. Abre whatscli para escanear el QR.\n")
		case d.Online && d.Synced:
			b.WriteString("Vinculado · En línea · Sincronizado\n")
		case d.Online:
			b.WriteString("Vinculado · En línea\n")
		default:
			b.WriteString("Vinculado · Sin conexión activa\n")
		}
		if d.Detail != "" {
			b.WriteString(safe(d.Detail))
			b.WriteByte('\n')
		}
	case model.Chats:
		if len(d.Items) == 0 {
			b.WriteString("Sin conversaciones. Prueba con whatscli sync.\n")
		}
		var num [20]byte
		for _, c := range d.Items {
			appendDate(&b, c.Timestamp)
			b.WriteString("  ")
			if c.Group {
				b.WriteByte('#')
			} else {
				b.WriteByte(' ')
			}
			b.WriteByte(' ')
			id := safe(c.ID)
			b.WriteString(id)
			for pad := 34 - utf8.RuneCountInString(id); pad > 0; pad-- {
				b.WriteByte(' ')
			}
			b.WriteString("  ")
			b.WriteString(safe(c.Name))
			if c.Unread > 0 {
				b.WriteString("  (")
				b.Write(strconv.AppendInt(num[:0], int64(c.Unread), 10))
				b.WriteByte(')')
			}
			b.WriteByte('\n')
		}
		next = d.Next
	case model.Messages:
		if len(d.Items) == 0 {
			b.WriteString("Sin mensajes que mostrar.\n")
		}
		for _, m := range d.Items {
			from := m.Sender
			if from == "" {
				from = m.SenderID
			}
			if m.FromMe {
				from = "Tú"
			}
			if from == "" {
				from = m.ChatID
			}
			appendDate(&b, m.Timestamp)
			b.WriteString("  ")
			b.WriteString(safe(m.ChatID))
			b.WriteString("  ")
			b.WriteString(safe(from))
			b.WriteString(" › ")
			if m.Text == "" {
				b.WriteByte('[')
				b.WriteString(safe(m.Kind))
				b.WriteByte(']')
			} else {
				b.WriteString(safe(m.Text))
			}
			b.WriteByte('\n')
		}
		next = d.Next
	case sendResult:
		if d.DryRun {
			fmt.Fprintf(&b, "Vista previa · %s (%s) · %d bytes\nPara enviar, repite con --confirm --key CLAVE.\n", safe(d.Name), safe(d.ChatID), d.Bytes)
		} else {
			fmt.Fprintf(&b, "Envío confirmado · %s · %s\n", safe(d.ChatID), safe(d.ID))
		}
	case updateResult:
		d.write(&b)
	default:
		return model.ErrInternal
	}
	if next != "" {
		b.WriteString("Más resultados con --cursor ")
		b.WriteString(safe(next))
		b.WriteByte('\n')
	}
	_, err := io.WriteString(p.out, b.String())
	return err
}

func describe(err error) (failure, int) {
	// Only return curated errors. A driver or library may use arbitrary
	// inputs in an error message, including credentials or payload fragments.
	for _, e := range []error{errUsage, errTTY, errConfirm, errKey, errStdin, errRelease, mcpserver.ErrScope} {
		if errors.Is(err, e) {
			return failure{"usage", e.Error()}, 2
		}
	}
	for _, e := range []error{vault.ErrPassword, vault.ErrMode, vault.ErrKeyring, vault.ErrWeakPassword, vault.ErrMismatch, vault.ErrDamaged, vault.ErrPermissions, vault.ErrPath, app.ErrDatabase, app.ErrAccount} {
		if errors.Is(err, e) {
			return failure{"profile", e.Error()}, 3
		}
	}
	for _, e := range []error{errTUI, errMCP, local.ErrLongPath, local.ErrSocket, local.ErrClosed, app.ErrClose, app.ErrLogout} {
		if errors.Is(err, e) {
			return failure{"session", e.Error()}, 1
		}
	}
	// An update reports its own curated messages. Only the path of the
	// executable and the requested version can vary in them.
	var failed *update.Error
	if errors.As(err, &failed) {
		f := failure{"update", safe(failed.Error())}
		switch failed.Kind {
		case update.Busy:
			f.Code = "busy"
			return f, 4
		case update.Network:
			f.Code = "network"
			return f, 4
		case update.Denied:
			f.Code = "forbidden"
			return f, 5
		case update.Missing:
			f.Code = "not_found"
		case update.Corrupt:
			f.Code = "verification"
		}
		return f, 1
	}
	switch {
	case errors.Is(err, vault.ErrEmpty):
		return failure{"unlinked", vault.ErrEmpty.Error()}, 3
	case errors.Is(err, errUpdateBusy):
		return failure{"busy", errUpdateBusy.Error()}, 4
	case errors.Is(err, vault.ErrBusy):
		return failure{"busy", vault.ErrBusy.Error()}, 4
	case errors.Is(err, errShareSend):
		return failure{"forbidden", errShareSend.Error()}, 5
	case errors.Is(err, context.DeadlineExceeded):
		return failure{"timeout", "tiempo de espera agotado"}, 4
	case errors.Is(err, context.Canceled):
		return failure{"canceled", "operación cancelada"}, 130
	}
	code := model.Code(err)
	f := failure{code, model.FromCode(code).Error()}
	switch code {
	case "invalid_input":
		return f, 2
	case "unlinked":
		return f, 3
	case "offline", "syncing":
		return f, 4
	case "forbidden", "locked":
		return f, 5
	case "conflict", "send_unknown", "rejected":
		return f, 6
	default:
		return f, 1
	}
}

func (p output) fail(err error) int {
	f, exit := describe(err)
	if p.json {
		_ = p.writeJSON(envelope{Error: &f})
	} else {
		fmt.Fprintln(p.stderr, "whatscli · "+f.Message)
	}
	return exit
}
