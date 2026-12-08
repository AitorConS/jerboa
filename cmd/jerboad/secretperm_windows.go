package main

import (
	"fmt"
	"os"

	"github.com/AitorConS/jerboa/internal/api"
)

// secretExposed reports why a secret file can be read by other local users,
// or "" when it cannot. Windows has no permission bits (Go synthesizes a
// file's mode from its read-only attribute), so the question goes to the
// file's ACL: anything granted to someone other than the user, SYSTEM and
// Administrators, inherited or not, exposes the secret.
func secretExposed(path string, _ os.FileInfo) (string, error) {
	others, err := api.AdmitsOthers(path)
	if err != nil {
		return "", err
	}
	if !others {
		return "", nil
	}
	return fmt.Sprintf("its ACL admits other users; keep it under %%USERPROFILE%%, or close it with: icacls %q /inheritance:r /grant:r \"%%USERNAME%%:F\"", path), nil
}
