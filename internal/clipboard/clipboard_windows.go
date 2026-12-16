package clipboard

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const cfUnicodeText = 13

var (
	user32           = windows.NewLazySystemDLL("user32.dll")
	createWindow     = user32.NewProc("CreateWindowExW")
	destroyWindow    = user32.NewProc("DestroyWindow")
	openClipboard    = user32.NewProc("OpenClipboard")
	closeClipboard   = user32.NewProc("CloseClipboard")
	emptyClipboard   = user32.NewProc("EmptyClipboard")
	getClipboardData = user32.NewProc("GetClipboardData")
	setClipboardData = user32.NewProc("SetClipboardData")

	kernel32     = windows.NewLazySystemDLL("kernel32.dll")
	globalAlloc  = kernel32.NewProc("GlobalAlloc")
	globalFree   = kernel32.NewProc("GlobalFree")
	globalLock   = kernel32.NewProc("GlobalLock")
	globalUnlock = kernel32.NewProc("GlobalUnlock")
	globalSize   = kernel32.NewProc("GlobalSize")
	moveMemory   = kernel32.NewProc("RtlMoveMemory")
)

// Clipboard ownership is thread-affine. Use a message-only window for
// writes, including when a pseudoconsole has no visible console window.
func withClipboard(ctx context.Context, write bool, fn func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var hwnd uintptr
	if write {
		class, _ := windows.UTF16PtrFromString("STATIC")
		const hwndMessage = ^uintptr(2)
		hwnd, _, _ = createWindow.Call(0, uintptr(unsafe.Pointer(class)), 0, 0,
			0, 0, 0, 0, hwndMessage, 0, 0, 0)
		if hwnd == 0 {
			return ErrUnavailable
		}
		defer destroyWindow.Call(hwnd)
	}
	for i := 0; i < 10; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if ok, _, _ := openClipboard.Call(hwnd); ok != 0 {
			defer closeClipboard.Call()
			return fn()
		}
		// A clipboard manager can briefly own the lock after a copy.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	return ErrUnavailable
}

func (System) Read(ctx context.Context, limit int) (string, error) {
	var text string
	err := withClipboard(ctx, false, func() error {
		h, _, _ := getClipboardData.Call(cfUnicodeText)
		if h == 0 {
			return ErrNoText
		}
		size, _, _ := globalSize.Call(h)
		n := min(size/2, uintptr(limit+1))
		if n == 0 {
			return ErrNoText
		}
		p, _, _ := globalLock.Call(h)
		if p == 0 {
			return ErrUnavailable
		}
		defer globalUnlock.Call(h)
		// Bound the copy before decoding, even for unterminated input.
		buf := make([]uint16, n)
		moveMemory.Call(uintptr(unsafe.Pointer(&buf[0])), p, 2*n)
		end := slices.Index(buf, 0)
		if end < 0 {
			return ErrTooLarge
		}
		s := string(utf16.Decode(buf[:end]))
		if len(s) > limit {
			return ErrTooLarge
		}
		text = s
		return nil
	})
	return text, err
}

func (System) Write(ctx context.Context, text string) error {
	buf, err := windows.UTF16FromString(strings.ReplaceAll(text, "\n", "\r\n"))
	if err != nil {
		return ErrNoText
	}
	data := unsafe.Slice((*byte)(unsafe.Pointer(&buf[0])), len(buf)*2)
	return publish(ctx, clipFormat{cfUnicodeText, data})
}

type clipFormat struct {
	id   uintptr
	data []byte
}

// Allocate before emptying the clipboard. Only a successful SetClipboardData
// transfers ownership of the corresponding HGLOBAL to Windows.
func publish(ctx context.Context, formats ...clipFormat) error {
	handles := make([]uintptr, len(formats))
	defer func() {
		for _, h := range handles {
			if h != 0 {
				globalFree.Call(h)
			}
		}
	}()
	for i, f := range formats {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		const gmemMoveable, gmemZeroInit = 0x2, 0x40
		size := uintptr(len(f.data))
		h, _, _ := globalAlloc.Call(gmemMoveable|gmemZeroInit, size)
		if h == 0 {
			return ErrUnavailable
		}
		handles[i] = h
		p, _, _ := globalLock.Call(h)
		if p == 0 {
			return ErrUnavailable
		}
		moveMemory.Call(p, uintptr(unsafe.Pointer(&f.data[0])), size)
		globalUnlock.Call(h)
	}
	return withClipboard(ctx, true, func() error {
		if ok, _, _ := emptyClipboard.Call(); ok == 0 {
			return ErrUnavailable
		}
		err := ErrUnavailable
		for i, f := range formats {
			if result, _, _ := setClipboardData.Call(f.id, handles[i]); result != 0 {
				handles[i] = 0
				err = nil
			}
		}
		return err
	})
}
