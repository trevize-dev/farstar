// Package control is the Farstar control plane: it owns sandbox lifecycle and
// state.
//
// It serves the farstar.v1 API, places sandboxes on the tenants' own provider
// connections, installs the agent, and reconciles what the database says with
// what the providers have. Everything that matters is in Postgres, guarded by
// row locks, so several replicas can run side by side.
package control

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"

	"farstar.sh/farstar/gen/farstar/v1/farstarv1connect"
	"farstar.sh/farstar/internal/keyring"
	"farstar.sh/farstar/internal/secretstore"
)

// Config configures a Server.
type Config struct {
	// DatabaseURL is the Postgres connection string.
	DatabaseURL string
	// SigningKey signs sandbox tokens.
	SigningKey ed25519.PrivateKey
	// EncryptionKey is the 32-byte AES-256-GCM key for stored provider
	// credentials, secret values and grant CA keys. Ignored when Keyring
	// is set.
	EncryptionKey []byte
	// Keyring, when set, replaces EncryptionKey: several versioned keys,
	// the primary sealing new values (FARSTAR_ENCRYPTION_KEYS).
	Keyring *keyring.Keyring
	// SecretStores is the operator's policy for external secret stores.
	SecretStores secretstore.Options
	// RelayPublicURL is the relay address agents and clients dial.
	RelayPublicURL string
	// EgressPublicURL is the egress proxy address sandboxes use. It may be
	// empty: creating a sandbox with secrets is then rejected with
	// FAILED_PRECONDITION.
	EgressPublicURL string
	// PreviewDomain is the wildcard domain for preview URLs.
	PreviewDomain string
	// AgentDir holds farstar-agent-linux-amd64 and farstar-agent-linux-arm64.
	AgentDir string
	// MachineProviders lists the providers allowed among those that run
	// sandboxes on the server's own machine (see machineProviders). None
	// are allowed by default.
	MachineProviders []string
	// BootstrapAPIKey, when set, makes sure a tenant named "default" exists
	// and that this API key authenticates as it.
	BootstrapAPIKey string
	// Logger defaults to slog.Default.
	Logger *slog.Logger
}

// tuning holds the timeouts and limits of a Server. The defaults are set in
// defaultTuning; tests shorten them.
type tuning struct {
	// Deadlines of single provider calls.
	createTimeout   time.Duration
	getTimeout      time.Duration
	deleteTimeout   time.Duration
	execTimeout     time.Duration
	writeTimeout    time.Duration
	stopTimeout     time.Duration
	snapshotTimeout time.Duration

	// agentWait is how long to wait for the agent to reach the relay.
	agentWait time.Duration
	agentPoll time.Duration
	// stuckAfter is when a sandbox still PENDING or PROVISIONING is failed
	// by the reconciler. A create gives up on its own a little earlier.
	stuckAfter time.Duration

	breakerThreshold int
	breakerCooldown  time.Duration

	// maxInFlight caps concurrent provider calls per connection in this
	// process, including calls left behind after their deadline.
	maxInFlight int

	// cleanupGrace delays the background retry of a queued provider delete
	// so the code that queued it can try first.
	cleanupGrace time.Duration
	// cleanupRetry is the base of the linear back-off between retries.
	cleanupRetry time.Duration

	reconcileEvery time.Duration
	livenessEvery  time.Duration
	// idleCheckEvery is how often the agent of a sandbox with an auto-stop
	// session is asked about activity.
	idleCheckEvery time.Duration
	// poolBurst caps how many sandboxes one pass adds to a pool.
	poolBurst       int
	poolBackoff     time.Duration
	poolDefaultAge  time.Duration
	opLease         time.Duration
	userTokenTTL    time.Duration
	maxTokenTTL     time.Duration
	idempotencyPoll time.Duration

	// agentTokenTTL is the life of an agent token. tokenRenewBefore is how
	// long before its expiry the reconciler replaces it; within
	// tokenRenewUrgent of expiry, an agent that could not be reached through
	// the relay is restarted through the provider instead. tokenRetryEvery
	// spaces out attempts per sandbox.
	agentTokenTTL    time.Duration
	tokenRenewBefore time.Duration
	tokenRenewUrgent time.Duration
	tokenRetryEvery  time.Duration
	// grantTTL bounds the egress token and grant CA of a sandbox that has
	// no expiry of its own.
	grantTTL time.Duration
}

