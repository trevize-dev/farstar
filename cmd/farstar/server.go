package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"farstar.sh/farstar/internal/relay"
	"farstar.sh/farstar/internal/token"
)

const (
	modeControl = "control"
	modeRelay   = "relay"
	modeEgress  = "egress"
)

func modes() (map[string]bool, error) {
	out := map[string]bool{}
	for _, m := range strings.Split(envOr("FARSTAR_MODES", "control,relay,egress"), ",") {
		m = strings.TrimSpace(m)
		switch m {
		case modeControl, modeRelay, modeEgress:
			out[m] = true
		case "":
		default:
			return nil, fmt.Errorf("FARSTAR_MODES: unknown mode %q", m)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("FARSTAR_MODES is empty")
	}
	return out, nil
}

// loadAddrs returns the listen address of every enabled mode.
func loadAddrs() (map[string]string, error) {
	enabled, err := modes()
	if err != nil {
		return nil, err
	}
	all := map[string]string{
		modeControl: envOr("FARSTAR_CONTROL_ADDR", ":8080"),
		modeRelay:   envOr("FARSTAR_RELAY_ADDR", ":8081"),
		modeEgress:  envOr("FARSTAR_EGRESS_ADDR", ":8082"),
	}
	out := map[string]string{}
	for m := range enabled {
		out[m] = all[m]
	}
	return out, nil
}

// splitAddrs splits a comma-separated list of listen addresses.
func splitAddrs(addrs string) []string {
	var out []string
	for _, a := range strings.Split(addrs, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// localAddr turns a listen address such as ":8081" into one to connect to.
// Of a list, the first address is used.
func localAddr(addr string) string {
	if all := splitAddrs(addr); len(all) > 0 {
		addr = all[0]
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// keys loads the signing and verification keys. The verify key is derived
// from the signing key when only the latter is set.
func keys(needSigning bool) (ed25519.PrivateKey, ed25519.PublicKey, error) {
	var priv ed25519.PrivateKey
	if s := os.Getenv("FARSTAR_SIGNING_KEY"); s != "" {
		k, err := token.ParsePrivateKey(s)
		if err != nil {
			return nil, nil, fmt.Errorf("FARSTAR_SIGNING_KEY: %w", err)
		}
		priv = k
	} else if needSigning {
		return nil, nil, errors.New("FARSTAR_SIGNING_KEY is required for the control mode")
	}
	if s := os.Getenv("FARSTAR_VERIFY_KEY"); s != "" {
		pub, err := token.ParsePublicKey(s)
		if err != nil {
			return nil, nil, fmt.Errorf("FARSTAR_VERIFY_KEY: %w", err)
		}
		if priv != nil && !pub.Equal(priv.Public()) {
			return nil, nil, errors.New("FARSTAR_VERIFY_KEY does not match FARSTAR_SIGNING_KEY")
		}
		return priv, pub, nil
	}
	if priv == nil {
		return nil, nil, errors.New("FARSTAR_VERIFY_KEY is required")
	}
	pub, _ := priv.Public().(ed25519.PublicKey)
	return priv, pub, nil
}

// relayPeerKey loads FARSTAR_RELAY_PEER_KEY, the key relay replicas share to
// sign the requests they forward to each other. It is required when
// FARSTAR_RELAY_PEER_DNS is set.
func relayPeerKey() ([]byte, error) {
	s := strings.TrimSpace(os.Getenv("FARSTAR_RELAY_PEER_KEY"))
	if s == "" {
		if os.Getenv("FARSTAR_RELAY_PEER_DNS") != "" {
			return nil, errors.New("FARSTAR_RELAY_PEER_KEY is required when FARSTAR_RELAY_PEER_DNS is set")
		}
		return nil, nil
	}
	k, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		if k, err = base64.RawStdEncoding.DecodeString(s); err != nil {
			return nil, errors.New("FARSTAR_RELAY_PEER_KEY must be base64")
		}
	}
	if len(k) < relay.MinPeerKeyBytes {
		return nil, fmt.Errorf("FARSTAR_RELAY_PEER_KEY must be at least %d bytes", relay.MinPeerKeyBytes)
	}
	return k, nil
}

// peerResolver discovers the other relay replicas by resolving one DNS name
// that lists them all: a Kubernetes headless Service, or "<app>.internal" on
// Fly. It returns nil when no name is configured.
func peerResolver(relayAddr string, log *slog.Logger) func(context.Context) []string {
	name := os.Getenv("FARSTAR_RELAY_PEER_DNS")
	if name == "" {
		return nil
	}
	_, port, err := net.SplitHostPort(localAddr(relayAddr))
	if err != nil {
		port = "8081"
	}
	var (
		mu      sync.Mutex
		cached  []string
		expires time.Time
	)
	return func(ctx context.Context) []string {
		mu.Lock()
		defer mu.Unlock()
		if time.Now().Before(expires) {
			return cached
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, name)
		if err != nil {
			log.Warn("relay peer lookup failed", "name", name, "error", err)
			return cached
		}
		self := map[string]bool{}
		if addrs, err := net.InterfaceAddrs(); err == nil {
			for _, a := range addrs {
				if ipn, ok := a.(*net.IPNet); ok {
					self[ipn.IP.String()] = true
				}
			}
		}
		cached = cached[:0:0]
		for _, ip := range ips {
			if !self[ip.IP.String()] {
				cached = append(cached, "http://"+net.JoinHostPort(ip.IP.String(), port))
			}
		}
		expires = time.Now().Add(5 * time.Second)
		return cached
	}
}

// service is one listener of the server process.
type service struct {
	name    string
	addr    string
	handler http.Handler
	// serve and shutdown, when set, replace the default http.Server built
	// around handler: the egress proxy brings its own, with tighter limits.
	// serve may be called for several listeners and returns nil once
	// shutdown has run.
	serve    func(ln net.Listener) error
	shutdown func(ctx context.Context) error
	// run is an optional background loop that lives as long as the server.
	run func(ctx context.Context) error
	// close releases resources after the listener has stopped and run has
	// returned.
	close func()
}

// closeServices releases the services in reverse order, so a service is
// closed before the ones it was built from (egress before the control plane
// whose database pool it shares).
func closeServices(services []service) {
	for i := len(services) - 1; i >= 0; i-- {
		if services[i].close != nil {
			services[i].close()
		}
	}
}

// serveFuncs returns how a service serves a listener and shuts down.
func (svc *service) serveFuncs() (func(net.Listener) error, func(context.Context) error) {
	if svc.serve != nil && svc.shutdown != nil {
		return svc.serve, svc.shutdown
	}
	srv := &http.Server{Handler: svc.handler, ReadHeaderTimeout: 30 * time.Second}
	return func(ln net.Listener) error {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}, srv.Shutdown
}

// shutdownTimeout bounds how long the server waits for in-flight requests and
// tunnels when it stops.
var shutdownTimeout = 20 * time.Second

func runServer(ctx context.Context, log *slog.Logger) error {
	enabled, err := modes()
	if err != nil {
		return err
	}
	addrs, err := loadAddrs()
	if err != nil {
		return err
	}
	signing, verify, err := keys(enabled[modeControl])
	if err != nil {
		return err
	}

	var services []service
	pp := &publicPorts{}
	tp := &tenantPolicy{}
	gs := &gates{}
	// After every service is closed: the standalone gate flushes its last
	// counts into the database.
	defer gs.closeAll()
	if enabled[modeRelay] {
		peerKey, err := relayPeerKey()
		if err != nil {
			closeServices(services)
			return err
		}
		rcfg := relay.Config{
			PublicKey:     verify,
			PreviewDomain: os.Getenv("FARSTAR_PREVIEW_DOMAIN"),
			Peers:         peerResolver(addrs[modeRelay], log),
			PeerKey:       peerKey,
			Logger:        log.With("mode", modeRelay),
			PublicPorts:   pp,
			Tenants:       tp,
		}
		if err := rcfg.Validate(); err != nil {
			closeServices(services)
			return err
		}
		rl := relay.New(rcfg)
		bindPublicPorts(pp, rl, tp)
		services = append(services, service{name: modeRelay, addr: addrs[modeRelay], handler: rl, close: rl.Close})
	}
	more, err := extraServices(ctx, enabled, addrs, signing, verify, log, gs)
	if err != nil {
		closeServices(services)
		return err
	}
	services = append(services, more...)
	if enabled[modeRelay] {
		closePublic := bindStandalonePublicPorts(ctx, pp, log.With("mode", modeRelay))
		defer closePublic()
		bindStandaloneTenants(ctx, tp, gs, log.With("mode", modeRelay))
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Bind every listener before serving on any, so a failed bind can
	// release everything that was set up.
	listeners := make([][]net.Listener, len(services))
	for i := range services {
		// An address may be a comma-separated list: one server listens on
		// each, such as loopback plus the Docker bridge for local mode.
		for _, addr := range splitAddrs(services[i].addr) {
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				for _, lns := range listeners {
					for _, l := range lns {
						_ = l.Close()
					}
				}
				closeServices(services)
				return fmt.Errorf("%s: %w", services[i].name, err)
			}
			listeners[i] = append(listeners[i], ln)
		}
	}

	errc := make(chan error, 8*len(services))
	var shutdowns []func(context.Context) error
	var runs sync.WaitGroup
	for i := range services {
		svc := &services[i]
		serve, shutdown := svc.serveFuncs()
		shutdowns = append(shutdowns, shutdown)
		for _, ln := range listeners[i] {
			log.Info("listening", "mode", svc.name, "addr", ln.Addr().String(), "version", version)
			go func() {
				if err := serve(ln); err != nil {
					errc <- fmt.Errorf("%s: %w", svc.name, err)
				}
			}()
		}
		if svc.run != nil {
			runs.Go(func() {
				if err := svc.run(ctx); err != nil && !errors.Is(err, context.Canceled) {
					errc <- fmt.Errorf("%s: %w", svc.name, err)
				}
			})
		}
	}

	// The standalone gate's flush loop, when this process has one.
	runs.Go(func() { gs.run(ctx) })

	var runErr error
	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case runErr = <-errc:
		cancel()
	}
	// Stop accepting and let in-flight requests finish, on every listener at
	// once so one slow service does not use up the others' time.
	shutdownCtx, stop := context.WithTimeout(context.Background(), shutdownTimeout)
	defer stop()
	var down sync.WaitGroup
	for _, shutdown := range shutdowns {
		down.Go(func() { _ = shutdown(shutdownCtx) })
	}
	down.Wait()
	// The background loops use the database: wait for them before any
	// service closes it. Then drop tunnels so agents reconnect elsewhere.
	cancel()
	runs.Wait()
	closeServices(services)
	return runErr
}
