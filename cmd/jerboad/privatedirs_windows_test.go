//go:build windows

package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// grantees lists the SIDs the DACL of path grants anything to.
func grantees(t *testing.T, path string) []*windows.SID {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	require.NoError(t, err)
	dacl, _, err := sd.DACL()
	require.NoError(t, err)
	var sids []*windows.SID
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		require.NoError(t, windows.GetAce(dacl, i, &ace))
		sids = append(sids, (*windows.SID)(unsafe.Pointer(&ace.SidStart)))
	}
	return sids
}

// A store directory given by flag, which Users could reach through what its
// parent grants, is closed to everyone but the user, SYSTEM and
// Administrators, and so is what it already holds.
func TestRestrictDataDirsClosesADirectoryOthersCouldReach(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "snaps")
	require.NoError(t, os.Mkdir(dir, 0o700))
	users, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	require.NoError(t, err)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	open, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;BU)(A;OICI;FA;;;" + user.User.Sid.String() + ")")
	require.NoError(t, err)
	openDACL, _, err := open.DACL()
	require.NoError(t, err)
	require.NoError(t, windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, openDACL, nil))
	// Written while the directory was open: it inherits Users' access.
	held := filepath.Join(dir, "artifact")
	require.NoError(t, os.WriteFile(held, []byte("x"), 0o600))
	for _, p := range []string{dir, held} {
		require.True(t, slices.ContainsFunc(grantees(t, p), users.Equals), "the setup must open %s to Users", p)
	}

	missing := filepath.Join(t.TempDir(), "not-yet", "vm-disks")
	require.NoError(t, restrictDataDirs(dir, "", missing))

	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	require.NoError(t, err)
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	require.NoError(t, err)
	allowed := []*windows.SID{user.User.Sid, system, admins}
	for _, p := range []string{dir, held, missing} {
		sids := grantees(t, p)
		require.True(t, slices.ContainsFunc(sids, user.User.Sid.Equals), "%s does not admit its owner", p)
		for _, sid := range sids {
			require.True(t, slices.ContainsFunc(allowed, sid.Equals), "%s still admits %s", p, sid)
		}
	}
}
