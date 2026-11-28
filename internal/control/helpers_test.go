package control

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/gen/farstar/v1/farstarv1connect"
	"farstar.sh/farstar/internal/agent"
	"farstar.sh/farstar/internal/provider"
	"farstar.sh/farstar/internal/relay"
)

// ---------------------------------------------------------------------------
// The fake provider
// ---------------------------------------------------------------------------

// Two driver names share the fake backend: "fake" has every optional
// capability, "fakebasic" only the required contract.
const (
	fakeProvider      = "fake"
	fakeBasicProvider = "fakebasic"
)

var (
	backendsMu sync.Mutex
	backends   = map[string]*fakeBackend{}
)

func init() {
	lookup := func(creds provider.Credentials) (*fakeBackend, error) {
		backendsMu.Lock()
		defer backendsMu.Unlock()
		b := backends[creds["backend"]]
		if b == nil {
			return nil, provider.Errorf(fakeProvider, "new", provider.KindInvalid, "unknown backend %q", creds["backend"])
		}
		return b, nil
	}
	provider.Register(fakeProvider, func(creds provider.Credentials) (provider.Driver, error) {
		b, err := lookup(creds)
		if err != nil {
			return nil, err
		}
		return fakeDriver{b}, nil
	})
	provider.Register(fakeBasicProvider, func(creds provider.Credentials) (provider.Driver, error) {
		b, err := lookup(creds)
		if err != nil {
			return nil, err
		}
		return basicDriver{b}, nil
	})
}

type fakeSandbox struct {
	id        string
	spec      provider.Spec
	state     provider.State
	files     map[string][]byte
	stopAgent context.CancelFunc
	// agentToken is the token the agent was last started with.
	agentToken string
}

// fakeBackend is a controllable in-memory provider account.
type fakeBackend struct {
	name string

	mu        sync.Mutex
	sandboxes map[string]*fakeSandbox
	byKey     map[string]string
	snapshots map[string]bool
	seq       int
	// createErrs are returned by the next creates, one each.
	createErrs []error
	// createErr is returned by every create once createErrs is used up.
	createErr error
	// createDelay makes every create slow.
	createDelay time.Duration
	// hang, when non-nil, blocks every create until it is closed, ignoring
	// the call's context the way a wedged client library does.
	hang chan struct{}
	// noAgent makes "start agent" a no-op, so the agent never connects.
	noAgent bool
	// noGzip and noSHA256 make the sandbox lack those tools.
	noGzip   bool
	noSHA256 bool
	// corruptUploads flips a byte of every uploaded agent.
	corruptUploads bool
	// writes counts WriteFile calls per path.
	writes map[string]int
	// snapshotFiles is the file system captured by each snapshot.
	snapshotFiles map[string]map[string][]byte
	// starts counts how often an agent was started.
	starts int
	// deleteErr is returned by every delete.
	deleteErr error
	caps      provider.Capabilities
	// counters
	creates int
	deletes int
	// seen is every string the driver was handed: environments, commands,
	// file contents. Tests assert secrets never show up here.
	seen []string

	agents sync.WaitGroup
}

func newBackend(t *testing.T) *fakeBackend {
	t.Helper()
	b := &fakeBackend{
		name:          "b" + randomText(12),
		sandboxes:     map[string]*fakeSandbox{},
		byKey:         map[string]string{},
		snapshots:     map[string]bool{},
		writes:        map[string]int{},
		snapshotFiles: map[string]map[string][]byte{},
		caps:          provider.Capabilities{CustomImage: true, Stop: true, Snapshot: true},
	}
	backendsMu.Lock()
	backends[b.name] = b
	backendsMu.Unlock()
	t.Cleanup(func() {
		b.mu.Lock()
		for _, sb := range b.sandboxes {
			if sb.stopAgent != nil {
				sb.stopAgent()
			}
		}
		if b.hang != nil {
			select {
			case <-b.hang:
			default:
				close(b.hang)
			}
		}
		b.mu.Unlock()
		b.agents.Wait()
		backendsMu.Lock()
		delete(backends, b.name)
		backendsMu.Unlock()
	})
	return b
}

