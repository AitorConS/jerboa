//go:build !windows

package main

import "context"

// ensureNativeDaemon has nothing to start off Windows: launchd keeps the
// macOS daemon, and Linux runs jerboad as a service.
func ensureNativeDaemon(context.Context, string) error { return nil }
