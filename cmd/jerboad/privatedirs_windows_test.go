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

	"github.com/AitorConS/jerboa/internal/api"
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

// openToUsers gives dir a DACL that admits Users and the owner, as a
// directory outside the profile often does, and returns a file written in it
// afterwards, which inherits that access.
func openToUsers(t *testing.T, dir string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	open, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;BU)(A;OICI;FA;;;" + user.User.Sid.String() + ")")
	require.NoError(t, err)
	openDACL, _, err := open.DACL()
	require.NoError(t, err)
	require.NoError(t, windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, openDACL, nil))
	held := filepath.Join(dir, "artifact")
	require.NoError(t, os.WriteFile(held, []byte("x"), 0o600))
	for _, p := range []string{dir, held} {
		require.True(t, admitsUsers(t, p), "the setup must open %s to Users", p)
	}
	return held
}

func admitsUsers(t *testing.T, path string) bool {
	t.Helper()
	users, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	require.NoError(t, err)
	return slices.ContainsFunc(grantees(t, path), users.Equals)
}

// requireOwnerOnly fails unless path admits its owner and nobody but the
// owner, SYSTEM and Administrators.
func requireOwnerOnly(t *testing.T, path string) {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	require.NoError(t, err)
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	require.NoError(t, err)
	allowed := []*windows.SID{user.User.Sid, system, admins}
	sids := grantees(t, path)
	require.True(t, slices.ContainsFunc(sids, user.User.Sid.Equals), "%s does not admit its owner", path)
	for _, sid := range sids {
		require.True(t, slices.ContainsFunc(allowed, sid.Equals), "%s still admits %s", path, sid)
	}
}

// A store directory under ~/.jerboa that Users could reach is closed, and
// so is what it already holds: those files are jerboa's. A directory that
// does not exist yet is created closed.
func TestRestrictDataDirsClosesJerboaHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), ".jerboa")
	dir := filepath.Join(home, "snapshots")
	held := openToUsers(t, dir)
	missing := filepath.Join(t.TempDir(), "not-yet", "vm-disks")

	require.NoError(t, restrictDataDirs(home, dir, "", missing))

	for _, p := range []string{dir, held, missing} {
		requireOwnerOnly(t, p)
	}
}

// A directory given by flag outside ~/.jerboa that already holds files and
// is open to others is refused, and neither it nor its files change: they
// may not be jerboa's.
func TestRestrictDataDirsRefusesAForeignDirectoryWithFiles(t *testing.T) {
	home := filepath.Join(t.TempDir(), ".jerboa")
	dir := filepath.Join(t.TempDir(), "data")
	held := openToUsers(t, dir)

	err := restrictDataDirs(home, dir)
	require.ErrorContains(t, err, "already holds files")

	require.True(t, admitsUsers(t, dir), "the refused directory was changed")
	require.True(t, admitsUsers(t, held), "a file in the refused directory was changed")
}

// An empty directory given by flag outside ~/.jerboa is closed.
func TestRestrictDataDirsClosesAnEmptyForeignDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "images")
	held := openToUsers(t, dir)
	require.NoError(t, os.Remove(held))

	require.NoError(t, restrictDataDirs(filepath.Join(t.TempDir(), ".jerboa"), dir))

	requireOwnerOnly(t, dir)
}

// A directory closed already is accepted wherever it is and whatever it
// holds, so a store outside ~/.jerboa that jerboad closed while it was empty
// keeps working on the next start, without its tree being rewritten.
func TestRestrictDataDirsAcceptsAClosedDirectory(t *testing.T) {
	home := filepath.Join(t.TempDir(), ".jerboa")
	dir := filepath.Join(t.TempDir(), "images")
	require.NoError(t, restrictDataDirs(home, dir))
	closed, err := api.OwnerOnly(dir)
	require.NoError(t, err)
	require.True(t, closed, "a directory jerboad closed must read as closed")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "disk"), []byte("x"), 0o600))

	require.NoError(t, restrictDataDirs(home, dir), "a closed store with files must be accepted")
	requireOwnerOnly(t, filepath.Join(dir, "disk"))
}

// A directory open to others does not read as closed, nor does one that is
// closed but whose new files would not inherit that.
func TestOwnerOnlyNeedsAProtectedInheritedDACL(t *testing.T) {
	open := filepath.Join(t.TempDir(), "open")
	openToUsers(t, open)
	closed, err := api.OwnerOnly(open)
	require.NoError(t, err)
	require.False(t, closed)

	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	noInherit := t.TempDir()
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")")
	require.NoError(t, err)
	dacl, _, err := sd.DACL()
	require.NoError(t, err)
	require.NoError(t, windows.SetNamedSecurityInfo(noInherit, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil))
	closed, err = api.OwnerOnly(noInherit)
	require.NoError(t, err)
	require.False(t, closed)
}