func (b *fakeBackend) set(fn func(b *fakeBackend)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fn(b)
}

// live returns the IDs of the provider sandboxes that exist.
func (b *fakeBackend) live() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var ids []string
	for id := range b.sandboxes {
		ids = append(ids, id)
	}
	return ids
}

func (b *fakeBackend) counts() (creates, deletes int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.creates, b.deletes
}

func (b *fakeBackend) get(id string) *fakeSandbox {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sandboxes[id]
}

func (b *fakeBackend) file(id, path string) []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	if sb := b.sandboxes[id]; sb != nil {
		return sb.files[path]
	}
	return nil
}

func (b *fakeBackend) sawString(s string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, v := range b.seen {
		if strings.Contains(v, s) {
			return true
		}
	}
	return false
}

func (b *fakeBackend) note(vals ...string) { b.seen = append(b.seen, vals...) }

func (b *fakeBackend) noteEnv(env map[string]string) {
	for k, v := range env {
		b.note(k, v)
	}
}

func (b *fakeBackend) errNotFound(op, id string) error {
	return provider.Errorf(fakeProvider, op, provider.KindNotFound, "sandbox %s does not exist", id)
}

func (b *fakeBackend) Capabilities() provider.Capabilities {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.caps
}

func (b *fakeBackend) Create(ctx context.Context, spec provider.Spec) (provider.Sandbox, error) {
	b.mu.Lock()
	b.creates++
	b.noteEnv(spec.Env)
	b.noteEnv(spec.Labels)
	b.note(spec.Image, spec.Snapshot)
	hang, delay := b.hang, b.createDelay
	var err error
	if len(b.createErrs) > 0 {
		err, b.createErrs = b.createErrs[0], b.createErrs[1:]
	} else {
		err = b.createErr
	}
	b.mu.Unlock()

	if hang != nil {
		<-hang // deliberately not watching ctx
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return provider.Sandbox{}, provider.Errorf(fakeProvider, "create", provider.KindUnavailable, "%v", ctx.Err())
		}
	}
	if err != nil {
		return provider.Sandbox{}, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if spec.Snapshot != "" && !b.snapshots[spec.Snapshot] {
		return provider.Sandbox{}, provider.Errorf(fakeProvider, "create", provider.KindNotFound, "snapshot %s does not exist", spec.Snapshot)
	}
	if id, ok := b.byKey[spec.IdempotencyKey]; ok && spec.IdempotencyKey != "" {
		return provider.Sandbox{ID: id, State: provider.StateRunning}, nil
	}
	b.seq++
	sb := &fakeSandbox{id: fmt.Sprintf("%s-%d", b.name, b.seq), spec: spec, state: provider.StateRunning, files: map[string][]byte{}}
	// A restored sandbox starts with the snapshot's files.
	maps.Copy(sb.files, b.snapshotFiles[spec.Snapshot])
	b.sandboxes[sb.id] = sb
	b.byKey[spec.IdempotencyKey] = sb.id
	return provider.Sandbox{ID: sb.id, State: sb.state, Region: spec.Region, CreatedAt: time.Now()}, nil
}

func (b *fakeBackend) Get(_ context.Context, id string) (provider.Sandbox, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	sb := b.sandboxes[id]
	if sb == nil {
		return provider.Sandbox{}, b.errNotFound("get", id)
	}
	return provider.Sandbox{ID: id, State: sb.state}, nil
}

func (b *fakeBackend) Delete(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deletes++
	if b.deleteErr != nil {
		return b.deleteErr
	}
	if sb := b.sandboxes[id]; sb != nil {
		if sb.stopAgent != nil {
			sb.stopAgent()
		}
		delete(b.sandboxes, id)
	}
	return nil
}

