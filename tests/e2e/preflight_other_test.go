//go:build e2e && !linux

package e2e

import (
	"os"
	"path/filepath"
)

// platformPreflight checks what the suite needs of a macOS host: Spark and
// the C kernel's toolchain.
func platformPreflight() []lack {
	var out []lack
	if _, err := os.Stat(suite.spark); err != nil {
		out = append(out, lack{"Spark is not at " + suite.spark, "sh scripts/build-macos.sh, or set JERBOA_E2E_SPARK"})
	}
	tools := suite.tools
	if tools == "" {
		tools = filepath.Join(suite.bin, "tools")
	}
	if _, err := os.Stat(filepath.Join(tools, "mkfs")); err != nil {
		out = append(out, lack{"the kernel toolchain is not in " + tools, "sh scripts/build-macos.sh"})
	}
	return out
}
