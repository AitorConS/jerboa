package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/compose"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeClientState puts a state file where the previous version kept it, in
// the user's ~/.jerboa/compose.
func writeClientState(t *testing.T, file string, state compose.State) string {
	t.Helper()
	if state.Project == "" {
		state.Project = composeProject(file)
	}
	data, err := json.Marshal(state)
	require.NoError(t, err)
	path := stateFilePath(file)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

// writeLegacyState puts a state file where the oldest versions kept it, next
// to the compose file, as a project author can.
func writeLegacyState(t *testing.T, file string, state compose.State, mode os.FileMode) string {
	t.Helper()
	data, err := json.Marshal(state)
	require.NoError(t, err)
	path := legacyStateFilePath(file)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	require.NoError(t, os.Chmod(path, mode))
	return path
}

// fdComposeProjectOf answers Compose.Get and Compose.Import with a project
// describing state, the way the daemon does once it holds it.
func fdComposeProjectOf(state compose.State) fdHandler {
	p := api.ComposeProject{Project: state.Project, Name: state.Name, Volumes: state.CreatedVolumes, Networks: state.CreatedNetworks}
	for _, name := range []string{"db", "web"} {
		if id, ok := state.Services[name]; ok {
			p.Services = append(p.Services, api.ComposeService{Service: name, ID: id, State: "running"})
		}
	}
	return fdOK(p)
}

// A state file shipped with a project (or left by another user) must not
// make compose act on resources compose up did not create for the project:
// every command refuses it before sending the daemon anything, and leaves
// the file for the user to inspect.
func TestComposeForeignStateIsRefused(t *testing.T) {
	type foreign struct {
		state func(file string) compose.State
		mode  os.FileMode
	}
	valid := func(file string) compose.State {
		return compose.State{Project: composeProject(file), Services: map[string]string{"web": "vm-web"}}
	}
	cases := map[string]foreign{
		"another project": {state: func(string) compose.State {
			return compose.State{Project: "/elsewhere/.jerboa-compose-0.json", Services: map[string]string{"web": "vm-web"}}
		}},
		"unscoped volume": {state: func(file string) compose.State {
			s := valid(file)
			s.CreatedVolumes = []string{"victim-data"}
			return s
		}},
		"other project's network": {state: func(file string) compose.State {
			s := valid(file)
			s.CreatedNetworks = []string{composeScopePrefix(file+".other") + "back"}
			return s
		}},
		"service not in the file": {state: func(file string) compose.State {
			s := valid(file)
			s.Services = map[string]string{"victim": "0123456789ab"}
			return s
		}},
	}
	if runtime.GOOS != "windows" {
		cases["group writable"] = foreign{state: valid, mode: 0o664}
	}
	for name, c := range cases {
		for _, args := range [][]string{{"compose", "up"}, {"compose", "down", "--volumes"}, {"compose", "ps"}, {"compose", "logs"}} {
			t.Run(name+"/"+args[1], func(t *testing.T) {
				file := fdComposeProject(t, fdComposeFile)
				mode := c.mode
				if mode == 0 {
					mode = 0o600
				}
				path := writeLegacyState(t, file, c.state(file), mode)
				before, err := os.ReadFile(path)
				require.NoError(t, err)
				d := fdNew(t).all(fdOK(nil))
				argv := append(append([]string{}, args...), file)
				if args[1] == "logs" {
					argv = append(argv, "web")
				}
				res := fdRunHere(t, d.endpoint, argv...)
				fdRequireCleanFailure(t, res, "not written by compose up for this project", path)
				assert.NotContains(t, res.err.Error(), "run down first")
				assert.Empty(t, d.methods(), "a request was sent on a foreign state")
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, before, after)
			})
		}
	}
}

// The daemon refuses a state whose VMs are not the ones compose up started
// for its services (a VM of another name, or a reference that is a name or
// an ID prefix): the command fails with the daemon's reason, sends nothing
// else, and keeps the file.
func TestComposeImportRefusedByTheDaemon(t *testing.T) {
	file := fdComposeProject(t, fdComposeFile)
	path := writeClientState(t, file, compose.State{Services: map[string]string{"web": "victim"}})
	d := fdNew(t).on("Compose.Import", fdFail(-32000, `"victim" is not the ID of the VM of service "web"`))
	res := fdRunHere(t, d.endpoint, "compose", "down", file)
	fdRequireCleanFailure(t, res, "is not the ID of the VM of service", path)
	assert.Equal(t, []string{"Compose.Import"}, d.methods())
	_, err := os.Stat(path)
	require.NoError(t, err, "a refused state stays for the user to inspect")
}

