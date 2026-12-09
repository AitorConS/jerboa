package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/agent"
	"github.com/AitorConS/jerboa/internal/config"
)

var version = "dev"

func main() {
	if err := newRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newRootCmd() *cobra.Command {
	var cfg agent.Config
	cmd := &cobra.Command{
		Use:     "jerboa-agent",
		Short:   "Jerboa Desktop local HTTP/SSE sidecar",
		Version: version,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			token := os.Getenv("JERBOA_AGENT_TOKEN")
			if token == "" {
				return fmt.Errorf("JERBOA_AGENT_TOKEN is required")
			}
			cfg.Token = token
			cfg.Version = version
			cfg.Endpoint = agent.ResolveEndpoint(cfg.Endpoint)
			if tok := config.ResolveToken(); tok != "" {
				_ = os.Setenv("JERBOA_AUTH_TOKEN", tok)
			}
			return run(cmd.Context(), cfg)
		},
	}
	cmd.Flags().StringVar(&cfg.Listen, "listen", "127.0.0.1:0", "HTTP listen address")
	cmd.Flags().StringVar(&cfg.Endpoint, "endpoint", "", "jerboad daemon endpoint (unix:///path or tcp://host:port)")
	return cmd
}

func run(parent context.Context, cfg agent.Config) error {
	ctx, cancel := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer cancel()

	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()

	srv := agent.NewServer(cfg)
	ln, err := srv.Listen()
	if err != nil {
		return err
	}
	ready := struct {
		Addr    string `json:"addr"`
		Version string `json:"version"`
	}{Addr: ln.Addr().String(), Version: cfg.Version}
	line, err := json.Marshal(ready)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("marshal ready line: %w", err)
	}
	fmt.Println(string(line))
	return srv.Serve(ctx, ln)
}