func (b *fakeBackend) Exec(_ context.Context, id string, cmd []string, opts provider.ExecOptions) (provider.ExecResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.note(cmd...)
	b.noteEnv(opts.Env)
	sb := b.sandboxes[id]
	if sb == nil {
		return provider.ExecResult{}, b.errNotFound("exec", id)
	}
	script := ""
	if len(cmd) == 3 && cmd[0] == "sh" && cmd[1] == "-c" {
		script = cmd[2]
	}
	sha := func() string {
		sum := sha256.Sum256(sb.files[agentPath])
		return hex.EncodeToString(sum[:])
	}
	switch {
	case strings.HasPrefix(script, "# farstar:probe"):
		out := "arch=x86_64\n"
		if !b.noGzip {
			out += "gzip=1\n"
		}
		if !b.noSHA256 {
			out += "sha256sum=1\n"
			if _, ok := sb.files[agentPath]; ok {
				out += "sha=" + sha() + "\n"
			}
		}
		return provider.ExecResult{Stdout: []byte(out)}, nil
	case strings.HasPrefix(script, "# farstar:install"):
		if gz, ok := sb.files[agentPath+".gz"]; ok {
			zr, err := gzip.NewReader(bytes.NewReader(gz))
			if err != nil || b.noGzip {
				return provider.ExecResult{ExitCode: 1, Stderr: []byte("gzip: not found or bad input")}, nil
			}
			plain, _ := io.ReadAll(zr)
			sb.files[agentPath+".new"] = plain
			delete(sb.files, agentPath+".gz")
		}
		staged, ok := sb.files[agentPath+".new"]
		if !ok {
			return provider.ExecResult{ExitCode: 1, Stderr: []byte("chmod: no such file")}, nil
		}
		if b.corruptUploads {
			staged = append([]byte("X"), staged...)
		}
		sb.files[agentPath] = staged
		delete(sb.files, agentPath+".new")
		if b.noSHA256 {
			return provider.ExecResult{}, nil
		}
		return provider.ExecResult{Stdout: []byte("sha=" + sha() + "\n")}, nil
	case cmd[0] == "uname":
		return provider.ExecResult{Stdout: []byte("x86_64\n")}, nil
	case cmd[0] == "echo":
		return provider.ExecResult{Stdout: []byte(strings.Join(cmd[1:], " ") + "\n")}, nil
	case cmd[0] == "cat" && len(cmd) == 2:
		data, ok := sb.files[cmd[1]]
		if !ok {
			return provider.ExecResult{ExitCode: 1, Stderr: []byte("no such file")}, nil
		}
		return provider.ExecResult{Stdout: data}, nil
	case opts.Detach && opts.Env["FARSTAR_TOKEN_FILE"] != "":
		// Like the agent: read the token file and delete it.
		tok := string(sb.files[opts.Env["FARSTAR_TOKEN_FILE"]])
		delete(sb.files, opts.Env["FARSTAR_TOKEN_FILE"])
		if b.noAgent || tok == "" {
			return provider.ExecResult{}, nil
		}
		if sb.stopAgent != nil {
			sb.stopAgent()
		}
		b.starts++
		sb.agentToken = tok
		ctx, cancel := context.WithCancel(context.Background())
		sb.stopAgent = cancel
		cfg := agent.Config{
			RelayURL: opts.Env["FARSTAR_RELAY_URL"], Token: tok, Version: "test",
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		b.agents.Go(func() { _ = agent.Run(ctx, cfg) })
		return provider.ExecResult{}, nil
	}
	return provider.ExecResult{}, nil
}

func (b *fakeBackend) WriteFile(_ context.Context, id, path string, data io.Reader, _ fs.FileMode) error {
	raw, err := io.ReadAll(data)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.note(path, string(raw))
	b.writes[path]++
	sb := b.sandboxes[id]
	if sb == nil {
		return b.errNotFound("write_file", id)
	}
	sb.files[path] = raw
	return nil
}

func (b *fakeBackend) Stop(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	sb := b.sandboxes[id]
	if sb == nil {
		return b.errNotFound("stop", id)
	}
	if sb.stopAgent != nil {
		sb.stopAgent()
		sb.stopAgent = nil
	}
	sb.state = provider.StateStopped
	return nil
}

func (b *fakeBackend) Start(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	sb := b.sandboxes[id]
	if sb == nil {
		return b.errNotFound("start", id)
	}
	sb.state = provider.StateRunning
	return nil
}

func (b *fakeBackend) Snapshot(_ context.Context, id, name string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sandboxes[id] == nil {
		return "", b.errNotFound("snapshot", id)
	}
	ref := "snap-" + id + "-" + name
	b.snapshots[ref] = true
	b.snapshotFiles[ref] = maps.Clone(b.sandboxes[id].files)
	return ref, nil
}

func (b *fakeBackend) DeleteSnapshot(_ context.Context, ref string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.snapshots, ref)
	return nil
}

