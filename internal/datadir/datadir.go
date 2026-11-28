// Package datadir locates the directory where Farstar keeps local state on
// this machine: keys, the embedded database, logs and host sandboxes.
package datadir

import (
	"fmt"
	"os"
	"path/filepath"
)

// EnvLocalDir overrides the state directory. Tests and people who run more
// than one local server on a machine set it.
const EnvLocalDir = "FARSTAR_LOCAL_DIR"

// Dir returns FARSTAR_LOCAL_DIR when set, else $XDG_DATA_HOME/farstar, else
// ~/.local/share/farstar. macOS uses the same XDG convention as the CLI
// config (~/.config/farstar), not ~/Library.
func Dir() (string, error) {
	if d := os.Getenv(EnvLocalDir); d != "" {
		if !filepath.IsAbs(d) {
			return "", fmt.Errorf("%s must be an absolute path, got %q", EnvLocalDir, d)
		}
		return filepath.Clean(d), nil
	}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" && filepath.IsAbs(d) {
		return filepath.Join(d, "farstar"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot find the home directory: %w", err)
	}
	return filepath.Join(home, ".local", "share", "farstar"), nil
}
