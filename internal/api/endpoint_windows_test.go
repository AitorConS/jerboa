package api

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func aclOf(t *testing.T, path string) string {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	require.NoError(t, err)
	return sd.String()
}

// aceSIDs lists who the DACL of path grants anything to. It compares SIDs,
// not the SDDL text, which names some accounts by alias (LA for the built-in
// Administrator).
func aceSIDs(t *testing.T, path string) []*windows.SID {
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

// requireOwnerOnly checks that path admits the current user, SYSTEM and
// Administrators, and nobody else: not Users, not Everyone, not
// Authenticated Users.
func requireOwnerOnly(t *testing.T, path string) {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	allowed := []*windows.SID{user.User.Sid}
	for _, known := range []windows.WELL_KNOWN_SID_TYPE{windows.WinLocalSystemSid, windows.WinBuiltinAdministratorsSid} {
		sid, err := windows.CreateWellKnownSid(known)
		require.NoError(t, err)
		allowed = append(allowed, sid)
	}
	sids := aceSIDs(t, path)
	require.True(t, slices.ContainsFunc(sids, user.User.Sid.Equals), "%s does not admit its owner: %s", path, aclOf(t, path))
	for _, sid := range sids {
		require.True(t, slices.ContainsFunc(allowed, sid.Equals), "%s admits %s: %s", path, sid, aclOf(t, path))
	}
}

func TestRestrictToOwnerClosesADirectoryAndWhatItHolds(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".jerboa")
	require.NoError(t, os.Mkdir(dir, 0o700))
	// A file written before the directory was closed, as daemon.json can be.
	before := filepath.Join(dir, "daemon.json")
	require.NoError(t, os.WriteFile(before, []byte("{}"), 0o600))

	require.NoError(t, RestrictToOwner(dir, true))
	require.True(t, strings.HasPrefix(aclOf(t, dir), "D:P"), "the directory must not inherit from its parent")
	requireOwnerOnly(t, dir)
	requireOwnerOnly(t, before)

	after := filepath.Join(dir, "images")
	require.NoError(t, os.Mkdir(after, 0o700))
	requireOwnerOnly(t, after)
}

func TestListenGivesTheSocketItsOwnACL(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "jerboad.sock")
	l, err := Listen("unix://" + sock)
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	require.True(t, strings.HasPrefix(aclOf(t, sock), "D:P"))
	requireOwnerOnly(t, sock)
}
