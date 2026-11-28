// Command farstar-agent runs inside a sandbox. It dials out to a Farstar relay
// and serves commands, files, terminals and port forwarding over that
// connection. The control plane installs and starts it; it is configured
// through FARSTAR_RELAY_URL and FARSTAR_TOKEN.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"farstar.sh/farstar/internal/agent"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Println(version)
		return
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Take the token out of the environment before anything is started, so
	// commands run in the sandbox do not inherit the agent's credential.
	tok := os.Getenv("FARSTAR_TOKEN")
	_ = os.Unsetenv("FARSTAR_TOKEN")
	// Supervised processes and hold files live next to the binary
	// (/tmp/.farstar in a sandbox), which survives a stop and start.
	stateDir := os.Getenv("FARSTAR_STATE_DIR")
	if stateDir == "" {
		if exe, err := os.Executable(); err == nil {
			stateDir = filepath.Dir(exe)
		}
	}
	err := agent.Run(ctx, agent.Config{
		RelayURL: os.Getenv("FARSTAR_RELAY_URL"),
		Token:    tok,
		Version:  version,
		Logger:   log,
		StateDir: stateDir,
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Error("agent stopped", "error", err)
		os.Exit(1)
	}
}
