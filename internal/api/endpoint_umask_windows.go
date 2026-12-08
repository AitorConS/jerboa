//go:build !unix

package api

import (
	"fmt"
	"slices"
	"unsafe"

	"golang.org/x/sys/windows"
)

func restrictUnixSocketUmask() func() {
	return func() {}
}

// restrictSocket gives the socket an ACL of its own: Windows has no file
// modes, and a socket would otherwise take the ACL of whatever directory it
// was created in, which outside the user's profile often lets every local
// user in. Connecting to an AF_UNIX socket needs write access to it.
func restrictSocket(path string) error { return RestrictToOwner(path, false) }

// RestrictToOwner replaces the ACL of path with one that admits only the
// current user, SYSTEM and the Administrators group, as a profile directory
// does, and inherits nothing from its parent. For a directory the entries
// are inherited by everything inside it, including what is there already;
// Windows rewrites that whole tree, so a directory that is closed already is
// left alone.
func RestrictToOwner(path string, dir bool) error {
	if dir {
		closed, err := OwnerOnly(path)
		if err != nil {
			return err
		}
		if closed {
			return nil
		}
	}
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return fmt.Errorf("restrict %s: current user: %w", path, err)
	}
	inherit := ""
	if dir {
		inherit = "OICI"
	}
	sddl := fmt.Sprintf("D:P(A;%[1]s;FA;;;%[2]s)(A;%[1]s;FA;;;SY)(A;%[1]s;FA;;;BA)", inherit, user.User.Sid.String())
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return fmt.Errorf("restrict %s: %w", path, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("restrict %s: %w", path, err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		return fmt.Errorf("restrict %s: %w", path, err)
	}
	return nil
}

// OwnerOnly reports whether the directory at path is closed as
// RestrictToOwner closes one: its DACL inherits nothing from its parent and
// admits only the current user, SYSTEM and Administrators, with entries that
// everything created inside it inherits.
func OwnerOnly(path string) (bool, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false, fmt.Errorf("access of %s: current user: %w", path, err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return false, fmt.Errorf("access of %s: %w", path, err)
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false, fmt.Errorf("access of %s: %w", path, err)
	}
	allowed := []*windows.SID{user.User.Sid, system, admins}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, fmt.Errorf("access of %s: %w", path, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		return false, fmt.Errorf("access of %s: %w", path, err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		return false, nil
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		// No DACL at all grants everyone everything.
		return false, nil //nolint:nilerr // an unreadable DACL is not a closed one
	}
	const inherit = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	owner := false
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return false, fmt.Errorf("access of %s: %w", path, err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&inherit != inherit {
			return false, nil
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart)) //nolint:gosec // the SID starts at SidStart
		if !slices.ContainsFunc(allowed, sid.Equals) {
			return false, nil
		}
		owner = owner || sid.Equals(user.User.Sid)
	}
	return owner, nil
}