// fakeDriver exposes the whole backend, including Stopper and Snapshotter.
type fakeDriver struct{ *fakeBackend }

func (fakeDriver) Name() string { return fakeProvider }

// basicDriver exposes only the required contract of the same backend.
type basicDriver struct{ b *fakeBackend }

func (basicDriver) Name() string { return fakeBasicProvider }
func (basicDriver) Capabilities() provider.Capabilities {
	return provider.Capabilities{CustomImage: true}
}
func (d basicDriver) Create(ctx context.Context, spec provider.Spec) (provider.Sandbox, error) {
	return d.b.Create(ctx, spec)
}
func (d basicDriver) Get(ctx context.Context, id string) (provider.Sandbox, error) {
	return d.b.Get(ctx, id)
}
func (d basicDriver) Delete(ctx context.Context, id string) error { return d.b.Delete(ctx, id) }
func (d basicDriver) Exec(ctx context.Context, id string, cmd []string, opts provider.ExecOptions) (provider.ExecResult, error) {
	return d.b.Exec(ctx, id, cmd, opts)
}
func (d basicDriver) WriteFile(ctx context.Context, id, path string, data io.Reader, mode fs.FileMode) error {
	return d.b.WriteFile(ctx, id, path, data, mode)
}

func capacityErr() error {
	return provider.Errorf(fakeProvider, "create", provider.KindCapacity, "no capacity")
}

// ---------------------------------------------------------------------------
// The test environment: Postgres schema, relay, control plane, API clients
// ---------------------------------------------------------------------------

const testDatabaseEnv = "FARSTAR_TEST_DATABASE_URL"

