// Command farstar-agent runs inside a sandbox. It dials out to a Farstar relay
// and serves commands, files, terminals and port forwarding over that
// connection. The control plane installs and starts it; it is configured
// through FARSTAR_RELAY_URL and FARSTAR_TOKEN_FILE, a file holding its token
// that it deletes at startup (FARSTAR_TOKEN, the token itself, is still read
// for agents started by older control planes).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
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
	// Take the token before anything is started, so commands run in the
	// sandbox do not inherit the agent's credential.
	tok, err := agent.StartupToken(log)
	if err != nil {
		log.Error("agent token", "error", err)
		os.Exit(1)
	}
	// Supervised processes and hold files live next to the binary
	// (/tmp/.farstar in a sandbox), which survives a stop and start.
	stateDir := os.Getenv("FARSTAR_STATE_DIR")
	if stateDir == "" {
		if exe, err := os.Executable(); err == nil {
			stateDir = filepath.Dir(exe)
		}
	}
	// A bad setting must not keep the agent from connecting: the sandbox
	// would be unreachable. It falls back to the default.
	maxUpload, err := maxUploadBytes()
	if err != nil {
		log.Warn("ignoring FARSTAR_AGENT_MAX_UPLOAD_BYTES", "error", err, "using", agent.DefaultMaxUpload)
	}
	err = agent.Run(ctx, agent.Config{
		RelayURL:       os.Getenv("FARSTAR_RELAY_URL"),
		Token:          tok,
		Version:        version,
		Logger:         log,
		StateDir:       stateDir,
		MaxUploadBytes: maxUpload,
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Error("agent stopped", "error", err)
		os.Exit(1)
	}
}

// maxUploadBytes reads FARSTAR_AGENT_MAX_UPLOAD_BYTES, the largest file the
// agent accepts through PUT /v1/files. Unset means agent.DefaultMaxUpload.
func maxUploadBytes() (int64, error) {
	v := os.Getenv("FARSTAR_AGENT_MAX_UPLOAD_BYTES")
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("must be a positive number of bytes, got %q", v)
	}
	return n, nil
}
