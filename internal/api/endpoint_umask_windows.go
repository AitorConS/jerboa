//go:build !unix

package api

import (
	"fmt"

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
// are inherited by everything inside it, including what is there already.
func RestrictToOwner(path string, dir bool) error {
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
