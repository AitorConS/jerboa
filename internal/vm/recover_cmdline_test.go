//go:build linux

package vm

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func cmdline(args ...string) []byte { return []byte(strings.Join(args, "\x00") + "\x00") }

// A Spark supervisor that outlived the daemon is recognized by the API
// socket named after its VM, and only by that argument.
func TestCmdlineOwnsVM(t *testing.T) {
	const fc = "/run/jerboa/fc-abc123.sock"
	for name, tc := range map[string]struct {
		cmdline []byte
		want    bool
	}{
		"spark":                  {cmdline("spark", "--api-sock", fc, "--config-file", "/run/jerboa/fc-abc123-config.json"), true},
		"spark, last arg":        {cmdline("spark", "--api-sock", fc), true},
		"through the daemon":     {cmdline("jerboad", "__jerboa-vmm-exec", "spark", "--api-sock", fc), true},
		"another vm's fc":        {cmdline("spark", "--api-sock", "/run/jerboa/fc-abc1234.sock"), false},
		"socket of a longer id":  {cmdline("spark", "--api-sock", fc+".bak"), false},
		"path but not the flag":  {cmdline("cat", fc), false},
		"flag without its value": {cmdline("spark", "--api-sock"), false},
		"unrelated process":      {cmdline("sleep", "300"), false},
		"empty":                  {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, cmdlineOwnsVM(tc.cmdline, fc))
		})
	}
	assert.False(t, cmdlineOwnsVM(cmdline("spark", "--api-sock", ""), ""), "no socket path, nothing matches")
}
