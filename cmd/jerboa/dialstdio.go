package main

import (
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/config"
)

// newDaemonDialStdioCmd relays standard input and output to the daemon's
// socket, unchanged: the client on the other end authenticates itself. It is
// for clients that cannot open a Unix socket on Windows, as Jerboa Desktop's
// Node runtime cannot. Being in the daemon group, it never starts a daemon.
func newDaemonDialStdioCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "dial-stdio",
		Short:  "Relay standard input and output to the daemon's socket",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			override := ""
			for _, name := range []string{"host", "socket"} {
				if flag := cmd.Flag(name); flag != nil && flag.Changed && override == "" {
					override = flag.Value.String()
				}
			}
			conn, err := api.DialRaw(config.ResolveEndpoint(override))
			if err != nil {
				return fmt.Errorf("daemon dial-stdio: %w", err)
			}
			return relayStdio(conn, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
}

// relayStdio copies in to conn and conn to out until the daemon closes the
// connection. The end of in is passed on as a half-close, so the daemon sees
// the client go and closes its side, which ends the relay.
func relayStdio(conn net.Conn, in io.Reader, out io.Writer) error {
	defer func() { _ = conn.Close() }()
	sent := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, in)
		if hc, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = hc.CloseWrite() // the daemon still ends the connection when it reads nothing more
		} else {
			_ = conn.Close()
		}
		sent <- err
	}()
	if _, err := io.Copy(out, conn); err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("daemon dial-stdio: from the daemon: %w", err)
	}
	select {
	case err := <-sent:
		if err != nil && !errors.Is(err, net.ErrClosed) {
			return fmt.Errorf("daemon dial-stdio: to the daemon: %w", err)
		}
	default:
		// The daemon closed first; what is left on standard input is not
		// read, and the process ends.
	}
	return nil
}
