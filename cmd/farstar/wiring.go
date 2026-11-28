package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"farstar.sh/farstar/internal/cli"
	"farstar.sh/farstar/internal/control"
	"farstar.sh/farstar/internal/egress"
	"farstar.sh/farstar/internal/keyring"
	"farstar.sh/farstar/internal/secretstore"

	// Secret store drivers register themselves on import.
	_ "farstar.sh/farstar/internal/secretstore/vault"

	// Sandbox provider drivers register themselves on import.
	_ "farstar.sh/farstar/internal/provider/daytona"
	_ "farstar.sh/farstar/internal/provider/docker"
	_ "farstar.sh/farstar/internal/provider/e2b"
	_ "farstar.sh/farstar/internal/provider/host"
)

// encryptionKeyring loads FARSTAR_ENCRYPTION_KEYS (id:base64key entries,
// primary first) and the legacy single FARSTAR_ENCRYPTION_KEY.
func encryptionKeyring() (*keyring.Keyring, error) {
	return keyring.Parse(os.Getenv("FARSTAR_ENCRYPTION_KEYS"), os.Getenv("FARSTAR_ENCRYPTION_KEY"))
}

// secretStoreOptions is the operator's policy for tenants' external secret
// stores.
func secretStoreOptions() (secretstore.Options, error) {
	v := strings.TrimSpace(os.Getenv("FARSTAR_SECRET_STORE_ALLOW_PRIVATE"))
	if v == "" {
		return secretstore.Options{}, nil
	}
	allow, err := strconv.ParseBool(v)
	if err != nil {
		return secretstore.Options{}, errors.New("FARSTAR_SECRET_STORE_ALLOW_PRIVATE must be true or false")
	}
	return secretstore.Options{AllowPrivate: allow}, nil
}

func requireEnv(name string) (string, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return v, nil
}

// extraServices builds the control-plane and egress services.
func extraServices(ctx context.Context, enabled map[string]bool, addrs map[string]string, signing ed25519.PrivateKey, verify ed25519.PublicKey, log *slog.Logger) ([]service, error) {
	if !enabled[modeControl] && !enabled[modeEgress] {
		return nil, nil
	}
	dbURL, err := requireEnv("FARSTAR_DATABASE_URL")
	if err != nil {
		return nil, err
	}
	ring, err := encryptionKeyring()
	if err != nil {
		return nil, err
	}
	storeOpts, err := secretStoreOptions()
	if err != nil {
		return nil, err
	}

	var services []service
	var resolver egress.GrantResolver
	closeResolver := func() {}
	var cp *control.Server

	if enabled[modeControl] {
		relayURL, err := requireEnv("FARSTAR_RELAY_PUBLIC_URL")
		if err != nil {
			return nil, err
		}
		cp, err = control.New(ctx, control.Config{
			DatabaseURL:      dbURL,
			SigningKey:       signing,
			Keyring:          ring,
			SecretStores:     storeOpts,
			RelayPublicURL:   relayURL,
			EgressPublicURL:  os.Getenv("FARSTAR_EGRESS_PUBLIC_URL"),
			PreviewDomain:    os.Getenv("FARSTAR_PREVIEW_DOMAIN"),
			AgentDir:         envOr("FARSTAR_AGENT_DIR", "/usr/local/share/farstar/agents"),
			MachineProviders: strings.FieldsFunc(os.Getenv("FARSTAR_MACHINE_PROVIDERS"), func(r rune) bool { return r == ',' || r == ' ' }),
			BootstrapAPIKey:  os.Getenv("FARSTAR_BOOTSTRAP_API_KEY"),
			Logger:           log.With("mode", modeControl),
		})
		if err != nil {
			return nil, err
		}
		services = append(services, service{
			name:    modeControl,
			addr:    addrs[modeControl],
			handler: cp.Handler(),
			run:     cp.Run,
			close:   cp.Close,
		})
		resolver = cp.EgressResolver()
		if controlReady != nil {
			controlReady(cp)
		}
	}

	if enabled[modeEgress] {
		if resolver == nil {
			r, closeFn, err := control.NewEgressResolver(ctx, control.EgressResolverConfig{
				DatabaseURL: dbURL, Keyring: ring, SecretStores: storeOpts, Logger: log.With("mode", modeEgress),
			})
			if err != nil {
				return nil, err
			}
			resolver, closeResolver = r, closeFn
		}
		// A short cache keeps the proxy off the database for every request
		// of a busy sandbox; a revoked grant stops working within the TTL.
		cached := egress.NewCachedResolver(resolver, 5*time.Second)
		if cp != nil {
			// In one process a secret change reaches the proxy at once;
			// a separate egress process picks it up within the TTL.
			cp.OnGrantsChanged(cached.ForgetAll)
		}
		proxy := egress.New(egress.Config{
			PublicKeys: []ed25519.PublicKey{verify},
			Resolver:   cached,
			Logger:     log.With("mode", modeEgress),
		})
		services = append(services, service{
			name:    modeEgress,
			addr:    addrs[modeEgress],
			handler: proxy,
			close: func() {
				_ = proxy.Close()
				closeResolver()
			},
		})
	}
	return services, nil
}

// runClient runs the command-line client.
func runClient(ctx context.Context, args []string) int {
	return cli.Run(ctx, args, os.Stdin, os.Stdout, os.Stderr)
}
