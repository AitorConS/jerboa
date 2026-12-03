package compose_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AitorConS/jerboa/internal/compose"
	"github.com/AitorConS/jerboa/internal/durable"
	"github.com/AitorConS/jerboa/internal/durable/durabletest"
	"github.com/stretchr/testify/require"
)

func testState(project string, services map[string]string, volumes ...string) compose.State {
	st := compose.State{Project: project, Name: "/srv/app/compose.yaml", Services: services}
	for _, v := range volumes {
		st.CreatedVolumes = append(st.CreatedVolumes, compose.ScopePrefix(project)+v)
	}
	return st
}

func storeFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestStorePutGetDelete(t *testing.T) {
	dir := t.TempDir()
	s, err := compose.OpenStore(dir)
	require.NoError(t, err)

	_, err = s.Get("p")
	require.ErrorIs(t, err, os.ErrNotExist)

	st := testState("p", map[string]string{"web": "vm1"}, "data")
	require.NoError(t, s.Put(st))
	got, err := s.Get("p")
	require.NoError(t, err)
	require.Equal(t, st, got)

	info, err := os.Stat(filepath.Join(dir, storeFiles(t, dir)[0]))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	require.NoError(t, s.Delete("p"))
	require.NoError(t, s.Delete("p"), "forgetting a forgotten project succeeds")
	_, err = s.Get("p")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Empty(t, storeFiles(t, dir))
}

func TestStoreKeepsProjectsApart(t *testing.T) {
	s, err := compose.OpenStore(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, s.Put(testState("/a/.jerboa-compose-1.json", map[string]string{"web": "vm1"})))
	require.NoError(t, s.Put(testState("/b/.jerboa-compose-2.json", map[string]string{"web": "vm2"})))
	a, err := s.Get("/a/.jerboa-compose-1.json")
	require.NoError(t, err)
	require.Equal(t, "vm1", a.Services["web"])
	list, err := s.List()
	require.NoError(t, err)
	require.Len(t, list, 2)
	require.Equal(t, "/a/.jerboa-compose-1.json", list[0].Project)
	require.Equal(t, "/b/.jerboa-compose-2.json", list[1].Project)
}

// A state naming another project's volume or network is refused on write
// and on read, so taking a project down never reaches outside it.
func TestStoreRefusesUnscopedResources(t *testing.T) {
	dir := t.TempDir()
	s, err := compose.OpenStore(dir)
	require.NoError(t, err)
	st := testState("p", map[string]string{"web": "vm1"})
	st.CreatedVolumes = []string{"someone-elses-volume"}
	require.ErrorContains(t, s.Put(st), "not one of this project's")

	require.NoError(t, s.Put(testState("p", map[string]string{"web": "vm1"})))
	file := filepath.Join(dir, storeFiles(t, dir)[0])
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	planted := strings.Replace(string(data), `"services"`, `"created_networks": ["host-net"], "services"`, 1)
	require.NoError(t, os.WriteFile(file, []byte(planted), 0o600))
	_, err = s.Get("p")
	require.ErrorContains(t, err, "not one of this project's")
	list, err := s.List()
	require.NoError(t, err)
	require.Empty(t, list, "an unreadable project is left out of the list")
}

func TestStoreUnreadableFiles(t *testing.T) {
	cases := map[string]string{
		"truncated":     `{"version": 1, "project": "p", "serv`,
		"empty":         ``,
		"newer format":  `{"version": 2, "project": "p", "services": {}}`,
		"no version":    `{"project": "p", "services": {}}`,
		"empty project": `{"version": 1, "project": "", "services": {}}`,
		"VM without id": `{"version": 1, "project": "p", "services": {"web": ""}}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s, err := compose.OpenStore(dir)
			require.NoError(t, err)
			require.NoError(t, s.Put(testState("p", map[string]string{"web": "vm1"})))
			file := filepath.Join(dir, storeFiles(t, dir)[0])
			require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
			_, err = s.Get("p")
			require.Error(t, err)
			require.NotErrorIs(t, err, os.ErrNotExist, "a damaged project is not a missing one: up must not start over it")
		})
	}
}

func TestStoreRefusesOversizedFile(t *testing.T) {
	dir := t.TempDir()
	s, err := compose.OpenStore(dir)
	require.NoError(t, err)
	require.NoError(t, s.Put(testState("p", map[string]string{"web": "vm1"})))
	file := filepath.Join(dir, storeFiles(t, dir)[0])
	require.NoError(t, os.WriteFile(file, []byte(`{"version":1,"project":"p","name":"`+strings.Repeat("x", 5<<20)+`"}`), 0o600))
	_, err = s.Get("p")
	require.ErrorContains(t, err, "larger than")
}

// A file whose digest is right but whose content records another project is
// not that project's state.
func TestStoreFileOfAnotherProject(t *testing.T) {
	dir := t.TempDir()
	s, err := compose.OpenStore(dir)
	require.NoError(t, err)
	require.NoError(t, s.Put(testState("p", map[string]string{"web": "vm1"})))
	require.NoError(t, s.Put(testState("q", map[string]string{"web": "vm2"})))
	files := storeFiles(t, dir)
	require.Len(t, files, 2)
	data, err := os.ReadFile(filepath.Join(dir, files[0]))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, files[1]), data, 0o600))
	list, err := s.List()
	require.NoError(t, err)
	require.Len(t, list, 1, "the copy is left out")
}

// Every way a write can fail leaves the project's previous state readable,
// or the new one, and reopening the store clears what the write left behind.
func TestStorePutFailures(t *testing.T) {
	before := testState("p", map[string]string{"web": "vm1"})
	after := testState("p", map[string]string{"web": "vm1", "db": "vm2"}, "data")
	for _, f := range durabletest.Failures() {
		t.Run(f.Name, func(t *testing.T) {
			dir := t.TempDir()
			s, err := compose.OpenStore(dir)
			require.NoError(t, err)
			require.NoError(t, s.Put(before))

			inj := durabletest.Inject(t, f, 0, nil)
			putErr := s.Put(after)
			require.True(t, inj.Fired())

			reopened, err := compose.OpenStore(dir)
			require.NoError(t, err)
			got, err := reopened.Get("p")
			require.NoError(t, err)
			if putErr != nil && f.Step != durable.StepSyncDir {
				require.Equal(t, before, got)
			} else {
				require.Contains(t, []compose.State{before, after}, got)
			}
			for _, name := range storeFiles(t, dir) {
				require.False(t, durable.IsTemp(name), "reopening the store removes %s", name)
			}
		})
	}
}

// The first write of a project failing leaves no project at all.
func TestStoreFirstPutFailures(t *testing.T) {
	st := testState("p", map[string]string{})
	for _, f := range durabletest.Failures() {
		t.Run(f.Name, func(t *testing.T) {
			dir := t.TempDir()
			s, err := compose.OpenStore(dir)
			require.NoError(t, err)
			durabletest.Inject(t, f, 0, nil)
			putErr := s.Put(st)
			reopened, err := compose.OpenStore(dir)
			require.NoError(t, err)
			got, err := reopened.Get("p")
			if putErr != nil && f.Step != durable.StepSyncDir {
				require.ErrorIs(t, err, os.ErrNotExist)
			} else if err == nil {
				require.Equal(t, st, got)
			}
			list, err := reopened.List()
			require.NoError(t, err)
			require.LessOrEqual(t, len(list), 1)
		})
	}
}
