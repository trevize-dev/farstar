package agent

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"syscall"
)

// Environment variables the agent reads its token from.
const (
	// TokenFileEnv names a file that holds the agent token. The bootstrap
	// writes it with mode 0600; the agent reads and deletes it at startup,
	// so the token is in no file, environment or command line once the
	// agent runs.
	TokenFileEnv = "FARSTAR_TOKEN_FILE"
	// TokenEnv holds the token itself. Control planes before
	// TokenFileEnv started the agent this way, and sandboxes and pools
	// started by them still do. The value stays readable in the agent's
	// initial environment for the life of the process, so the bootstrap no
	// longer sets it.
	TokenEnv = "FARSTAR_TOKEN"
)

// maxTokenFile bounds the token file. Tokens are a few hundred bytes.
const maxTokenFile = 64 << 10

// StartupToken returns the agent token the bootstrap left for this process:
// the contents of the file TokenFileEnv names, which it deletes, or else the
// value of TokenEnv. It removes both variables from the environment, so
// processes the agent starts do not inherit them.
//
// The file is deleted even when it cannot be read. A symbolic link is
// refused, not followed. A file that cannot be deleted is logged to log, not
// an error: the agent would otherwise leave the sandbox unreachable.
func StartupToken(log *slog.Logger) (string, error) {
	path := os.Getenv(TokenFileEnv)
	legacy := os.Getenv(TokenEnv)
	_ = os.Unsetenv(TokenFileEnv)
	_ = os.Unsetenv(TokenEnv)
	if path == "" {
		return strings.TrimSpace(legacy), nil
	}
	tok, err := readTokenFile(path)
	if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) && log != nil {
		log.Warn("could not delete the token file", "path", path, "error", rmErr)
	}
	if err != nil {
		return "", err
	}
	if tok == "" {
		return "", fmt.Errorf("token file %s is empty", path)
	}
	return tok, nil
}

func readTokenFile(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", fmt.Errorf("read token file: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("read token file: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("token file %s is not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxTokenFile+1))
	if err != nil {
		return "", fmt.Errorf("read token file: %w", err)
	}
	if len(b) > maxTokenFile {
		return "", fmt.Errorf("token file %s is too large", path)
	}
	return strings.TrimSpace(string(b)), nil
}