// A state the previous version kept is handed to the daemon, then removed;
// the command goes on with the project the daemon now holds.
func TestComposeClientStateIsImported(t *testing.T) {
	for _, where := range []string{"home", "next to the compose file"} {
		t.Run(where, func(t *testing.T) {
			file := fdComposeProject(t, fdComposeFile)
			want := compose.State{
				Project:         composeProject(file),
				Services:        map[string]string{"db": "vm-db", "web": "vm-web"},
				CreatedVolumes:  []string{fdScoped(file, "data")},
				CreatedNetworks: []string{fdScoped(file, "back")},
			}
			var path string
			if where == "home" {
				path = writeClientState(t, file, want)
			} else {
				path = writeLegacyState(t, file, want, 0o600)
			}
			d := fdNew(t).on("Compose.Import", fdComposeProjectOf(want)).on("Compose.Get", fdComposeProjectOf(want))
			res := fdRunHere(t, d.endpoint, "compose", "ps", file)
			require.NoError(t, res.err)
			assert.Contains(t, res.stdout, "vm-web")
			assert.Equal(t, []string{"Compose.Import", "Compose.Get"}, d.methods())

			var got api.ComposeImportParams
			d.params("Compose.Import", 0, &got)
			assert.Equal(t, canonicalComposePath(file), got.State.Name)
			got.State.Name = ""
			assert.Equal(t, want, got.State)
			_, err := os.Stat(path)
			require.ErrorIs(t, err, os.ErrNotExist, "the daemon holds the state now")

			// Nothing is imported a second time.
			res = fdRunHere(t, d.endpoint, "compose", "ps", file)
			require.NoError(t, res.err)
			assert.Equal(t, 1, d.count("Compose.Import"))
		})
	}
}

// A stack an earlier version brought up can still be taken down once its
// compose file is gone or no longer parses, as the previous version's down
// read only the state: the state is handed over (the daemon checks its VMs)
// and the project is taken down.
func TestComposeDownImportsWithoutTheComposeFile(t *testing.T) {
	for _, broken := range []string{"deleted", "invalid"} {
		for _, where := range []string{"home", "next to the compose file"} {
			t.Run(broken+"/"+where, func(t *testing.T) {
				file := fdComposeProject(t, fdComposeFile)
				project := composeProject(file)
				want := compose.State{
					Project:         project,
					Services:        map[string]string{"db": "vm-db", "web": "vm-web"},
					CreatedNetworks: []string{fdScoped(file, "back")},
				}
				var path string
				if where == "home" {
					path = writeClientState(t, file, want)
				} else {
					path = writeLegacyState(t, file, want, 0o600)
				}
				if broken == "deleted" {
					require.NoError(t, os.Remove(file))
				} else {
					require.NoError(t, os.WriteFile(file, []byte("services: [\n"), 0o600))
				}
				d := fdNew(t).on("Compose.Import", fdComposeProjectOf(want)).on("Compose.Down", fdOK(api.ComposeResult{}))
				res := fdRunHere(t, d.endpoint, "compose", "down", file)
				require.NoError(t, res.err)
				assert.Equal(t, []string{"Compose.Import", "Compose.Down"}, d.methods())

				var got api.ComposeImportParams
				d.params("Compose.Import", 0, &got)
				assert.Equal(t, want.Services, got.State.Services)
				var down api.ComposeDownParams
				d.params("Compose.Down", 0, &down)
				assert.Equal(t, project, down.Project)
				_, err := os.Stat(path)
				require.ErrorIs(t, err, os.ErrNotExist, "the daemon holds the state now")
			})
		}
	}
}

