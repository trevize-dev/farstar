package main

import (
	"context"
	"io"
	"log/slog"
	"os"

	"farstar.sh/farstar/internal/cli"
	"farstar.sh/farstar/internal/local"
)

func init() {
	// The client starts and runs the local server through this hook, so
	// "farstar local serve" is the very same server as "farstar server".
	cli.LocalServe = localServe
}

// localServe runs local mode in the foreground: an embedded Postgres and the
// three server modes, configured from the generated state (docs/local.md).
func localServe(ctx context.Context) error {
	l, err := local.DefaultLayout()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(l.LogDir(), 0o700); err != nil {
		return err
	}
	// Under "farstar local start" stderr already is the log file; in the
	// foreground (systemd, debugging) log to both.
	var w io.Writer = os.Stderr
	if os.Getenv(local.EnvDetached) == "" {
		f, err := os.OpenFile(l.ServerLog(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		w = io.MultiWriter(os.Stderr, f)
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(envOr("FARSTAR_LOG_LEVEL", "info"))); err != nil {
		level = slog.LevelInfo
	}
	log := slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level}))
	return local.Serve(ctx, local.ServeOptions{
		Layout: l,
		Log:    log,
		Run: func(ctx context.Context, env map[string]string) error {
			// Settings that would contradict the generated ones.
			for _, k := range []string{"FARSTAR_VERIFY_KEY", "FARSTAR_RELAY_PEER_DNS", "FARSTAR_PREVIEW_DOMAIN"} {
				_ = os.Unsetenv(k)
			}
			// Local mode talks to services on this machine and its
			// network, such as a self-hosted Daytona: allow provider
			// addresses there unless the operator said otherwise.
			if _, set := env["FARSTAR_PROVIDER_ALLOW_PRIVATE"]; !set && os.Getenv("FARSTAR_PROVIDER_ALLOW_PRIVATE") == "" {
				env["FARSTAR_PROVIDER_ALLOW_PRIVATE"] = "true"
			}
			for k, v := range env {
				if err := os.Setenv(k, v); err != nil {
					return err
				}
			}
			return runServer(ctx, log)
		},
	})
}
