// Package agent is the Farstar in-sandbox agent.
//
// The agent dials out to a relay and serves exec, files, terminals and port
// forwarding over that tunnel. It is what makes those features work the same
// way on every sandbox provider.
package agent

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"farstar.sh/farstar/internal/tunnel"
)

// Tunnel classes. The agent keeps one connection per class so that bulk data
// (port forwards, desktop video) cannot delay commands and terminals.
const (
	ClassControl = "control"
	ClassData    = "data"
)

// Config configures Run.
type Config struct {
	// RelayURL is the relay's base URL.
	RelayURL string
	// Token is a sandbox token with the agent scope.
	Token string
	// Version is reported by /v1/info.
	Version string
	// Logger defaults to slog.Default.
	Logger *slog.Logger
	// StateDir is where the agent keeps supervised process records and
	// logs, and where workloads drop keep-alive hold files (StateDir/holds).
	// Empty keeps nothing: supervised processes then end with the agent.
	StateDir string
	// MaxUploadBytes is the largest file PUT /v1/files accepts. Zero means
	// DefaultMaxUpload.
	MaxUploadBytes int64
}

// Run keeps the agent connected to the relay until ctx is cancelled,
// reconnecting with backoff when a connection drops.
func Run(ctx context.Context, cfg Config) error {
	if cfg.RelayURL == "" || cfg.Token == "" {
		return errors.New("agent: relay URL and token are required")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	st := newState(cfg.Token, cfg.Logger)
	sup, err := newSupervisor(cfg.StateDir, cfg.Logger)
	if err != nil {
		return err
	}
	defer sup.shutdown()
	sup.load()
	holds := ""
	if cfg.StateDir != "" {
		holds = filepath.Join(cfg.StateDir, "holds")
		_ = os.MkdirAll(holds, 0o777)
	}
	h, closeHandler := newHandler(cfg.Version, st, newActivity(holds), sup, cfg.MaxUploadBytes)
	// The desktop's processes end with the agent.
	defer closeHandler()
	var wg sync.WaitGroup
	for _, class := range []string{ClassControl, ClassData} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			connectLoop(ctx, cfg, st, class, h)
		}()
	}
	wg.Wait()
	st.catchUp.Wait()
	return ctx.Err()
}

func connectLoop(ctx context.Context, cfg Config, st *state, class string, h http.Handler) {
	const maxBackoff = 15 * time.Second
	backoff := 250 * time.Millisecond
	log := cfg.Logger.With("class", class)
	for ctx.Err() == nil {
		started := time.Now()
		err := serveOnce(ctx, cfg, st, class, h)
		if ctx.Err() != nil {
			return
		}
		// A connection that stayed up for a while was healthy; start the
		// backoff over so a relay restart reconnects quickly.
		if time.Since(started) > 30*time.Second {
			backoff = 250 * time.Millisecond
		}
		log.Warn("relay connection lost, reconnecting", "error", err, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func serveOnce(ctx context.Context, cfg Config, st *state, class string, h http.Handler) error {
	dialCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	url := strings.TrimRight(cfg.RelayURL, "/") + "/agent/connect?class=" + class
	// Always the current token: it may have been replaced since the last
	// connection (see token.go).
	tok := st.currentToken()
	sess, err := tunnel.Dial(dialCtx, url, http.Header{"Authorization": {"Bearer " + tok}})
	if err != nil {
		return err
	}
	st.addTunnel(class, sess, tok)
	defer st.removeTunnel(class, sess)
	cfg.Logger.Info("connected to relay", "class", class)
	stop := context.AfterFunc(ctx, func() { _ = sess.Close() })
	defer stop()
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second}
	err = srv.Serve(sess)
	_ = sess.Close()
	return err
}
