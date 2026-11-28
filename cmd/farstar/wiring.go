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
	"farstar.sh/farstar/internal/provider"
	"farstar.sh/farstar/internal/secretstore"

	// Secret store drivers register themselves on import.
	_ "farstar.sh/farstar/internal/secretstore/vault"

	// Sandbox provider drivers register themselves on import.
	_ "farstar.sh/farstar/internal/provider/boat"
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

// boolEnv reads an optional true/false setting.
func boolEnv(name string) (bool, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false", name)
	}
	return b, nil
}

func requireEnv(name string) (string, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return v, nil
}

// extraServices builds the control-plane and egress services.
func extraServices(ctx context.Context, enabled map[string]bool, addrs map[string]string, signing ed25519.PrivateKey, verify ed25519.PublicKey, log *slog.Logger, gs *gates) ([]service, error) {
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
	// On a failure part-way, release what was already built.
	ok := false
	defer func() {
		if !ok {
			closeServices(services)
		}
	}()

	if enabled[modeControl] {
		relayURL, err := requireEnv("FARSTAR_RELAY_PUBLIC_URL")
		if err != nil {
			return nil, err
		}
		allowPrivateProviders, err := boolEnv("FARSTAR_PROVIDER_ALLOW_PRIVATE")
		if err != nil {
			return nil, err
		}
		limits, err := serverLimits()
		if err != nil {
			return nil, err
		}
		proxyHeader, proxyHops, err := trustedProxy()
		if err != nil {
			return nil, err
		}
		// Driver HTTP clients check every dialled address too, so a name
		// that resolves to a private address after it was saved is refused.
		provider.GuardPrivateAddresses(!allowPrivateProviders)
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
			PublicURL:        strings.TrimSpace(os.Getenv("FARSTAR_PUBLIC_URL")),
			Boat:             boatConfig(),
			Limits:           limits,
			Logger:           log.With("mode", modeControl),

			TrustedProxyHeader: proxyHeader,
			TrustedProxyHops:   proxyHops,

			// Provider connections on loopback and private networks.
			AllowPrivateProviderURLs: allowPrivateProviders,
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
		var gate *control.TenantGate
		if cp != nil {
			gate = cp.TenantGate()
		} else {
			// Shared with a relay in this process, if any.
			if gate, err = gs.standalone(ctx, dbURL, log.With("mode", modeEgress)); err != nil {
				return nil, err
			}
		}
		if resolver == nil {
			r, closeFn, err := control.NewEgressResolver(ctx, control.EgressResolverConfig{
				DatabaseURL: dbURL, Keyring: ring, SecretStores: storeOpts, Logger: log.With("mode", modeEgress), Gate: gate,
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
			Meter:      gate.EgressMeter(),
		})
		services = append(services, service{
			name:    modeEgress,
			addr:    addrs[modeEgress],
			handler: proxy,
			// The proxy's own server keeps its short header timeout, small
			// header limit and idle timeout, and its Shutdown drains open
			// CONNECT tunnels.
			serve:    proxy.Serve,
			shutdown: proxy.Shutdown,
			close: func() {
				_ = proxy.Close()
				closeResolver()
			},
		})
	}
	ok = true
	return services, nil
}

// runClient runs the command-line client.
func runClient(ctx context.Context, args []string) int {
	return cli.Run(ctx, args, os.Stdin, os.Stdout, os.Stderr)
}