// A state left in both places is handed over, and both removed, only if the
// two record the same stack; two different ones are reported and kept, and
// nothing is sent to the daemon.
func TestComposeTwoClientStates(t *testing.T) {
	for _, same := range []bool{true, false} {
		t.Run(fmt.Sprintf("same=%v", same), func(t *testing.T) {
			file := fdComposeProject(t, fdComposeFile)
			home := compose.State{Project: composeProject(file), Services: map[string]string{"web": "vm-web"}}
			beside := home
			if !same {
				beside = compose.State{Project: composeProject(file), Services: map[string]string{"web": "vm-other"}}
			}
			homePath := writeClientState(t, file, home)
			besidePath := writeLegacyState(t, file, beside, 0o600)
			d := fdNew(t).on("Compose.Import", fdComposeProjectOf(home)).on("Compose.Get", fdComposeProjectOf(home))
			res := fdRunHere(t, d.endpoint, "compose", "ps", file)
			if same {
				require.NoError(t, res.err)
				assert.Equal(t, []string{"Compose.Import", "Compose.Get"}, d.methods())
				for _, p := range []string{homePath, besidePath} {
					_, err := os.Stat(p)
					require.ErrorIs(t, err, os.ErrNotExist)
				}
				return
			}
			fdRequireCleanFailure(t, res, "two different compose states", homePath, besidePath)
			assert.Empty(t, d.methods())
			for _, p := range []string{homePath, besidePath} {
				_, err := os.Stat(p)
				require.NoError(t, err, "both states are kept")
			}
		})
	}
}

// A daemon that cannot take the state (gone, dying, or older than the CLI)
// leaves it where it is, so the stack can still be taken down later.
func TestComposeClientStateKeptWhenImportFails(t *testing.T) {
	cases := map[string]fdHandler{
		"daemon dies":     fdHangup(),
		"daemon refuses":  fdFail(-32000, "the daemon already keeps a different state for this project; take it down first"),
		"daemon too old":  fdFail(-32601, "method not found: Compose.Import"),
		"daemon is busy":  fdFail(api.CodeComposeBusy, "another compose up, down or import of this project is in progress"),
		"daemon mid-word": fdTruncated(),
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			file := fdComposeProject(t, fdComposeFile)
			path := writeClientState(t, file, compose.State{Services: map[string]string{"web": "vm-web"}})
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			d := fdNew(t).on("Compose.Import", h)
			res := fdRunHere(t, d.endpoint, "compose", "down", "--volumes", file)
			fdRequireCleanFailure(t, res)
			if name == "daemon too old" {
				assert.Contains(t, res.err.Error(), "restart the daemon")
			}
			assert.Zero(t, d.count("Compose.Down"))
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

// Text from the daemon, a registry or a project reaches the terminal
// without control sequences.
func TestComposeOutputIsSanitized(t *testing.T) {
	file := fdComposeProject(t, fdComposeFile)
	d := fdNew(t).
		on("Compose.Get", fdOK(api.ComposeProject{Services: []api.ComposeService{{Service: "web", ID: "vm-web", State: "run\x1b]0;pwned\x07ning"}}})).
		on("VM.Logs", fdOK(api.LogsResponse{Logs: "hello \x1b[2J\x1b]52;c;ZXZpbA==\x07world\n"}))
	res := fdRunHere(t, d.endpoint, "compose", "logs", file, "web")
	require.NoError(t, res.err)
	assert.Equal(t, "hello world\n", res.stdout)

	res = fdRunHere(t, d.endpoint, "compose", "logs", "--raw", file, "web")
	require.NoError(t, res.err)
	assert.Contains(t, res.stdout, "\x1b[2J")

	res = fdRunHere(t, d.endpoint, "compose", "ps", file)
	require.NoError(t, res.err)
	assert.NotContains(t, res.stdout, "\x1b")
	assert.Contains(t, res.stdout, "running")

	up := fdNew(t).on("Compose.Up", fdOK(api.ComposeResult{Events: []api.ComposeEvent{
		{Kind: "service-started", Name: "web\x1b[2J", ID: "vm\x07"},
		{Kind: "warning", Message: "not healthy \x1b]0;x\x07"},
	}}))
	res = fdRunHere(t, up.endpoint, "compose", "up", file)
	require.NoError(t, res.err)
	assert.NotContains(t, res.stdout+res.stderr, "\x1b")
	assert.NotContains(t, res.stdout+res.stderr, "\x07")
}
