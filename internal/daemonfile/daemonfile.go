// Package daemonfile is the rendezvous between the jerboa client and the daemon
// it manages (macOS and Windows): ~/.jerboa/daemon.json holds the token the
// client generated and handed to the daemon, and the endpoint the daemon
// listens on, so every client run reaches the same daemon with the same secret.
package daemonfile

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/config"
)

// file is the on-disk shape of ~/.jerboa/daemon.json.
type file struct {
	Token    string `json:"token"`
	Endpoint string `json:"endpoint,omitempty"`
}

// Load reads the token and endpoint persisted at path. A missing file returns
// empty strings and a nil error.
func Load(path string) (token, endpoint string, err error) {
	data, err := config.ReadPrivateFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("daemonfile: read %s: %w", path, err)
	}
	var f file
	if uerr := json.Unmarshal(data, &f); uerr != nil {
		return "", "", fmt.Errorf("daemonfile: parse %s: %w", path, uerr)
	}
	return f.Token, f.Endpoint, nil
}

// Save persists the daemon's token and endpoint to path (mode 0600).
func Save(path, token, endpoint string) error {
	out, err := json.MarshalIndent(file{Token: token, Endpoint: endpoint}, "", "  ")
	if err != nil {
		return fmt.Errorf("daemonfile: marshal: %w", err)
	}
	if err := config.WritePrivateFile(path, out); err != nil {
		return fmt.Errorf("daemonfile: %w", err)
	}
	return nil
}

// LoadOrCreateToken returns the token stored at path, generating and persisting
// a new random token (file mode 0600) if there is none yet. The client owns
// this secret and hands it to the daemon at launch.
func LoadOrCreateToken(path string) (string, error) {
	data, err := config.ReadPrivateFile(path)
	switch {
	case err == nil:
		var f file
		if jerr := json.Unmarshal(data, &f); jerr != nil {
			return "", fmt.Errorf("daemonfile: parse %s: %w", path, jerr)
		}
		if f.Token != "" {
			return f.Token, nil
		}
	case !os.IsNotExist(err):
		return "", fmt.Errorf("daemonfile: read %s: %w", path, err)
	}

	token, err := generateToken()
	if err != nil {
		return "", err
	}
	out, err := json.MarshalIndent(file{Token: token}, "", "  ")
	if err != nil {
		return "", fmt.Errorf("daemonfile: marshal token: %w", err)
	}
	if err := config.WritePrivateFile(path, out); err != nil {
		return "", fmt.Errorf("daemonfile: %w", err)
	}
	return token, nil
}

// Healthy reports whether a daemon answers, and accepts token, at endpoint.
func Healthy(ctx context.Context, endpoint, token string) bool {
	c, err := api.DialWithToken(endpoint, token)
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	_, err = c.DaemonVersion(ctx)
	return err == nil
}

func generateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("daemonfile: generate token: %w", err)
	}
	return hex.EncodeToString(b), nil
}
