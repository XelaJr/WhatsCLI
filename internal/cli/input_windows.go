package cli

import (
	"context"
	"io"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

const consoleInput = "CONIN$"
const passwordFDHelp = "Leer la frase de un HANDLE privado heredado (decimal)"

// PowerShell and other parents can supply synchronous handles without
// deadline support. Cancel pending reads without closing stdin. Retry if
// cancellation raced the interval between two partial reads. Join the
// callback before restoring console mode or releasing the handle.
func interruptRead(ctx context.Context, f *os.File) func() {
	h := windows.Handle(f.Fd())
	done, stopped := make(chan struct{}), make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(stopped)
		for {
			_ = windows.CancelIoEx(h, nil)
			select {
			case <-done:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	})
	return func() {
		close(done)
		if !stop() {
			<-stopped
		}
	}
}

func readBounded(ctx context.Context, in io.Reader, limit int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f, ok := in.(*os.File); ok {
		stop := interruptRead(ctx, f)
		defer stop()
	}
	data := make([]byte, limit)
	n, err := io.ReadFull(in, data)
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if err == io.EOF || err == io.ErrUnexpectedEOF {
		err = nil
	}
	return data[:n], err
}

func secretReader(ctx context.Context, f *os.File) (func() (byte, error), func()) {
	return func() (byte, error) {
		var b [1]byte
		_, err := io.ReadFull(f, b[:])
		return b[0], err
	}, interruptRead(ctx, f)
}
