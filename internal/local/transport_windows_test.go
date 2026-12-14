package local

import (
	"os"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func checkEndpoint(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("Windows must not create filesystem sockets", err)
	}
	if other, err := listen(path); err != ErrSocket {
		if other != nil {
			other.Close()
		}
		t.Fatal("a second listener could claim the same pipe", err)
	}
	conn, err := dial(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	h := windows.Handle(conn.(interface{ Fd() uintptr }).Fd())
	sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount != 1 {
		t.Fatal("expected a single private grant", err)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || windows.GetAce(acl, 0, &ace) != nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE ||
		!(*windows.SID)(unsafe.Pointer(&ace.SidStart)).Equals(me.User.Sid) {
		t.Fatal("pipe must be restricted to the current user")
	}
}
