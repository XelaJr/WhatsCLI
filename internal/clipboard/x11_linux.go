package clipboard

import (
	"context"
	"io"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// If neither xclip nor xsel is installed, an unmapped window can still
// exchange plain text on X11 (including local XWayland). Only CLIPBOARD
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

func readX11(ctx context.Context, limit int) (string, error) {
	x, err := openX11()
	if err != nil {
		return "", err
	}
	defer x.conn.Close()
	stop := context.AfterFunc(ctx, x.conn.Close)
	defer stop()
	for _, target := range []xproto.Atom{x.utf8, x.plain, xproto.AtomString} {
		xproto.ConvertSelection(x.conn, x.win, x.clipboard, target, x.clipboard, xproto.TimeCurrentTime)
		ev, xerr := x.conn.WaitForEvent()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		notify, ok := ev.(xproto.SelectionNotifyEvent)
		if xerr != nil || !ok || notify.Requestor != x.win || notify.Selection != x.clipboard || notify.Target != target {
			return "", ErrUnavailable
		}
		if notify.Property != x.clipboard {
			continue
		}
		data, err := x.readProperty(ctx, target, limit)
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
	return "", ErrNoText
}

// Some owners (notably xsel) use ICCCM incremental transfers even below
// the message limit. Deleting the property signals readiness for the next
// chunk, so subscribe before the first deletion. Never trust a size hint.
func (x *xSelection) readProperty(ctx context.Context, target xproto.Atom, limit int) ([]byte, error) {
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
		if reply.Format != 8 || reply.Type != target {
			return nil, ErrNoText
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
	go x.serve(session, []byte(text))
	return nil
}

func (x *xSelection) serve(session context.Context, text []byte) {
	defer x.conn.Close()
	stop := context.AfterFunc(session, x.conn.Close)
	defer stop()
	targets := make([]byte, 12)
	xgb.Put32(targets, uint32(x.targets))
	xgb.Put32(targets[4:], uint32(x.utf8))
	xgb.Put32(targets[8:], uint32(x.plain))
	for {
		ev, err := x.conn.WaitForEvent()
		if err != nil { // a requestor may have closed its window
			continue
		}
		switch e := ev.(type) {
		case nil, xproto.SelectionClearEvent:
			return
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
			switch e.Target {
			case x.targets:
				if xproto.ChangePropertyChecked(x.conn, xproto.PropModeReplace, e.Requestor, p, xproto.AtomAtom, 32, 3, targets).Check() == nil {
					response.Property = p
				}
			case x.utf8, x.plain:
				if x.putText(e.Requestor, p, e.Target, text) {
					response.Property = p
				}
			}
			xproto.SendEvent(x.conn, false, e.Requestor, 0, string(response.Bytes()))
		}
	}
}

func (x *xSelection) putText(win xproto.Window, p, target xproto.Atom, text []byte) bool {
	mode := byte(xproto.PropModeReplace)
	for len(text) > 0 {
		n := min(64<<10, len(text))
		if xproto.ChangePropertyChecked(x.conn, mode, win, p, target, 8, uint32(n), text[:n]).Check() != nil {
			return false
		}
		mode, text = xproto.PropModeAppend, text[n:]
	}
	return true
}
