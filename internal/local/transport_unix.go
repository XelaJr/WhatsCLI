//go:build unix

package local

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
)

var selfUID = os.Geteuid()

func sameUser(conn net.Conn, _ bool) bool {
	peer, ok := conn.(*net.UnixConn)
	if !ok {
		return false
	}
	raw, err := peer.SyscallConn()
	if err != nil {
		return false
	}
	ok = false
	err = raw.Control(func(fd uintptr) {
		uid, e := peerUID(int(fd))
		ok = e == nil && int(uid) == selfUID
	})
	return err == nil && ok
}

func validSocket(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm()&0077 != 0 || int(fi.Sys().(*syscall.Stat_t).Uid) != selfUID {
		return ErrSocket
	}
	return nil
}

// Listen requires that the caller owns the profile lock. A stale socket can
// then safely be removed. Never replace arbitrary files or symlinks.
func listen(path string) (net.Listener, error) {
	if len(path) >= 104 {
		return nil, ErrLongPath
	}
	if err := validSocket(path); err == nil {
		if err = os.Remove(path); err != nil {
			return nil, ErrSocket
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, ErrSocket
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, ErrSocket
	}
	if os.Chmod(path, 0600) != nil {
		ln.Close()
		return nil, ErrSocket
	}
	return ln, nil
}

func resolveEndpoint(path string) (string, error) {
	return path, nil
}

func dialEndpoint(ctx context.Context, path string) (net.Conn, error) {
	return dial(ctx, path)
}

func dial(ctx context.Context, path string) (net.Conn, error) {
	if validSocket(path) != nil {
		return nil, ErrSocket
	}
	return (&net.Dialer{}).DialContext(ctx, "unix", path)
}
