package wa

import (
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/model"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// The transport can introduce a participant by LID long before its phone
// number is shared with this device. Never infer a phone number from a LID.
type directory struct {
	lids  wastore.LIDStore
	mu    sync.RWMutex
	names map[types.JID]label
}

type label struct {
	name     string
	priority int
}

func digits(s string) bool {
	if len(s) == 0 || len(s) > 20 {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isChat(j types.JID) bool {
	if j.Device != 0 || j.RawAgent != 0 || j.Integrator != 0 {
		return false
	}
	switch j.Server {
	case types.DefaultUserServer, types.HiddenUserServer:
		return digits(j.User) && j.User[0] != '0'
	case types.GroupServer:
		a, b, compound := strings.Cut(j.User, "-")
		return digits(a) && (!compound || digits(b))
	}
	return false
}

func parseAddress(s string) types.JID {
	// ParseJID alone accepts missing user parts, extra '@' signs and
	// truncating numeric conversions. Require an exact round trip.
	if len(s) == 0 || len(s) > 64 {
		return types.EmptyJID
	}
	// Fast zero-allocation path for canonical chat JIDs without device/agent parts.
	if at := strings.IndexByte(s, '@'); at > 0 && at+1 < len(s) {
		user, server := s[:at], s[at+1:]
		switch server {
		case types.DefaultUserServer, types.HiddenUserServer:
			if digits(user) {
				return types.JID{User: user, Server: server}
			}
		case types.GroupServer:
			a, b, compound := strings.Cut(user, "-")
			if digits(a) && (!compound || digits(b)) {
				return types.JID{User: user, Server: server}
			}
		}
	}
	j, err := types.ParseJID(s)
	if err != nil || j.String() != s {
		return types.EmptyJID
	}
	return j
}

func normalized(j types.JID) types.JID {
	j = j.ToNonAD()
	switch j.Server {
	case types.HostedLIDServer:
		j.Server = types.HiddenUserServer
	case types.LegacyUserServer, types.HostedServer:
		j.Server = types.DefaultUserServer
	}
	if !isChat(j) {
		return types.EmptyJID
	}
	return j
}

// resolve both canonicalizes the input and asks the index to merge any
// provisional LID rows. Only transport-supplied aliases are accepted.
func (c *Client) resolve(b *model.Batch, j, alt types.JID) types.JID {
	j = normalized(j)
	if j.IsEmpty() || j.Server == types.GroupServer {
		return j
	}
	alt = normalized(alt)
	var lid, phone types.JID
	switch {
	case j.Server == types.HiddenUserServer:
		lid = j
		if alt.Server == types.DefaultUserServer {
			phone = alt
		} else {
			if len(b.Aliases) > 0 {
				if known := b.Aliases[lid.String()]; known != "" {
					return parseAddress(known)
				}
			}
			if c.book.lids != nil {
				phone, _ = c.book.lids.GetPNForLID(c.ctx, lid)
			}
		}
	case alt.Server == types.HiddenUserServer:
		lid, phone = alt, j
	default:
		return j
	}
	if phone.Server != types.DefaultUserServer || !isChat(phone) {
		return j
	}
	if b.Aliases == nil {
		b.Aliases = make(map[string]string)
	}
	source, destination := lid.String(), phone.String()
	if old := b.Aliases[source]; old != "" && old != destination {
		// The store rejects conflicting aliases across batches. Handle
		// collisions here too, before a map assignment can conceal them.
		c.fail("WhatsApp ha indicado dos números para un mismo contacto. Comprueba la cuenta en el móvil.")
		c.cancel()
		return types.EmptyJID
	}
	b.Aliases[source] = destination
	return phone
}

func (d *directory) remember(j types.JID, l label) bool {
	if l.name == "" || j.IsEmpty() || j.Server == types.GroupServer {
		return false
	}
	d.mu.Lock()
	changed := d.rememberLocked(j, l)
	d.mu.Unlock()
	return changed
}

func (d *directory) rememberLocked(j types.JID, l label) bool {
	if l.name == "" || j.IsEmpty() || j.Server == types.GroupServer {
		return false
	}
	if d.names == nil {
		d.names = make(map[types.JID]label)
	}
	if old, ok := d.names[j]; ok && (old.priority > l.priority || (old.priority == l.priority && old.name == l.name)) {
		return false
	}
	d.names[j] = l
	return true
}

func (d *directory) rememberAll(contacts map[types.JID]types.ContactInfo) {
	if len(contacts) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.names == nil {
		d.names = make(map[types.JID]label, len(contacts))
	}
	for j, contact := range contacts {
		name := first(contact.FullName, contact.FirstName)
		l := label{name, 3}
		if name == "" {
			l = label{first(contact.BusinessName, contact.PushName), 1}
		}
		d.rememberLocked(normalized(j), l)
	}
}

func (d *directory) lookup(j types.JID) label {
	d.mu.RLock()
	known := d.names[j]
	d.mu.RUnlock()
	return known
}

func (d *directory) name(j types.JID, fallback string) label {
	return nameFromKnown(j, d.lookup(j), fallback)
}

func nameFromKnown(j types.JID, known label, fallback string) label {
	if known.priority >= 3 {
		return known
	}
	if fallback = first(fallback); fallback != "" {
		return label{fallback, 1}
	}
	if known.name != "" {
		return known
	}
	if j.Server == types.DefaultUserServer {
		return label{"+" + j.User, 0}
	}
	return label{j.String(), 0}
}

func groupChat(id types.JID, name *types.GroupName, timer *types.GroupEphemeral, at time.Time) model.Chat {
	chat := model.Chat{ID: id.String(), Group: true}
	if name != nil {
		chat.Name = first(name.Name)
		if chat.Name != "" {
			chat.NamePriority = 2
		}
	}
	if timer != nil {
		chat.Expiration = new(timer.DisappearingTimer)
		chat.TimerVersion = at.Unix()
	}
	return chat
}

func first(names ...string) string {
	for _, raw := range names {
		if s := strings.TrimSpace(raw); s != "" && s != "-" {
			return clipped(s, 512)
		}
	}
	return ""
}

func clipped(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes - len("…")
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "…"
}