func defaultTuning() tuning {
	return tuning{
		createTimeout:   4 * time.Minute,
		getTimeout:      20 * time.Second,
		deleteTimeout:   45 * time.Second,
		execTimeout:     45 * time.Second,
		writeTimeout:    2 * time.Minute,
		stopTimeout:     2 * time.Minute,
		snapshotTimeout: 10 * time.Minute,

		agentWait:  90 * time.Second,
		agentPoll:  250 * time.Millisecond,
		stuckAfter: 15 * time.Minute,

		breakerThreshold: 3,
		breakerCooldown:  time.Minute,

		maxInFlight: 64,

		cleanupGrace: time.Minute,
		cleanupRetry: 30 * time.Second,

		reconcileEvery:  5 * time.Second,
		livenessEvery:   2 * time.Minute,
		idleCheckEvery:  30 * time.Second,
		poolBurst:       5,
		poolBackoff:     30 * time.Second,
		poolDefaultAge:  12 * time.Hour,
		opLease:         15 * time.Minute,
		userTokenTTL:    time.Hour,
		maxTokenTTL:     24 * time.Hour,
		idempotencyPoll: 200 * time.Millisecond,

		agentTokenTTL:    24 * time.Hour,
		tokenRenewBefore: 12 * time.Hour,
		tokenRenewUrgent: 2 * time.Hour,
		tokenRetryEvery:  5 * time.Minute,
		grantTTL:         10 * 365 * 24 * time.Hour,
	}
}

// Server is the control plane.
type Server struct {
	cfg   Config
	log   *slog.Logger
	store *store
	box   *sealer
	tune  tuning

	relayURL  *url.URL
	egressURL *url.URL // nil when no egress proxy is configured
	httpc     *http.Client
	handler   http.Handler

	drivers     driverCache
	authorities authorityCache
	refs        *refCache // external secret store values, in memory only
	// grantsChanged, when set, is called after a secret value changes, so
	// an egress cache in the same process forgets its grants.
	grantsChanged func()
	agents        agentCache
	stats         counters

	// publicPortRevoked, when set, is called with each revoked public
	// port label (public_ports.go).
	publicPortRevoked func(label string)

	// base is cancelled by Close. Work that must outlive the request that
	// started it (creating a sandbox) runs under it.
	base   context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// kick wakes the pool reconciler after a claim.
	kick chan struct{}
}

// counters count what bootstrap did, for logs and tests.
type counters struct {
	// agentUploads is how often an agent binary was uploaded to a sandbox.
	agentUploads atomic.Int64
	// agentReuses is how often the sandbox already had the right agent.
	agentReuses atomic.Int64
	// tokenPushes and tokenRestarts are how often an agent token was
	// renewed through the relay and by restarting the agent.
	tokenPushes   atomic.Int64
	tokenRestarts atomic.Int64
}

// defaultTenant is the tenant BootstrapAPIKey belongs to.
const defaultTenant = "default"

// New connects to Postgres, applies the embedded migrations and returns a
// Server. Call Run to start the reconciler and Close when done.
func New(ctx context.Context, cfg Config) (*Server, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if len(cfg.SigningKey) != ed25519.PrivateKeySize {
		return nil, errors.New("control: SigningKey must be an Ed25519 private key")
	}
	box, err := sealerFor(cfg.Keyring, cfg.EncryptionKey)
	if err != nil {
		return nil, err
	}
	relayURL, err := parseBaseURL("RelayPublicURL", cfg.RelayPublicURL)
	if err != nil {
		return nil, err
	}
	var egressURL *url.URL
	if cfg.EgressPublicURL != "" {
		if egressURL, err = parseBaseURL("EgressPublicURL", cfg.EgressPublicURL); err != nil {
			return nil, err
		}
	}
	if cfg.BootstrapAPIKey != "" && !strings.HasPrefix(cfg.BootstrapAPIKey, apiKeyPrefix) {
		return nil, fmt.Errorf("control: BootstrapAPIKey must start with %q", apiKeyPrefix)
	}

	db, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("control: database: %w", err)
	}
	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("control: %w", err)
	}

	base, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:       cfg,
		log:       cfg.Logger,
		store:     &store{db: db},
		box:       box,
		tune:      defaultTuning(),
		relayURL:  relayURL,
		egressURL: egressURL,
		httpc:     &http.Client{Timeout: 10 * time.Second},
		drivers:   driverCache{drivers: map[string]cachedDriver{}, slots: map[string]chan struct{}{}},
		base:      base,
		cancel:    cancel,
		kick:      make(chan struct{}, 1),
	}
	s.authorities.entries = map[string]cachedAuthority{}
	s.refs = newRefCache(cfg.SecretStores)
	if cfg.BootstrapAPIKey != "" {
		if err := s.store.ensureTenantKey(ctx, defaultTenant, hashAPIKey(cfg.BootstrapAPIKey)); err != nil {
			s.Close()
			return nil, fmt.Errorf("control: bootstrap tenant: %w", err)
		}
	}
	s.handler = s.buildHandler()
	return s, nil
}

