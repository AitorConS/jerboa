//go:build linux || (darwin && arm64) || (windows && amd64)

package network

import "net"

// hostNetworkConflict reports nothing on macOS and Windows: networks there are userspace
// switches and never add an address or route to the host.
func hostNetworkConflict(*net.IPNet) string { return "" }
