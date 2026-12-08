//go:build !darwin && !windows

package main

import (
	"fmt"

	"github.com/spf13/cobra"
)

func nativeDaemonCommand(*cobra.Command, string, daemonOpts) error {
	return fmt.Errorf("the native daemon lifecycle runs on macOS and Windows; on Linux run jerboad directly")
}