// testDatabaseURL returns a connection string for a fresh schema in the test
// database, so tests (and their reconcilers) cannot see each other's rows.
func testDatabaseURL(t *testing.T) string {
	t.Helper()
	base := os.Getenv(testDatabaseEnv)
	if base == "" {
		t.Skipf("%s is not set: skipping tests that need a real Postgres", testDatabaseEnv)
	}
	schema := "t_" + randomText(16)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect to %s: %v", testDatabaseEnv, err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn, err := pgx.Connect(ctx, base)
		if err != nil {
			return
		}
		defer conn.Close(ctx)
		_, _ = conn.Exec(ctx, `DROP SCHEMA `+schema+` CASCADE`)
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

type testEnv struct {
	t       *testing.T
	s       *Server
	api     *httptest.Server
	relay   *httptest.Server
	pub     ed25519.PublicKey
	priv    ed25519.PrivateKey
	dbURL   string
	encKey  []byte
	agentFS string
	relayRL *relay.Relay
	policy  *latePolicy
}

// latePolicy is a relay.TenantPolicy bound after the relay is built.
type latePolicy struct {
	mu sync.RWMutex
	p  relay.TenantPolicy
}

func (l *latePolicy) set(p relay.TenantPolicy) {
	l.mu.Lock()
	l.p = p
	l.mu.Unlock()
}

func (l *latePolicy) CheckTenant(ctx context.Context, tenant string) error {
	l.mu.RLock()
	p := l.p
	l.mu.RUnlock()
	if p == nil {
		return nil
	}
	return p.CheckTenant(ctx, tenant)
}

func (l *latePolicy) CountTraffic(tenant string, n int64) {
	l.mu.RLock()
	p := l.p
	l.mu.RUnlock()
	if p != nil {
		p.CountTraffic(tenant, n)
	}
}

type envOption func(cfg *Config)

func withoutEgress(cfg *Config) { cfg.EgressPublicURL = "" }

// fastTuning shortens every wait so failure paths finish quickly.
func fastTuning(tn *tuning) {
	tn.agentWait = 5 * time.Second
	tn.agentPoll = 10 * time.Millisecond
	tn.idempotencyPoll = 10 * time.Millisecond
	tn.cleanupGrace = 0
	tn.cleanupRetry = 10 * time.Millisecond
	tn.reconcileEvery = 50 * time.Millisecond
	tn.poolBackoff = 50 * time.Millisecond
	tn.idleCheckEvery = 50 * time.Millisecond
}

func newEnv(t *testing.T, opts ...envOption) *testEnv {
	t.Helper()
	e := &testEnv{t: t, dbURL: testDatabaseURL(t), encKey: bytes.Repeat([]byte{7}, 32)}
	var err error
	if e.pub, e.priv, err = ed25519.GenerateKey(nil); err != nil {
		t.Fatal(err)
	}
	// The relay asks the control plane's tenant gate, as it does in one
	// process, so every test runs with tenant checks and traffic counting.
	e.policy = &latePolicy{}
	e.relayRL = relay.New(relay.Config{
		PublicKey: e.pub, PreviewDomain: "preview.test",
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Tenants: e.policy,
		// Suspension tests wait for the relay to close tunnels.
		TenantCheckEvery: 100 * time.Millisecond,
	})
	e.relay = httptest.NewServer(e.relayRL)
	t.Cleanup(e.relay.Close)

	e.agentFS = t.TempDir()
	for _, arch := range []string{"amd64", "arm64"} {
		if err := os.WriteFile(filepath.Join(e.agentFS, "farstar-agent-linux-"+arch), []byte("agent binary for "+arch), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e.s = e.newServer(opts...)
	e.policy.set(e.s.TenantGate().RelayPolicy())
	e.api = httptest.NewServer(e.s.Handler())
	t.Cleanup(e.api.Close)
	return e
}

// newServer starts another control plane on the same database, like a second
// replica.
func (e *testEnv) newServer(opts ...envOption) *Server {
	e.t.Helper()
	cfg := Config{
		DatabaseURL:     e.dbURL,
		SigningKey:      e.priv,
		EncryptionKey:   e.encKey,
		RelayPublicURL:  e.relay.URL,
		EgressPublicURL: "https://egress.test",
		PreviewDomain:   "preview.test",
		AgentDir:        e.agentFS,
		// Tests drive the machine-local drivers; a server leaves them off.
		MachineProviders: []string{"docker", "host"},
		Logger:           testLogger(e.t),
	}
	for _, o := range opts {
		o(&cfg)
	}
	s, err := New(context.Background(), cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	fastTuning(&s.tune)
	e.t.Cleanup(s.Close)
	return s
}

// tenant is one tenant's API clients.
type tenant struct {
	t         *testing.T
	e         *testEnv
	id        string
	key       string
	sandboxes farstarv1connect.SandboxServiceClient
	conns     farstarv1connect.ConnectionServiceClient
	secrets   farstarv1connect.SecretServiceClient
	pools     farstarv1connect.PoolServiceClient
}

func bearerAuth(key string) connect.Option {
	return connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if key != "" {
				req.Header().Set("Authorization", "Bearer "+key)
			}
			return next(ctx, req)
		}
	}))
}

func (e *testEnv) clients(key string) *tenant { return e.clientsAt(e.api.URL, key) }

// clientsAt returns clients for the control plane served at baseURL.
func (e *testEnv) clientsAt(baseURL, key string) *tenant {
	auth := bearerAuth(key)
	return &tenant{
		t: e.t, e: e, key: key,
		sandboxes: farstarv1connect.NewSandboxServiceClient(http.DefaultClient, baseURL, auth),
		conns:     farstarv1connect.NewConnectionServiceClient(http.DefaultClient, baseURL, auth),
		secrets:   farstarv1connect.NewSecretServiceClient(http.DefaultClient, baseURL, auth),
		pools:     farstarv1connect.NewPoolServiceClient(http.DefaultClient, baseURL, auth),
	}
}

func (e *testEnv) newTenant() *tenant {
	e.t.Helper()
	key, err := e.s.CreateTenant(context.Background(), "tenant-"+randomText(10))
	if err != nil {
		e.t.Fatal(err)
	}
	tn := e.clients(key)
	if tn.id, err = e.s.store.tenantByKeyHash(context.Background(), hashAPIKey(key)); err != nil {
		e.t.Fatal(err)
	}
	return tn
}

