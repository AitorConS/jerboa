package network

// PortForward describes a single host-to-guest port forwarding rule.
type PortForward struct {
	HostPort  uint16
	GuestPort uint16
	Protocol  string
	// BindAddr is the host address to listen on. Empty publishes on all
	// interfaces; set it to "127.0.0.1" to restrict a port to the local host.
	BindAddr string
}
