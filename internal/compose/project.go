package compose

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/naming"
)

// Bounds on what a client may send for a project; they come from outside.
const (
	maxProjectLen = 4096
	maxNameLen    = 4096
	// MaxFileSize bounds a compose file sent to the daemon.
	MaxFileSize = 1 << 20
)

// ValidateProject checks a project identifier and display name a client sent.
func ValidateProject(project, name string) error {
	if project == "" {
		return fmt.Errorf("compose: project is required")
	}
	if len(project) > maxProjectLen || len(name) > maxNameLen {
		return fmt.Errorf("compose: project identifier or name too long")
	}
	for _, s := range []string{project, name} {
		if !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return fmt.Errorf("compose: project identifier or name contains control characters")
		}
	}
	return nil
}

// ScopePrefix is what a project puts before the names of the networks and
// volumes it owns. It is derived from the project identifier, so it must
// never change for a given project.
func ScopePrefix(project string) string {
	sum := sha256.Sum256([]byte(project))
	return naming.ComposeScopedPrefix(sum[:])
}

// ScopeResources renames the networks and volumes the compose file owns to
// names scoped to its project, as Docker Compose does, so a compose file
// cannot attach a volume or join a network of another project by naming it.
// Only entries marked external keep their name and must already exist.
func ScopeResources(f *File, project string) error {
	prefix := ScopePrefix(project)
	scoped := func(kind, name string) (string, error) {
		n := prefix + name
		if err := naming.ValidateResourceName(kind, n); err != nil {
			return "", fmt.Errorf("%s %q: name too long for a project-scoped name: %w", kind, name, err)
		}
		return n, nil
	}
	networks := map[string]string{}
	for name, n := range f.Networks {
		if n.External {
			continue
		}
		s, err := scoped("network", name)
		if err != nil {
			return err
		}
		networks[name] = s
	}
	volumes := map[string]string{}
	for name, v := range f.Volumes {
		if v.External {
			continue
		}
		s, err := scoped("volume", name)
		if err != nil {
			return err
		}
		volumes[name] = s
	}
	for from, to := range networks {
		f.Networks[to] = f.Networks[from]
		delete(f.Networks, from)
	}
	for from, to := range volumes {
		f.Volumes[to] = f.Volumes[from]
		delete(f.Volumes, from)
	}
	for key, svc := range f.Services {
		for i, network := range svc.Networks {
			if to, ok := networks[network]; ok {
				svc.Networks[i] = to
			}
		}
		for i, spec := range svc.Volumes {
			name, rest, _ := strings.Cut(spec, ":")
			if to, ok := volumes[name]; ok {
				svc.Volumes[i] = to + ":" + rest
			}
		}
		f.Services[key] = svc
	}
	return nil
}

// CheckState accepts a state only if it names a project and no network or
// volume outside the project's scope, so that taking it down cannot reach
// another project's resources, and if every service it records has a VM.
func CheckState(state State) error {
	if err := ValidateProject(state.Project, state.Name); err != nil {
		return err
	}
	prefix := ScopePrefix(state.Project)
	scoped := func(kind string, names []string) error {
		for _, name := range names {
			if !strings.HasPrefix(name, prefix) || len(name) == len(prefix) || naming.ValidateResourceName(kind, name) != nil {
				return fmt.Errorf("%s %q is not one of this project's", kind, name)
			}
		}
		return nil
	}
	if err := scoped("volume", state.CreatedVolumes); err != nil {
		return err
	}
	if err := scoped("network", state.CreatedNetworks); err != nil {
		return err
	}
	for name, id := range state.Services {
		if err := naming.ValidateResourceName("service", name); err != nil {
			return err
		}
		if id == "" {
			return fmt.Errorf("service %q has no VM", name)
		}
	}
	return nil
}

// IsFilePath reports whether an image names a disk file rather than an image
// of the store.
func IsFilePath(s string) bool {
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, ".") {
		return true
	}
	// Windows absolute paths: C:\ or C:/
	return len(s) >= 3 && s[1] == ':' && (s[2] == '/' || s[2] == '\\')
}

// ResolveImages makes image file paths relative to the compose file's
// directory dir, not to the current directory, as Docker Compose does for
// paths. An image that is not a path but names a file in dir is that file.
// Without dir relative paths stay as they are, and running them fails.
func ResolveImages(f *File, dir string) {
	if dir == "" {
		return
	}
	for key, svc := range f.Services {
		img := svc.Image
		if img == "" || filepath.IsAbs(img) {
			continue
		}
		candidate := filepath.Join(dir, img)
		if _, err := os.Stat(candidate); IsFilePath(img) || err == nil {
			if abs, err := filepath.Abs(candidate); err == nil {
				svc.Image = abs
				f.Services[key] = svc
			}
		}
	}
}

// DefaultMemory is a service's memory when the compose file sets none.
const DefaultMemory = "256M"

// ServiceRunParams converts a service into the parameters of VM.Run. The
// image is sent as a path when it looks like one (see ResolveImages) and
// otherwise as a reference resolved against the image store.
func ServiceRunParams(name string, svc Service) (api.RunParams, error) {
	params := api.RunParams{
		Name:           name,
		Memory:         svc.Memory,
		CPUs:           svc.CPUs,
		Env:            svc.Environment,
		NetworkAliases: append([]string(nil), svc.Aliases...),
	}
	if params.Memory == "" {
		params.Memory = DefaultMemory
	}
	if IsFilePath(svc.Image) {
		params.ImagePath = svc.Image
	} else {
		params.Image = svc.Image
	}
	for _, portSpec := range svc.Ports {
		pm, err := api.ParsePortMap(portSpec)
		if err != nil {
			return api.RunParams{}, fmt.Errorf("ports: %w", err)
		}
		params.PortMaps = append(params.PortMaps, pm)
	}
	for _, spec := range svc.Volumes {
		volName, guest, ro, err := api.ParseVolumeMount(spec)
		if err != nil {
			return api.RunParams{}, fmt.Errorf("volumes: %w", err)
		}
		params.Volumes = append(params.Volumes, api.VolumeMountSpec{Name: volName, GuestPath: guest, ReadOnly: ro})
	}
	if svc.HealthCheck != "" {
		hc, err := api.ParseHealthCheck(svc.HealthCheck)
		if err != nil {
			return api.RunParams{}, fmt.Errorf("health_check: %w", err)
		}
		params.HealthCheck = &hc
	}
	if svc.Restart != "" {
		rs, err := api.ParseRestartPolicy(svc.Restart)
		if err != nil {
			return api.RunParams{}, fmt.Errorf("restart: %w", err)
		}
		params.Restart = &rs
	}
	return params, nil
}
