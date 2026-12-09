package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/compose"
)

func TestAuditComposeStateIsolation(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.yml")
	b := filepath.Join(dir, "b.yml")
	require.NotEqual(t, stateFilePath(a), stateFilePath(b))
	fdIsolate(t)
	writeClientState(t, a, compose.State{Services: map[string]string{"a": "vm-a"}})
	writeClientState(t, b, compose.State{Services: map[string]string{"b": "vm-b"}})
	require.NoError(t, removeClientState(a))
	state, _, err := loadState(b)
	require.NoError(t, err)
	require.Equal(t, "vm-b", state.Services["b"])
}
func TestAuditHealthPortRange(t *testing.T) {
	for _, s := range []string{"tcp:0", "tcp:99999", "http:-1:/"} {
		_, err := parseHealthCheck(s)
		require.Error(t, err)
	}
}
func TestAuditEnvFlagWins(t *testing.T) {
	p := filepath.Join(t.TempDir(), "env")
	require.NoError(t, os.WriteFile(p, []byte("A=file\nB=keep\n"), 0o600))
	env, err := buildEnv([]string{"A=flag", "A=last"}, p)
	require.NoError(t, err)
	require.Equal(t, []string{"A=last", "B=keep"}, env)
}
