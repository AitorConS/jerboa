package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/compose"
)

// Compose projects are kept and run by the daemon (Compose.* RPCs): these
// commands name a project by its compose file, send the file, and print
// what the daemon did. State an earlier CLI kept on this machine is handed to
// the daemon the first time a command meets it, and a copy of the daemon's
// project is kept where the previous release reads it (compose_legacy.go).

func newComposeCmd(socketPath, outputFmt *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "compose",
		Short: "Manage multi-service unikernel applications",
	}
	cmd.AddCommand(
		newComposeUpCmd(socketPath),
		newComposeDownCmd(socketPath),
		newComposePsCmd(socketPath, outputFmt),
		newComposeLsCmd(socketPath, outputFmt),
		newComposeLogsCmd(socketPath),
	)
	return cmd
}

// dialCompose connects to the daemon and hands it any state an earlier CLI
// kept for composeFile, so the daemon is the only one that knows the project.
func dialCompose(ctx context.Context, endpoint, composeFile string) (*api.Client, error) {
	client, err := api.Dial(endpoint)
	if err != nil {
		return nil, fmt.Errorf("connect to daemon: %w", err)
	}
	if composeFile != "" {
		if err := importClientState(ctx, client, composeFile); err != nil {
			_ = client.Close()
			return nil, err
		}
	}
	return client, nil
}

func newComposeUpCmd(socketPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "up <compose-file>",
		Short: "Start all services defined in a compose file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			composeFile := args[0]
			data, err := readComposeData(composeFile)
			if err != nil {
				return fmt.Errorf("compose up: %w", err)
			}
			// The daemon checks the file too; checking it here first refuses
			// a wrong file without a daemon and before anything is sent.
			f, err := compose.Parse(data)
			if err != nil {
				return fmt.Errorf("compose up: %w", err)
			}
			if err := compose.ScopeResources(&f, composeProject(composeFile)); err != nil {
				return fmt.Errorf("compose up: %w", err)
			}
			if _, err := compose.TopologicalSort(f.Services); err != nil {
				return fmt.Errorf("compose up: %w", err)
			}

			client, err := dialCompose(cmd.Context(), *socketPath, composeFile)
			if err != nil {
				return fmt.Errorf("compose up: %w", err)
			}
			defer func() { _ = client.Close() }()

			canonical := canonicalComposePath(composeFile)
			res, err := client.ComposeUp(cmd.Context(), api.ComposeUpParams{
				Project: composeProject(composeFile),
				Name:    canonical,
				Dir:     hostPathForDaemon(filepath.Dir(canonical)),
				File:    string(data),
			})
			if err != nil {
				return errOldDaemon("compose up", err)
			}
			printComposeEvents(cmd.OutOrStdout(), cmd.ErrOrStderr(), res.Events)
			syncClientCopy(cmd.Context(), client, cmd.ErrOrStderr(), composeFile)
			if res.Error != "" {
				return fmt.Errorf("compose up: %s (run 'jerboa compose down %s' to remove what was started)", res.Error, composeFile)
			}
			return nil
		},
	}
}

func newComposeDownCmd(socketPath *string) *cobra.Command {
	var force bool
	var removeVolumes bool
	cmd := &cobra.Command{
		Use:   "down <compose-file>",
		Short: "Stop and remove all services from a compose file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := dialCompose(cmd.Context(), *socketPath, args[0])
			if err != nil {
				return fmt.Errorf("compose down: %w", err)
			}
			defer func() { _ = client.Close() }()
			res, err := client.ComposeDown(cmd.Context(), api.ComposeDownParams{Project: composeProject(args[0]), Force: force, Volumes: removeVolumes})
			if api.IsNotFound(err) {
				// Never brought up, or already down: nothing to do but drop
				// a copy left of it.
				warnClientCopy(cmd.ErrOrStderr(), removeClientCopy(args[0]))
				return nil
			}
			if err != nil {
				return errOldDaemon("compose down", err)
			}
			printComposeEvents(cmd.OutOrStdout(), cmd.ErrOrStderr(), res.Events)
			syncClientCopy(cmd.Context(), client, cmd.ErrOrStderr(), args[0])
			if res.Error != "" {
				return fmt.Errorf("compose down: %s (what was left stays recorded; run down again)", res.Error)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "send SIGKILL immediately")
	cmd.Flags().BoolVar(&removeVolumes, "volumes", false, "remove volumes created by compose up")
	return cmd
}

// composeGet connects to the daemon and asks it for a compose file's
// project, and brings the client's copy of it up to date. The caller closes
// the client.
func composeGet(cmd *cobra.Command, endpoint, composeFile, verb string) (*api.Client, api.ComposeProject, error) {
	client, err := dialCompose(cmd.Context(), endpoint, composeFile)
	if err != nil {
		return nil, api.ComposeProject{}, fmt.Errorf("%s: %w", verb, err)
	}
	p, err := client.ComposeGet(cmd.Context(), composeProject(composeFile))
	if err != nil {
		_ = client.Close()
		if api.IsNotFound(err) {
			warnClientCopy(cmd.ErrOrStderr(), removeClientCopy(composeFile))
			return nil, api.ComposeProject{}, fmt.Errorf("%s: no compose project for %s (run 'jerboa compose up' first)", verb, composeFile)
		}
		return nil, api.ComposeProject{}, errOldDaemon(verb, err)
	}
	warnClientCopy(cmd.ErrOrStderr(), writeClientCopy(composeFile, p))
	return client, p, nil
}

func newComposePsCmd(socketPath *string, outputFmt *string) *cobra.Command {
	return &cobra.Command{
		Use:   "ps <compose-file>",
		Short: "List services and their VM state",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, p, err := composeGet(cmd, *socketPath, args[0], "compose ps")
			if err != nil {
				return err
			}
			_ = client.Close()
			type row struct {
				Service string `json:"service"`
				ID      string `json:"id"`
				State   string `json:"state"`
			}
			rows := make([]row, 0, len(p.Services))
			for _, s := range p.Services {
				rows = append(rows, row{Service: s.Service, ID: s.ID, State: s.State})
			}
			if *outputFmt == "json" {
				return printJSON(cmd.OutOrStdout(), rows)
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "SERVICE\tID\tSTATE")
			for _, r := range rows {
				fmt.Fprintf(w, "%s\t%s\t%s\n", termField(r.Service), termField(r.ID), termField(r.State))
			}
			return w.Flush()
		},
	}
}

