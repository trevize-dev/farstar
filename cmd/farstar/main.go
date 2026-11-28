// Command farstar is the Farstar server and command-line client in one
// binary. "farstar server" runs the control plane, relay and egress proxy;
// every other command is the client.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"farstar.sh/farstar/internal/token"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:]))
}

func run(ctx context.Context, args []string) int {
	cmd := ""
	if len(args) > 0 {
		cmd = args[0]
	}
	var err error
	switch cmd {
	case "server":
		if len(args) > 1 {
			err = serverCommand(ctx, args[1:])
		} else {
			err = runServer(ctx, newLogger())
		}
	case "keygen":
		err = keygen()
	case "token":
		err = mintToken(args[1:])
	case "healthcheck":
		err = healthcheck(ctx)
	case "version", "--version":
		fmt.Println(version)
	default:
		return runClient(ctx, args)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "farstar:", err)
		return 1
	}
	return 0
}

func newLogger() *slog.Logger {
	var level slog.Level
	if err := level.UnmarshalText([]byte(envOr("FARSTAR_LOG_LEVEL", "info"))); err != nil {
		level = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

func envOr(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

// keygen prints a fresh set of server keys as environment assignments, ready
// to paste into an env file.
func keygen() error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	fmt.Printf("FARSTAR_SIGNING_KEY=%s\n", token.EncodeKey(priv.Seed()))
	fmt.Printf("FARSTAR_VERIFY_KEY=%s\n", token.EncodeKey(pub))
	fmt.Printf("FARSTAR_ENCRYPTION_KEYS=%s\n", newEncryptionKeyEntry())
	return nil
}

// mintToken signs a sandbox token with FARSTAR_SIGNING_KEY. It is an operator
// tool for running a relay without a control plane.
func mintToken(args []string) error {
	fs := flag.NewFlagSet("token", flag.ContinueOnError)
	sandbox := fs.String("sandbox", "", "sandbox ID the token is bound to")
	scopes := fs.String("scopes", "exec,files,ports", "comma-separated scopes: agent, exec, files, ports, egress")
	ttl := fs.Duration("ttl", time.Hour, "how long the token is valid")
	if err := fs.Parse(args); err != nil {
		return err
	}
	key, err := token.ParsePrivateKey(os.Getenv("FARSTAR_SIGNING_KEY"))
	if err != nil {
		return fmt.Errorf("FARSTAR_SIGNING_KEY: %w", err)
	}
	tok, err := token.Sign(key, token.Claims{
		Sandbox: *sandbox,
		Scopes:  strings.Split(*scopes, ","),
		Expires: time.Now().Add(*ttl).Unix(),
	})
	if err != nil {
		return err
	}
	fmt.Println(tok)
	return nil
}

// healthcheck probes /healthz on every mode this process is configured to
// run, so container health checks need no extra tools in the image.
func healthcheck(ctx context.Context) error {
	cfg, err := loadAddrs()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for mode, addr := range cfg {
		url := "http://" + localAddr(addr) + "/healthz"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return fmt.Errorf("%s: %w", mode, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s: %s", mode, resp.Status)
		}
	}
	return nil
}