func parseBaseURL(field, raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("control: %s must be an http(s) URL, got %q", field, raw)
	}
	return u, nil
}

// maxRequestBytes bounds one API request. Secrets and credentials are the
// largest legitimate payloads.
const maxRequestBytes = 4 << 20

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()
	// The error interceptor is outermost so it also sees what auth returns.
	// Connect reads the request before the interceptors run, so the size cap
	// is what protects the server from unauthenticated callers.
	opts := connect.WithHandlerOptions(
		connect.WithInterceptors(s.errorInterceptor(), s.authInterceptor()),
		connect.WithReadMaxBytes(maxRequestBytes),
	)
	mux.Handle(farstarv1connect.NewSandboxServiceHandler(sandboxAPI{s}, opts))
	mux.Handle(farstarv1connect.NewConnectionServiceHandler(connectionAPI{s}, opts))
	mux.Handle(farstarv1connect.NewSecretServiceHandler(secretAPI{s}, opts))
	mux.Handle(farstarv1connect.NewSecretStoreServiceHandler(storeAPI{s}, opts))
	mux.Handle(farstarv1connect.NewPoolServiceHandler(poolAPI{s}, opts))
	mux.Handle(farstarv1connect.NewUsageServiceHandler(usageAPI{s}, opts))
	mux.Handle(farstarv1connect.NewSessionServiceHandler(sessionAPI{s}, opts))
	mux.Handle(farstarv1connect.NewEnvironmentServiceHandler(environmentAPI{s}, opts))
	mux.Handle(farstarv1connect.NewPublicPortServiceHandler(publicPortAPI{s}, opts))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.store.db.Ping(ctx); err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	return http.MaxBytesHandler(mux, maxRequestBytes)
}

// Handler serves the Connect services of farstar.v1 and GET /healthz.
func (s *Server) Handler() http.Handler { return s.handler }

// Run runs the reconciler loops and blocks until ctx is done. It is safe to
// call on every replica.
func (s *Server) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	loop := func(name string, wake <-chan struct{}, fn func(context.Context) error) {
		wg.Go(func() {
			t := time.NewTicker(s.tune.reconcileEvery)
			defer t.Stop()
			for {
				if err := fn(ctx); err != nil && ctx.Err() == nil {
					s.log.Error("reconciler pass failed", "loop", name, "error", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				case <-wake:
				}
			}
		})
	}
	// Separate loops, so a slow provider in one kind of work does not hold
	// up the others.
	loop("expiry", nil, s.reapExpired)
	loop("stuck", nil, s.failStuck)
	loop("cleanup", nil, s.retryCleanups)
	loop("pools", s.kick, s.reconcilePools)
	loop("liveness", nil, s.checkLiveness)
	loop("tokens", nil, s.renewTokens)
	loop("idle", nil, s.stopIdle)
	wg.Wait()
	return ctx.Err()
}

// Close stops background work, waits for sandboxes that are being created to
// be failed and cleaned up, and closes the database pool.
func (s *Server) Close() {
	s.cancel()
	s.wg.Wait()
	s.store.db.Close()
}

// spawn runs fn in the background under the server's lifetime.
func (s *Server) spawn(fn func(ctx context.Context)) {
	s.wg.Go(func() { fn(s.base) })
}

// CreateTenant creates a tenant and returns its API key. The key is shown
// once: only its hash is stored.
func (s *Server) CreateTenant(ctx context.Context, name string) (apiKey string, err error) {
	name = strings.TrimSpace(name)
	if !validName(name) {
		return "", fmt.Errorf("control: tenant name %q must be 1-63 characters of a-z, A-Z, 0-9, '.', '_' or '-'", name)
	}
	apiKey = newAPIKey()
	if err := s.store.createTenant(ctx, name, hashAPIKey(apiKey)); err != nil {
		if isUniqueViolation(err) {
			return "", fmt.Errorf("control: tenant %q already exists", name)
		}
		return "", err
	}
	return apiKey, nil
}
