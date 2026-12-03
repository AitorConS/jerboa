package compose_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/AitorConS/jerboa/internal/compose"
)

// FuzzStoreRead puts arbitrary bytes where the store keeps a project, as a
// damaged disk or another process could. Reading it must not panic, and a
// state it returns must be one that passes CheckState: it can never point a
// down at another project's resources.
func FuzzStoreRead(f *testing.F) {
	f.Add([]byte(`{"version":1,"project":"p","services":{"web":"vm1"},"created_volumes":["compose-0123456789ab-data"]}`))
	f.Add([]byte(`{"version":1,"project":"p","services":{"web":""}}`))
	f.Add([]byte(`{"version":2,"project":"p","services":{}}`))
	f.Add([]byte(`{"version":1,"project":"p","services":null,"created_networks":["host"]}`))
	f.Add([]byte(`{"version":1,"project":"p\u001b[2J","services":{}}`))
	f.Add([]byte(`null`))
	f.Add([]byte(``))
	f.Fuzz(func(t *testing.T, data []byte) {
		dir := t.TempDir()
		s, err := compose.OpenStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Put(compose.State{Project: "p", Services: map[string]string{"web": "vm1"}}); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 1 {
			t.Fatalf("store holds %d files: %v", len(entries), err)
		}
		if err := os.WriteFile(filepath.Join(dir, entries[0].Name()), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if st, err := s.Get("p"); err == nil {
			if err := compose.CheckState(st); err != nil {
				t.Fatalf("Get returned a state CheckState refuses: %v", err)
			}
			if st.Project != "p" || st.Services == nil {
				t.Fatalf("Get returned %+v", st)
			}
		}
		list, err := s.List()
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range list {
			if err := compose.CheckState(st); err != nil {
				t.Fatalf("List returned a state CheckState refuses: %v", err)
			}
		}
	})
}
