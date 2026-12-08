package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/config"
	"github.com/AitorConS/jerboa/internal/release"
	"github.com/AitorConS/jerboa/internal/tools"
	"github.com/AitorConS/jerboa/internal/wslboot"
)

// versionDaemonTimeout bounds asking the daemon which kernel it boots, and
// versionManifestTimeout bounds fetching the latest versions. Both are
// extras: a daemon that is down or a machine that is offline must not make
// `jerboa version` hang. Vars so tests can shorten them.
var (
	versionDaemonTimeout   = 2 * time.Second
	versionManifestTimeout = 5 * time.Second
)

// newVersionCmd builds `jerboa version`: a read-only readout of the installed
// CLI, the daemon and the kernel it boots, alongside the latest published
// versions of every component (CLI, kernel, daemon, distro, desktop) from the
// signed manifest. It never installs anything, and it never starts a daemon:
// updates are delivered by the desktop app on Windows and macOS and by the OS
// package/reinstall on Linux.
func newVersionCmd(endpoint *string) *cobra.Command {
	var channel string
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Show installed versions and the latest available release",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()

			// The manifest comes from the network and the daemon answers
			// locally; ask both at once so the slower one sets the wait.
			type fetched struct {
				m   *release.Manifest
				err error
			}
			manifest := make(chan fetched, 1)
			go func() {
				m, err := fetchChannelManifest(cmd.Context(), channel)
				manifest <- fetched{m, err}
			}()

			daemonCtx, cancel := context.WithTimeout(cmd.Context(), versionDaemonTimeout)
			info, derr := versionDaemonInfo(daemonCtx, *endpoint)
			cancel()

			fmt.Fprintf(out, "jerboa CLI:  %s\n", version)
			if derr == nil && info.Version != "" {
				fmt.Fprintf(out, "daemon:      %s\n", info.Version)
			}
			fmt.Fprintf(out, "kernel:      %s\n", installedKernel(info.Kernel))

			r := <-manifest
			m, err := r.m, r.err
			if err != nil {
				if errors.Is(err, release.ErrChannelNotPublished) {
					fmt.Fprintf(out, "\nThe %q release channel is not published yet.\n", channel)
				} else {
					fmt.Fprintf(out, "\nLatest release: (unavailable — %v)\n", err)
				}
				return nil
			}
			fmt.Fprintf(out, "\nLatest release (channel %s):\n", m.Channel)
			for _, name := range []string{
				release.ComponentCLI, release.ComponentKernel, release.ComponentDaemon,
				release.ComponentDistro, release.ComponentDesktop,
			} {
				if c, ok := m.Component(name); ok {
					fmt.Fprintf(out, "  %-8s %s\n", name+":", c.Version)
				}
			}
			// Only nag a real release build. A local/dev build's version ("dev", a
			// git hash) is not a semver, so it would always look out of date against
			// the manifest and print a misleading update prompt (F-001).
			if cli, ok := m.Component(release.ComponentCLI); ok && release.IsReleaseVersion(version) && release.IsNewer(version, cli.Version) {
				fmt.Fprintf(out, "\nA newer jerboa CLI (%s) is available.\n", cli.Version)
				if runtime.GOOS == "windows" {
					fmt.Fprintln(out, "Update through the Jerboa Desktop app.")
				} else {
					fmt.Fprintln(out, "Reinstall jerboa to update (see https://releases.jerboa.dev).")
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&channel, "channel", release.ChannelStable,
		"release channel (stable or beta)")
	return cmd
}

// installedKernel is the kernel version to show: the one the daemon reports
// booting, else the version marker of a toolset on this machine, else
// unknown. The daemon comes first because its toolset is not always the
// client's: on Windows it lives inside the WSL2 distro, and Jerboa Desktop for
// macOS bundles its own.
func installedKernel(fromDaemon string) string {
	if fromDaemon != "" {
		return fromDaemon
	}
	for _, dir := range localToolsDirs() {
		if tools.HasLocalVersion(dir) {
			return tools.LocalVersion(dir)
		}
	}
	return tools.UnknownVersion
}

// localToolsDirs are where this machine may keep a kernel toolset: the
// per-user cache, and on macOS the tools directory a Desktop bundle ships
// beside the jerboa and jerboad executables (the one `jerboa daemon start`
// hands the daemon).
func localToolsDirs() []string {
	dirs := []string{defaultToolsPath()}
	if runtime.GOOS == "darwin" {
		if self, err := os.Executable(); err == nil {
			dirs = append(dirs, filepath.Join(filepath.Dir(self), "tools"))
		}
	}
	return dirs
}

// versionDaemonInfo asks an already running daemon about itself, within ctx.
// On Windows the CLI's default endpoint is loopback, which does not reach the
// distro, so it uses the address the last daemon start recorded instead of
// resolving the distro's address, which would boot it.
func versionDaemonInfo(ctx context.Context, endpoint string) (api.DaemonInfo, error) {
	token := config.ResolveToken()
	fileToken, fileEndpoint, ferr := wslboot.LoadDaemonFile(daemonJSONPath())
	if ferr == nil {
		if token == "" {
			token = fileToken
		}
		if runtime.GOOS == "windows" && endpoint == config.DefaultEndpoint() && fileEndpoint != "" {
			endpoint = fileEndpoint
		}
	}
	type answer struct {
		info api.DaemonInfo
		err  error
	}
	// Dialing takes no context and may wait for its own handshake timeout
	// on an address that does not answer; the goroutine ends with it, and
	// the command does not wait for it.
	done := make(chan answer, 1)
	go func() {
		c, err := api.DialWithToken(endpoint, token)
		if err != nil {
			done <- answer{err: err}
			return
		}
		defer func() { _ = c.Close() }()
		info, err := c.DaemonInfo(ctx)
		done <- answer{info, err}
	}()
	select {
	case a := <-done:
		return a.info, a.err
	case <-ctx.Done():
		return api.DaemonInfo{}, fmt.Errorf("daemon did not answer: %w", ctx.Err())
	}
}

// fetchChannelManifest fetches and signature-verifies the channel manifest.
func fetchChannelManifest(ctx context.Context, channel string) (*release.Manifest, error) {
	cl, err := release.Default()
	if err != nil {
		return nil, err
	}
	fetchCtx, cancel := context.WithTimeout(ctx, versionManifestTimeout)
	defer cancel()
	return cl.FetchManifest(fetchCtx, channel)
}
