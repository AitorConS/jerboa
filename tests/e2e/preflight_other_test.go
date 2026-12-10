//go:build e2e && !linux

package e2e

import "os"

// platformPreflight checks what the suite needs of a macOS or Windows host:
// Spark, the Rust kernel and burrow.
func platformPreflight() []lack {
	var out []lack
	for _, f := range []struct{ path, what, fix string }{
		{suite.spark, "Spark", "scripts/spark.sh DIR (sh scripts/build-macos.sh on macOS), or set JERBOA_E2E_SPARK"},
		{suite.kernel, "the Rust kernel", "scripts/rust-kernel.sh DIR, then JERBOA_E2E_KERNEL=DIR/jkernel-$(uname -m).boot"},
		{suite.burrow, "burrow", "scripts/rust-kernel.sh DIR, then JERBOA_E2E_BURROW=DIR/burrow"},
	} {
		if _, err := os.Stat(f.path); err != nil {
			out = append(out, lack{f.what + " is not at " + f.path, f.fix})
		}
	}
	return out
}