// connect creates a connection on a backend.
func (tn *tenant) connect(name string, b *fakeBackend, priority int32) *farstarv1.Connection {
	tn.t.Helper()
	return tn.connectAs(fakeProvider, name, b, priority)
}

func (tn *tenant) connectAs(providerName, name string, b *fakeBackend, priority int32) *farstarv1.Connection {
	tn.t.Helper()
	res, err := tn.conns.CreateConnection(context.Background(), connect.NewRequest(&farstarv1.CreateConnectionRequest{
		Name: name, Provider: providerName, Priority: priority, Credentials: map[string]string{"backend": b.name},
	}))
	if err != nil {
		tn.t.Fatalf("create connection %s: %v", name, err)
	}
	return res.Msg.Connection
}

func (tn *tenant) create(req *farstarv1.CreateSandboxRequest) (*farstarv1.CreateSandboxResponse, error) {
	res, err := tn.sandboxes.CreateSandbox(context.Background(), connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (tn *tenant) mustCreate(req *farstarv1.CreateSandboxRequest) *farstarv1.CreateSandboxResponse {
	tn.t.Helper()
	res, err := tn.create(req)
	if err != nil {
		tn.t.Fatalf("create sandbox: %v", err)
	}
	return res
}

func (tn *tenant) getSandbox(id string) *farstarv1.Sandbox {
	tn.t.Helper()
	res, err := tn.sandboxes.GetSandbox(context.Background(), connect.NewRequest(&farstarv1.GetSandboxRequest{Id: id}))
	if err != nil {
		tn.t.Fatalf("get sandbox %s: %v", id, err)
	}
	return res.Msg.Sandbox
}

func (tn *tenant) connection(name string) *farstarv1.Connection {
	tn.t.Helper()
	res, err := tn.conns.ListConnections(context.Background(), connect.NewRequest(&farstarv1.ListConnectionsRequest{}))
	if err != nil {
		tn.t.Fatal(err)
	}
	for _, c := range res.Msg.Connections {
		if c.Name == name {
			return c
		}
	}
	tn.t.Fatalf("connection %s not listed", name)
	return nil
}

func (tn *tenant) pool(name string) *farstarv1.Pool {
	tn.t.Helper()
	res, err := tn.pools.ListPools(context.Background(), connect.NewRequest(&farstarv1.ListPoolsRequest{}))
	if err != nil {
		tn.t.Fatal(err)
	}
	for _, p := range res.Msg.Pools {
		if p.Name == name {
			return p
		}
	}
	tn.t.Fatalf("pool %s not listed", name)
	return nil
}

func wantCode(t *testing.T, err error, want connect.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("got no error, want %s", want)
	}
	if got := connect.CodeOf(err); got != want {
		t.Fatalf("got code %s (%v), want %s", got, err, want)
	}
}

// eventually polls cond until it holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// count runs a count(*) query against the test schema.
func (e *testEnv) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.s.store.db.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *testEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.s.store.db.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

var errTest = errors.New("test error")

// testLogger discards control-plane logs unless FARSTAR_TEST_LOG is set.
func testLogger(t *testing.T) *slog.Logger {
	if os.Getenv("FARSTAR_TEST_LOG") == "" {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})).With("test", t.Name())
}

// written reports how often a path was written in any sandbox of the backend.
func (b *fakeBackend) written(path string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.writes[path]
}

// killAgent stops the agent of a sandbox without the control plane knowing.
func (b *fakeBackend) killAgent(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if sb := b.sandboxes[id]; sb != nil && sb.stopAgent != nil {
		sb.stopAgent()
		sb.stopAgent = nil
	}
}

func (b *fakeBackend) agentStarts() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.starts
}

// farstarUsageClient returns a UsageService client for an API key.
func farstarUsageClient(e *testEnv, key string) farstarv1connect.UsageServiceClient {
	return farstarv1connect.NewUsageServiceClient(http.DefaultClient, e.api.URL, bearerAuth(key))
}
