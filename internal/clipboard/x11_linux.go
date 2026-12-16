package clipboard

import (
	"bytes"
	"context"
	"io"
	"slices"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// If neither xclip nor xsel is installed, an unmapped window can still
// exchange text and images on X11 (including local XWayland). Only CLIPBOARD
// is used. PRIMARY belongs to the terminal's own mouse selection.
type xSelection struct {
	conn                                  *xgb.Conn
	win                                   xproto.Window
	clipboard, targets, utf8, plain, incr xproto.Atom
}

func openX11() (*xSelection, error) {
	// XGB otherwise writes connection diagnostics straight into the TUI.
	xgb.Logger.SetOutput(io.Discard)
	c, err := xgb.NewConn()
	if err != nil {
		return nil, ErrUnavailable
	}
	setup := xproto.Setup(c)
	win, err := xproto.NewWindowId(c)
	if err != nil || c.DefaultScreen < 0 || c.DefaultScreen >= len(setup.Roots) ||
		xproto.CreateWindowChecked(c, 0, win, setup.DefaultScreen(c).Root,
			0, 0, 1, 1, 0, xproto.WindowClassInputOnly, 0, 0, nil).Check() != nil {
		c.Close()
		return nil, ErrUnavailable
	}
	x := &xSelection{conn: c, win: win}
	for name, atom := range map[string]*xproto.Atom{
		"CLIPBOARD": &x.clipboard, "TARGETS": &x.targets, "UTF8_STRING": &x.utf8,
		"text/plain;charset=utf-8": &x.plain, "INCR": &x.incr,
	} {
		reply, err := xproto.InternAtom(c, false, uint16(len(name)), name).Reply()
		if err != nil || reply == nil {
			c.Close()
			return nil, ErrUnavailable
		}
		*atom = reply.Atom
	}
	return x, nil
}

func (x *xSelection) imageTypes() ([]xproto.Atom, error) {
	atoms := make([]xproto.Atom, 0, len(imageTypes))
	for _, mime := range imageTypes {
		reply, err := xproto.InternAtom(x.conn, false, uint16(len(mime)), mime).Reply()
		if err != nil || reply == nil {
			return nil, ErrUnavailable
		}
		atoms = append(atoms, reply.Atom)
	}
	return atoms, nil
}

func readImageX11(ctx context.Context, limit int) ([]byte, error) {
	x, err := openX11()
	if err != nil {
		return nil, err
	}
	defer x.conn.Close()
	targets, err := x.imageTypes()
	if err != nil {
		return nil, err
	}
	// Some owners reply to any requested MIME type with their one
	// available format. Negotiate first, before an expensive INCR transfer.
	offered, _, err := x.read(ctx, 64<<10, []xproto.Atom{x.targets}, ErrNoImage)
	if err != nil {
		return nil, err
	}
	for _, target := range targets {
		for i := 0; i+4 <= len(offered); i += 4 {
			if xproto.Atom(xgb.Get32(offered[i:])) == target {
				data, _, err := x.read(ctx, limit, []xproto.Atom{target}, ErrNoImage)
				return data, err
			}
		}
	}
	return nil, ErrNoImage
}

func readX11(ctx context.Context, limit int) (string, error) {
	x, err := openX11()
	if err != nil {
		return "", err
	}
	defer x.conn.Close()
	data, target, err := x.read(ctx, limit, []xproto.Atom{x.utf8, x.plain, xproto.AtomString}, ErrNoText)
	if err != nil {
		return "", err
	}
	if target == xproto.AtomString {
		// ICCCM STRING is Latin-1, not UTF-8.
		runes := make([]rune, len(data))
		for i, b := range data {
			runes[i] = rune(b)
		}
		s := string(runes)
		if len(s) > limit {
			return "", ErrTooLarge
		}
		return s, nil
	}
	return string(data), nil
}

func (x *xSelection) read(ctx context.Context, limit int, targets []xproto.Atom, missing error) ([]byte, xproto.Atom, error) {
	stop := context.AfterFunc(ctx, x.conn.Close)
	defer stop()
	for _, target := range targets {
		xproto.ConvertSelection(x.conn, x.win, x.clipboard, target, x.clipboard, xproto.TimeCurrentTime)
		ev, xerr := x.conn.WaitForEvent()
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		notify, ok := ev.(xproto.SelectionNotifyEvent)
		if xerr != nil || !ok || notify.Requestor != x.win || notify.Selection != x.clipboard || notify.Target != target {
			return nil, 0, ErrUnavailable
		}
		if notify.Property == x.clipboard {
			data, err := x.readProperty(ctx, target, limit, missing)
			return data, target, err
		}
	}
	return nil, 0, missing
}

// Some owners (notably xsel) use ICCCM incremental transfers even below
// the message limit. Deleting the property signals readiness for the next
// chunk, so subscribe before the first deletion. Never trust a size hint.
func (x *xSelection) readProperty(ctx context.Context, target xproto.Atom, limit int, missing error) ([]byte, error) {
	var data []byte
	incremental := false
	for {
		if incremental {
			ev, err := x.conn.WaitForEvent()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil || ev == nil {
				return nil, ErrUnavailable
			}
			if p, ok := ev.(xproto.PropertyNotifyEvent); !ok || p.Window != x.win || p.Atom != x.clipboard || p.State != xproto.PropertyNewValue {
				continue
			}
		}
		remaining := limit - len(data)
		reply, err := xproto.GetProperty(x.conn, incremental, x.win, x.clipboard,
			xproto.GetPropertyTypeAny, 0, uint32((remaining+3)/4)).Reply()
		if err != nil || reply == nil {
			return nil, ErrUnavailable
		}
		if !incremental && reply.Type == x.incr {
			incremental = true
			xproto.ChangeWindowAttributes(x.conn, x.win, xproto.CwEventMask, []uint32{xproto.EventMaskPropertyChange})
			xproto.DeleteProperty(x.conn, x.win, x.clipboard)
			continue
		}
		if reply.BytesAfter != 0 || len(reply.Value) > remaining {
			return nil, ErrTooLarge
		}
		if target == x.targets {
			if reply.Format != 32 || reply.Type != xproto.AtomAtom {
				return nil, missing
			}
		} else if reply.Format != 8 || reply.Type != target {
			return nil, missing
		}
		if !incremental {
			return reply.Value, nil
		}
		if len(reply.Value) == 0 {
			return data, nil
		}
		data = append(data, reply.Value...)
	}
}

func writeX11(ctx, session context.Context, text string) error {
	x, err := openX11()
	if err != nil {
		return err
	}
	return x.own(ctx, session, []byte(text), []xproto.Atom{x.utf8, x.plain})
}

func writeImageX11(ctx, session context.Context, png []byte) error {
	x, err := openX11()
	if err != nil {
		return err
	}
	targets, err := x.imageTypes()
	if err != nil {
		x.conn.Close()
		return err
	}
	return x.own(ctx, session, bytes.Clone(png), targets[:1])
}

func (x *xSelection) own(ctx, session context.Context, data []byte, formats []xproto.Atom) error {
	if ctx.Err() != nil || session.Err() != nil {
		x.conn.Close()
		return context.Canceled
	}
	xproto.SetSelectionOwner(x.conn, x.win, x.clipboard, xproto.TimeCurrentTime)
	owner, err := xproto.GetSelectionOwner(x.conn, x.clipboard).Reply()
	if err != nil || owner == nil || owner.Owner != x.win {
		x.conn.Close()
		return ErrUnavailable
	}
	// The X server keeps the owner's window ID, not the data. Release the
	// exact copied bytes as soon as another owner takes over or the UI exits.
	go x.serve(session, data, formats)
	return nil
}

func (x *xSelection) serve(session context.Context, data []byte, formats []xproto.Atom) {
	defer x.conn.Close()
	stop := context.AfterFunc(session, x.conn.Close)
	defer stop()
	targets := make([]byte, 4*(1+len(formats)))
	xgb.Put32(targets, uint32(x.targets))
	for i, format := range formats {
		xgb.Put32(targets[4*(i+1):], uint32(format))
	}
	// Large images use ICCCM INCR. Advance on each requestor's deletion,
	// so a slow reader never blocks another paste or a new selection owner.
	type transfer struct {
		property, target xproto.Atom
		remaining        []byte
	}
	chunk := max(1, min(192<<10, int(xproto.Setup(x.conn).MaximumRequestLength)*4-24))
	pending := make(map[xproto.Window]transfer)
	for {
		ev, err := x.conn.WaitForEvent()
		if err != nil { // a requestor may have closed its window
			continue
		}
		switch e := ev.(type) {
		case nil, xproto.SelectionClearEvent:
			return
		case xproto.DestroyNotifyEvent:
			delete(pending, e.Window)
		case xproto.PropertyNotifyEvent:
			t, ok := pending[e.Window]
			if !ok || e.State != xproto.PropertyDelete || e.Atom != t.property {
				continue
			}
			n := min(len(t.remaining), chunk)
			xproto.ChangeProperty(x.conn, xproto.PropModeReplace, e.Window, t.property, t.target, 8, uint32(n), t.remaining[:n])
			if n == 0 { // zero-length final chunk ends the transfer
				delete(pending, e.Window)
				xproto.ChangeWindowAttributes(x.conn, e.Window, xproto.CwEventMask, []uint32{0})
			} else {
				t.remaining = t.remaining[n:]
				pending[e.Window] = t
			}
		case xproto.SelectionRequestEvent:
			if e.Selection != x.clipboard || e.Owner != x.win {
				continue
			}
			p := e.Property
			if p == xproto.AtomNone {
				p = e.Target
			}
			response := xproto.SelectionNotifyEvent{
				Requestor: e.Requestor, Selection: e.Selection, Target: e.Target, Time: e.Time,
			}
			switch {
			case e.Target == x.targets:
				if xproto.ChangePropertyChecked(x.conn, xproto.PropModeReplace, e.Requestor, p, xproto.AtomAtom, 32, uint32(len(targets)/4), targets).Check() == nil {
					response.Property = p
				}
			case slices.Contains(formats, e.Target):
				if len(data) <= chunk {
					if xproto.ChangePropertyChecked(x.conn, xproto.PropModeReplace, e.Requestor, p, e.Target, 8, uint32(len(data)), data).Check() == nil {
						response.Property = p
					}
				} else if len(pending) < 16 {
					// Limit unacknowledged transfers. All requestors share
					// the same immutable slice, even for a full screenshot.
					mask := uint32(xproto.EventMaskPropertyChange | xproto.EventMaskStructureNotify)
					xproto.ChangeWindowAttributes(x.conn, e.Requestor, xproto.CwEventMask, []uint32{mask})
					var size [4]byte
					xgb.Put32(size[:], uint32(len(data)))
					if xproto.ChangePropertyChecked(x.conn, xproto.PropModeReplace, e.Requestor, p, x.incr, 32, 1, size[:]).Check() == nil {
						pending[e.Requestor] = transfer{p, e.Target, data}
						response.Property = p
					}
				}
			}
			xproto.SendEvent(x.conn, false, e.Requestor, 0, string(response.Bytes()))
		}
	}
}
