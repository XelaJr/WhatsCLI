package local

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// Use the directory identity, not the spelling of a drive, short name or
// junction. Only a fixed-length digest appears in the named pipe namespace.
func pipeName(path string, user *windows.SID) (string, error) {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return "", ErrSocket
	}
	defer dir.Close()
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(windows.Handle(dir.Fd()), &info) != nil {
		return "", ErrSocket
	}
	id := fmt.Sprintf("%s:%08x:%08x%08x", user.String(), info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow)
	return fmt.Sprintf(`\\.\pipe\WhatsCLI-%x`, sha256.Sum256([]byte(id))), nil
}

func listen(path string) (net.Listener, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, ErrSocket
	}
	name, err := pipeName(path, user.User.Sid)
	if err != nil {
		return nil, err
	}
	// go-winio reserves the first instance and rejects remote clients.
	// An explicit DACL excludes other local users, including anonymous access.
	sid := user.User.Sid.String()
	ln, err := winio.ListenPipe(name, &winio.PipeConfig{
		SecurityDescriptor: "O:" + sid + "D:P(A;;GA;;;" + sid + ")",
		InputBufferSize:    64 << 10, OutputBufferSize: 64 << 10,
	})
	if err != nil {
		return nil, ErrSocket
	}
	return ln, nil
}

func dial(ctx context.Context, path string) (net.Conn, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, ErrSocket
	}
	name, err := pipeName(path, user.User.Sid)
	if err != nil {
		return nil, err
	}
	return winio.DialPipeContext(ctx, name)
}

// Check the process at the other end before sending even the hello request.
// The listener ACL alone would not authenticate a replacement server.
func sameUser(conn net.Conn, server bool) bool {
	file, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return false
	}
	getPID := windows.GetNamedPipeServerProcessId
	if server {
		getPID = windows.GetNamedPipeClientProcessId
	}
	var pid uint32
	if getPID(windows.Handle(file.Fd()), &pid) != nil || pid == 0 {
		return false
	}
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(proc)
	var token windows.Token
	if windows.OpenProcessToken(proc, windows.TOKEN_QUERY, &token) != nil {
		return false
	}
	defer token.Close()
	peer, err := token.GetTokenUser()
	if err != nil {
		return false
	}
	self, err := windows.GetCurrentProcessToken().GetTokenUser()
	return err == nil && peer.User.Sid.Equals(self.User.Sid)
}
