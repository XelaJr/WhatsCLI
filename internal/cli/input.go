package cli

import (
	"context"
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// A writer can keep a pipe open forever. Poll only while waiting for input,
// including partial reads, so --timeout and Ctrl+C still cancel the command.
// File.Read alone cannot honor SetReadDeadline on every inherited descriptor.
func readBounded(ctx context.Context, in io.Reader, limit int) ([]byte, error) {
	f, ok := in.(*os.File)
	if !ok {
		return io.ReadAll(io.LimitReader(in, int64(limit)))
	}
	data := make([]byte, limit)
	fd := int(f.Fd())
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	used := 0
	for used < limit {
		if err := ctx.Err(); err != nil {
			return data[:used], err
		}
		wait := 150
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return data[:used], context.DeadlineExceeded
			}
			wait = min(wait, int(remaining.Milliseconds())+1)
		}
		n, err := unix.Poll(poll, wait)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return data[:used], err
		}
		if n == 0 {
			continue
		}
		n, err = unix.Read(fd, data[used:])
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if err != nil {
			return data[:used], err
		}
		if n == 0 {
			break
		}
		used += n
	}
	return data[:used], nil
}