func newComposeLsCmd(socketPath *string, outputFmt *string) *cobra.Command {
	return &cobra.Command{
		Use:   "ls",
		Short: "List the compose projects the daemon keeps",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := dialCompose(cmd.Context(), *socketPath, "")
			if err != nil {
				return fmt.Errorf("compose ls: %w", err)
			}
			defer func() { _ = client.Close() }()
			projects, err := client.ComposeList(cmd.Context())
			if err != nil {
				return errOldDaemon("compose ls", err)
			}
			if *outputFmt == "json" {
				return printJSON(cmd.OutOrStdout(), projects)
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tSERVICES\tRUNNING")
			for _, p := range projects {
				running := 0
				for _, s := range p.Services {
					if s.State == "running" {
						running++
					}
				}
				name := p.Name
				if name == "" {
					name = p.Project
				}
				fmt.Fprintf(w, "%s\t%d\t%s\n", termField(name), len(p.Services), strconv.Itoa(running))
			}
			return w.Flush()
		},
	}
}

func newComposeLogsCmd(socketPath *string) *cobra.Command {
	var raw bool
	cmd := &cobra.Command{
		Use:   "logs <compose-file> <service>",
		Short: "Print captured serial output for a compose service",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, p, err := composeGet(cmd, *socketPath, args[0], "compose logs")
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()
			id := ""
			for _, s := range p.Services {
				if s.Service == args[1] {
					id = s.ID
				}
			}
			if id == "" {
				return fmt.Errorf("compose logs: service %q not found in the project", termField(args[1]))
			}
			resp, err := client.Logs(cmd.Context(), id)
			if err != nil {
				return fmt.Errorf("compose logs: %w", err)
			}
			fmt.Fprint(guestOutput(cmd.OutOrStdout(), raw), resp.Logs)
			return nil
		},
	}
	cmd.Flags().BoolVar(&raw, "raw", false,
		"print the output unfiltered, terminal control sequences included")
	return cmd
}

// printComposeEvents prints what the daemon did, one line per step, as
// compose printed it when it ran in the CLI.
func printComposeEvents(out, errOut io.Writer, events []api.ComposeEvent) {
	for _, e := range events {
		name, id := termField(e.Name), termField(e.ID)
		switch e.Kind {
		case "volume-created":
			fmt.Fprintf(out, "created volume %s\n", name)
		case "volume-reused":
			fmt.Fprintf(out, "volume %s already exists, reusing\n", name)
		case "network-created":
			fmt.Fprintf(out, "created network %s\n", name)
		case "network-reused":
			fmt.Fprintf(out, "network %s already exists, reusing\n", name)
		case "service-started":
			fmt.Fprintf(out, "started %s → %s\n", name, id)
		case "service-healthy":
			fmt.Fprintf(out, "service %s is healthy\n", name)
		case "service-stopped":
			fmt.Fprintf(out, "stopped %s\n", name)
		case "warning":
			fmt.Fprintf(errOut, "warning: %s\n", termField(e.Message))
		default:
			fmt.Fprintf(out, "%s %s %s\n", termField(e.Kind), name, termField(e.Message))
		}
	}
}

// readComposeData reads a compose file, refusing one larger than the daemon
// accepts.
func readComposeData(composeFile string) ([]byte, error) {
	f, err := os.Open(composeFile)
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, compose.MaxFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}
	if len(data) > compose.MaxFileSize {
		return nil, fmt.Errorf("read file: %s is larger than %d bytes", composeFile, compose.MaxFileSize)
	}
	return data, nil
}

// readComposeFile reads and parses a compose file.
func readComposeFile(composeFile string) (compose.File, error) {
	data, err := readComposeData(composeFile)
	if err != nil {
		return compose.File{}, err
	}
	f, err := compose.Parse(data)
	if err != nil {
		return compose.File{}, fmt.Errorf("parse %s: %w", composeFile, err)
	}
	return f, nil
}
