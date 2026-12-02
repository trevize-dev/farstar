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
	"net/netip"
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
	// AllowPrivateProviderURLs lets tenants point provider connections
	// (api_url, domain) at loopback and private addresses, and use plain
	// http for them. Link-local addresses stay refused. Local mode turns it
	// on (FARSTAR_PROVIDER_ALLOW_PRIVATE).
	AllowPrivateProviderURLs bool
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
	// PublicURL is the control plane's public origin (FARSTAR_PUBLIC_URL).
	// Sign-in builds its OAuth redirect URI from it.
	PublicURL string
	// Boat configures sign-in with boat (signin.go). Off without a client
	// ID.
	Boat BoatConfig
	// Limits are the server-wide defaults of the per-tenant limits
	// (limits.go); a limit it does not name keeps its built-in default.
	Limits Limits
	// TrustedProxyHeader names the header a proxy in front of the control
	// plane puts the client's address in, such as "Fly-Client-IP" or
	// "X-Forwarded-For" (clientip.go). Empty: the socket address is the
	// client's. Never set it unless every request comes through that proxy.
	TrustedProxyHeader string
	// TrustedProxyHops is, for X-Forwarded-For, how many proxies in front
	// of the control plane append to the header; the client address is the
	// one that many entries from the right. Zero means 1.
	TrustedProxyHops int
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
	// dormantCheckEvery is how often an awake control plane checks whether
	// it can go dormant (dormancy.go); zero keeps it awake.
	// dormantWakeEvery is the longest it stays dormant without a reason.
	dormantCheckEvery time.Duration
	dormantWakeEvery  time.Duration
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

	// tokenRefreshMargin: an OAuth access token with less life left than
	// this is refreshed before use. refreshTimeout bounds one refresh,
	// including the wait for another replica's refresh of the same
	// connection.
	tokenRefreshMargin time.Duration
	refreshTimeout     time.Duration
	// signInTTL bounds a sign-in between start and callback; codeTTL the
	// life of the code handed to the caller.
	signInTTL time.Duration
	codeTTL   time.Duration
	// authRate is how many sign-in requests one IP may make per minute.
	authRate int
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

		reconcileEvery: 5 * time.Second,
		livenessEvery:  2 * time.Minute,

		dormantCheckEvery: time.Minute,
		dormantWakeEvery:  time.Hour,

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

		tokenRefreshMargin: 2 * time.Minute,
		refreshTimeout:     90 * time.Second,
		signInTTL:          10 * time.Minute,
		codeTTL:            5 * time.Minute,
		authRate:           30,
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

	drivers   driverCache
	refreshes refreshLocks
	// boat is nil unless sign-in with boat is configured.
	boat        *boatClient
	publicURL   string
	boatName    string // the driver name of boat connections
	authLimiter *ipLimiter
	authorities authorityCache
	refs        *refCache // external secret store values, in memory only
	// grantsChanged, when set, is called after a secret value changes, so
	// an egress cache in the same process forgets its grants.
	grantsChanged func()
	agents        agentCache
	stats         counters

	// limits are the server-wide defaults (Config.Limits over the built-in
	// ones); rates is the API rate limiter; gate the tenant gate of the
	// relay and egress proxy in this process, and of the egress resolver.
	limits         Limits
	rates          *rateLimiter
	rateLimitsMu   sync.Mutex
	rateLimitsSeen map[string]Limits
	gate           *TenantGate
	clientIP       func(r *http.Request) string

	// publicPortRevoked, when set, is called with each revoked public
	// port label (public_ports.go).
	publicPortRevoked func(label string)

	// providerLookup replaces DNS for provider address checks in tests.
	providerLookup func(ctx context.Context, host string) ([]netip.Addr, error)

	// base is cancelled by Close. Work that must outlive the request that
	// started it (creating a sandbox) runs under it.
	base   context.Context
	cancel context.CancelFunc
	// life guards closing: once Close has begun, spawn and Run refuse new
	// work, so nothing is added to wg or runWG while Close waits on them.
	life    sync.Mutex
	closing bool
	wg      sync.WaitGroup
	// runWG tracks Run, so Close waits for the reconciler loops before it
	// waits on wg and closes the database pool.
	runWG sync.WaitGroup
	// kick wakes the pool reconciler after a claim.
	kick chan struct{}
	// dorm lets the database sleep while there is nothing to do.
	dorm *dormancy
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
	boat, publicURL, err := boatSignIn(cfg)
	if err != nil {
		return nil, err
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
		dorm:      newDormancy(),
		boat:      boat,
		publicURL: publicURL,
		boatName:  boatProvider,
	}
	s.authLimiter = newIPLimiter(func() int { return s.tune.authRate })
	s.limits = mergeLimits(defaultLimits, cfg.Limits)
	s.rates = newRateLimiter()
	s.gate = newTenantGate(db, s.limits, cfg.Logger)
	if s.clientIP, err = clientIPFunc(cfg.TrustedProxyHeader, cfg.TrustedProxyHops); err != nil {
		s.Close()
		return nil, err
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
	s.mountSignIn(mux)
	api := http.MaxBytesHandler(mux, maxRequestBytes)
	root := http.NewServeMux()
	// A dormant control plane answers without the database, so the health
	// checks do not keep it awake (dormancy.go).
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if !s.dorm.isDormant() {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if err := s.store.db.Ping(ctx); err != nil {
				http.Error(w, "database unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	// Every other request wakes a dormant control plane.
	root.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.dorm.touch()
		api.ServeHTTP(w, r)
	}))
	return root
}

