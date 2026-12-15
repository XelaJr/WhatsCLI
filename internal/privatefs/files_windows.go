// Package privatefs checks the operating system's access controls on profile data.
package privatefs

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Profile data must stay local. In particular, never turn a supplied path
// into an SMB connection or allow an NT device path or alternate data stream.
func Local(path string) bool {
	volume := filepath.VolumeName(path)
	if len(volume) != 2 || volume[1] != ':' || !filepath.IsAbs(path) || strings.Contains(path[2:], ":") {
		return false
	}
	root, err := windows.UTF16PtrFromString(volume + "\\")
	return err == nil && windows.GetDriveType(root) == windows.DRIVE_FIXED
}

type processIdentity struct {
	user     *windows.Tokenuser
	sid      *windows.SID
	sidStr   string
	elevated bool
	err      error
}

var (
	procIDOnce sync.Once
	procID     processIdentity
)

func currentProcessIdentity() (*processIdentity, error) {
	procIDOnce.Do(func() {
		token := windows.GetCurrentProcessToken()
		user, err := token.GetTokenUser()
		if err != nil {
			procID.err = err
			return
		}
		procID.user = user
		procID.sid = user.User.Sid
		procID.sidStr = user.User.Sid.String()
		procID.elevated = token.IsElevated()
	})
	if procID.err != nil {
		return nil, procID.err
	}
	return &procID, nil
}

func mkdir(dir string) error {
	if !Local(dir) {
		return os.ErrPermission
	}
	id, err := currentProcessIdentity()
	if err != nil {
		return err
	}
	// Protect the DACL at creation, before writing any data. Both files and
	// subdirectories (including SQLCipher's WAL and SHM) inherit these ACEs.
	sd, err := windows.SecurityDescriptorFromString("O:" + id.sidStr + "D:P(A;OICI;FA;;;" + id.sidStr + ")(A;OICI;FA;;;SY)")
	if err != nil {
		return err
	}
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	return windows.CreateDirectory(name, &sa)
}

func MkdirAll(dir string) error {
	if !Local(dir) {
		return os.ErrPermission
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	err := mkdir(dir)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		// Directory checks the existing ACL. Never change it on the user's behalf.
		return nil
	}
	return err
}

func TempDir() (string, error) {
	dir := filepath.Join(os.TempDir(), "whatscli-demo-"+rand.Text())
	if err := mkdir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

func Directory(path string, fi os.FileInfo) bool {
	return fi.IsDir() && checkPath(path, true)
}

func File(path string, fi os.FileInfo) bool {
	return fi.Mode().IsRegular() && checkPath(path, false)
}

func OpenFile(f *os.File, fi os.FileInfo) bool {
	if !fi.Mode().IsRegular() {
		return false
	}
	raw, err := f.SyscallConn()
	if err != nil {
		return false
	}
	var ok bool
	err = raw.Control(func(fd uintptr) { ok = checkHandle(windows.Handle(fd), false) })
	return err == nil && ok
}

func checkPath(path string, dir bool) bool {
	if !Local(path) {
		return false
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(name, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	return checkHandle(h, dir)
}

func checkHandle(h windows.Handle, dir bool) bool {
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != dir || (!dir && info.NumberOfLinks != 1) {
		return false
	}
	if dir {
		var flags uint32
		if windows.GetVolumeInformationByHandle(h, nil, 0, nil, nil, &flags, nil, 0) != nil ||
			flags&windows.FILE_PERSISTENT_ACLS == 0 {
			return false
		}
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	id, err := currentProcessIdentity()
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	// Elevated Windows processes assign BUILTIN\Administrators as the default
	// owner of newly created files (SQLCipher, temp files) even inside a
	// user-owned directory with a protected user-only DACL.
	if err != nil || owner == nil || (!owner.Equals(id.sid) && !(id.elevated && owner.IsWellKnown(windows.WinBuiltinAdministratorsSid))) {
		return false
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return false
	}
	// Check inherited and inherit-only grants as well. A directory must
	// pass a private grant on to new files, not just restrict itself.
	var userAccess, childAccess bool
	for i := uint16(0); i < dacl.AceCount; i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(dacl, uint32(i), &ace) != nil {
			return false
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			if sid.Equals(id.sid) {
				userAccess = userAccess || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE == 0
				childAccess = childAccess || ace.Header.AceFlags&windows.OBJECT_INHERIT_ACE != 0
			} else if !sid.IsWellKnown(windows.WinLocalSystemSid) && !sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
				return false
			}
		default:
			return false
		}
	}
	return userAccess && (!dir || childAccess)
}
