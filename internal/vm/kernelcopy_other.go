//go:build !windows

package vm

// kernelForSpark returns the kernel file Spark boots for a VM whose
// configuration is written in dir: the kernel itself. Only Windows needs a
// copy (kernelcopy_windows.go).
func kernelForSpark(kernel, _ string) (string, error) { return kernel, nil }