// Handler serves the Connect services of farstar.v1 and GET /healthz.
func (s *Server) Handler() http.Handler { return s.handler }

// Run runs the reconciler loops and blocks until ctx is done or Close is
// called. It is safe to call on every replica.
func (s *Server) Run(ctx context.Context) error {
	s.life.Lock()
	if s.closing {
		s.life.Unlock()
		return context.Canceled
	}
	s.runWG.Add(1)
	s.life.Unlock()
	defer s.runWG.Done()
	// Close stops the loops too, so it never closes the database under a
	// pass that is still running.
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	defer context.AfterFunc(s.base, stop)()

	var wg sync.WaitGroup
	loop := func(name string, wake <-chan struct{}, fn func(context.Context) error) {
		wg.Go(func() {
			t := time.NewTicker(s.tune.reconcileEvery)
			defer t.Stop()
			for {
				if s.dorm.waitAwake(ctx) != nil {
					return
				}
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
	loop("signins", nil, s.reapSignIns)
	loop("suspensions", nil, s.enforceSuspensions)
	loop("deletions", nil, s.processDeletions)
	wg.Go(func() { s.superviseDormancy(ctx) })
	wg.Go(func() { s.syncRates(ctx) })
	wg.Go(func() { _ = s.gate.Run(ctx) })
	wg.Wait()
	// Counted traffic of this process is not lost on shutdown.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.gate.flush(fctx); err != nil {
		s.log.Warn("could not flush traffic counts", "error", err)
	}
	return ctx.Err()
}

// Close stops background work, waits for the reconciler loops to return and
// for sandboxes that are being created to be failed and cleaned up, and closes
// the database pool. It is safe to call more than once.
func (s *Server) Close() {
	s.life.Lock()
	already := s.closing
	s.closing = true
	s.life.Unlock()
	s.cancel()
	s.runWG.Wait()
	s.wg.Wait()
	if !already {
		s.store.db.Close()
	}
}

// spawn runs fn in the background under the server's lifetime. It reports
// false, and does not run fn, once Close has begun.
func (s *Server) spawn(fn func(ctx context.Context)) bool {
	s.life.Lock()
	defer s.life.Unlock()
	if s.closing {
		return false
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		fn(s.base)
	}()
	return true
}

// TenantGate returns the gate a relay or egress proxy in this process asks
// about tenants and counts traffic with.
func (s *Server) TenantGate() *TenantGate { return s.gate }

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
