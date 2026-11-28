package control

import (
	"context"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/provider"
	"farstar.sh/farstar/internal/token"
)

// ---------------------------------------------------------------------------
// Without a database
// ---------------------------------------------------------------------------

func TestProviderAddressPolicy(t *testing.T) {
	ctx := context.Background()
	dns := map[string][]netip.Addr{
		"api.example.com":     {netip.MustParseAddr("93.184.216.34")},
		"internal.example":    {netip.MustParseAddr("10.0.0.5")},
		"mixed.example.com":   {netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("127.0.0.1")},
		"api.e2b.example.com": {netip.MustParseAddr("93.184.216.35")},
		"api.lan.example":     {netip.MustParseAddr("192.168.1.10")},
	}
	lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		if a, ok := dns[host]; ok {
			return a, nil
		}
		return nil, errors.New("no such host")
	}
	strict := providerAddrPolicy{lookup: lookup}
	open := providerAddrPolicy{allowPrivate: true, lookup: lookup}

	for _, tc := range []struct {
		name   string
		prov   string
		creds  map[string]string
		strict bool // accepted by default
		open   bool // accepted with allowPrivate
	}{
		{"public https", "daytona", map[string]string{"api_url": "https://api.example.com/api"}, true, true},
		{"defaults", "e2b", map[string]string{}, true, true},
		{"plain http", "daytona", map[string]string{"api_url": "http://api.example.com"}, false, true},
		{"loopback literal", "daytona", map[string]string{"api_url": "https://127.0.0.1:3000"}, false, true},
		{"private literal", "e2b", map[string]string{"api_url": "https://10.1.2.3"}, false, true},
		{"metadata service", "daytona", map[string]string{"api_url": "http://169.254.169.254/latest"}, false, false},
		{"ipv6 link-local", "daytona", map[string]string{"api_url": "https://[fe80::1]/"}, false, false},
		{"unspecified", "daytona", map[string]string{"api_url": "https://0.0.0.0"}, false, false},
		{"name resolving private", "daytona", map[string]string{"api_url": "https://internal.example"}, false, true},
		{"one private answer", "daytona", map[string]string{"api_url": "https://mixed.example.com"}, false, true},
		{"unresolvable name", "daytona", map[string]string{"api_url": "https://nowhere.example.com"}, true, true},
		{"userinfo", "daytona", map[string]string{"api_url": "https://user:pw@api.example.com"}, false, false},
		{"query", "daytona", map[string]string{"api_url": "https://api.example.com/?x=1"}, false, false},
		{"fragment", "daytona", map[string]string{"api_url": "https://api.example.com/#x"}, false, false},
		{"not a url", "daytona", map[string]string{"api_url": "api.example.com"}, false, false},
		{"other scheme", "daytona", map[string]string{"api_url": "ftp://api.example.com"}, false, false},
		{"e2b domain", "e2b", map[string]string{"domain": "e2b.example.com"}, true, true},
		{"e2b domain with path", "e2b", map[string]string{"domain": "e2b.example.com/x?"}, false, false},
		{"e2b domain ip", "e2b", map[string]string{"domain": "10.0.0.1"}, false, false},
		{"e2b domain whose api is private", "e2b", map[string]string{"domain": "lan.example"}, false, true},
		{"other providers ignore api_url", "docker", map[string]string{"api_url": "http://127.0.0.1"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := strict.check(ctx, tc.prov, tc.creds, true); (err == nil) != tc.strict {
				t.Errorf("default policy: err = %v, want accepted=%v", err, tc.strict)
			}
			if err := open.check(ctx, tc.prov, tc.creds, true); (err == nil) != tc.open {
				t.Errorf("allowPrivate: err = %v, want accepted=%v", err, tc.open)
			}
		})
	}
	// Opening a stored connection does no DNS, but still refuses literals.
	noDNS := providerAddrPolicy{lookup: func(context.Context, string) ([]netip.Addr, error) {
		t.Error("a lookup was made without resolve")
		return nil, nil
	}}
	if err := noDNS.check(ctx, "daytona", map[string]string{"api_url": "https://internal.example"}, false); err != nil {
		t.Errorf("without resolve: %v", err)
	}
	if err := noDNS.check(ctx, "daytona", map[string]string{"api_url": "https://127.0.0.1"}, false); err == nil {
		t.Error("a loopback literal was accepted without resolve")
	}
}

func TestOpenRefusesStoredPrivateURL(t *testing.T) {
	s := &Server{tune: defaultTuning(), drivers: driverCache{drivers: map[string]cachedDriver{}, slots: map[string]chan struct{}{}}}
	box, err := newSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	s.box = box
	row := connectionRow{ID: "con1", Name: "self-hosted", Provider: "daytona"}
	if row.Credentials, err = s.sealCredentials(row.ID, map[string]string{"api_key": "k", "api_url": "http://169.254.169.254"}); err != nil {
		t.Fatal(err)
	}
	_, err = s.open(row)
	if !isProviderError(err) || provider.KindOf(err) != provider.KindInvalid {
		t.Fatalf("open = %v, want a KindInvalid provider error", err)
	}
}

func TestGuardedLateHandlerPanic(t *testing.T) {
	s := &Server{tune: defaultTuning()}
	s.base, s.cancel = context.WithCancel(context.Background())
	c := &connHandle{s: s, row: connectionRow{Name: "c", Provider: "p"}, slots: make(chan struct{}, 1)}
	release := make(chan struct{})
	ran := make(chan struct{})
	_, err := guarded(context.Background(), c, "snapshot", 20*time.Millisecond, func(context.Context) (string, error) {
		<-release
		return "ref", nil
	}, func(string) {
		close(ran)
		panic("late handler")
	})
	if err == nil {
		t.Fatal("want a timeout")
	}
	close(release)
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("late handler did not run")
	}
	// The late handler ran as tracked server work and its panic was
	// contained: Close returns and the process is still here.
	s.life.Lock()
	s.closing = true
	s.life.Unlock()
	s.cancel()
	s.wg.Wait()
}

func TestSpawnRefusedAfterClose(t *testing.T) {
	s := &Server{}
	s.base, s.cancel = context.WithCancel(context.Background())
	if !s.spawn(func(context.Context) {}) {
		t.Fatal("spawn refused before Close")
	}
	s.life.Lock()
	s.closing = true
	s.life.Unlock()
	if s.spawn(func(context.Context) { t.Error("ran after Close") }) {
		t.Fatal("spawn accepted after Close began")
	}
	s.wg.Wait()
}

func TestEachBoundsConcurrency(t *testing.T) {
	var cur, peak atomic.Int32
	items := make([]int, 100)
	each(items, func(int) {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
		cur.Add(-1)
	})
	if p := peak.Load(); p > reconcileParallel || reconcileParallel >= defaultTuning().maxInFlight {
		t.Fatalf("peak concurrency %d, limit %d, bulkhead %d", p, reconcileParallel, defaultTuning().maxInFlight)
	}
}

func TestUserTokenExpiry(t *testing.T) {
	s := &Server{}
	soon := time.Now().Add(10 * time.Minute)
	got, err := s.userTokenExpiry(&sandboxRow{ID: "s", ExpiresAt: &soon}, time.Hour)
	if err != nil || !got.Equal(soon) {
		t.Errorf("clamp: %v %v", got, err)
	}
	past := time.Now().Add(-time.Second)
	if _, err := s.userTokenExpiry(&sandboxRow{ID: "s", ExpiresAt: &past}, time.Hour); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("expired sandbox: %v", err)
	}
	got, err = s.userTokenExpiry(&sandboxRow{ID: "s"}, time.Hour)
	if err != nil || time.Until(got) < 59*time.Minute {
		t.Errorf("no expiry: %v %v", got, err)
	}
}

func TestProviderErrorHidesStoreErrors(t *testing.T) {
	dbErr := errors.New("pgx: connection to db.internal:5432 refused")
	if got := providerError(dbErr); got != dbErr {
		t.Errorf("a non-driver error was wrapped as a Connect error: %v", got)
	}
	pe := provider.Errorf("p", "op", provider.KindCapacity, "full")
	if connect.CodeOf(providerError(pe)) != connect.CodeResourceExhausted {
		t.Error("a driver error lost its code")
	}
	s := &Server{log: testLogger(t)}
	if err := s.hideInternal("x", dbErr); !errors.Is(err, errInternal) || strings.Contains(err.Error(), "db.internal") {
		t.Errorf("hideInternal = %v", err)
	}
	if err := s.hideInternal("x", pe); err != pe {
		t.Errorf("hideInternal changed a driver error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// With a database
// ---------------------------------------------------------------------------

func TestLeaseHolder(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	tn.connect("main", newBackend(t), 0)
	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox

	first, err := e.s.store.acquireLease(ctx, tn.id, sb.Id, time.Second)
	if err != nil || first == "" {
		t.Fatalf("acquire: %q %v", first, err)
	}
	if h, _ := e.s.store.acquireLease(ctx, tn.id, sb.Id, time.Second); h != "" {
		t.Fatal("a held lease was taken")
	}
	// The first holder stalls past its lease; a second takes over.
	e.exec(`UPDATE sandboxes SET lease_until = now() - interval '1 second' WHERE id = $1`, sb.Id)
	second, err := e.s.store.acquireLease(ctx, tn.id, sb.Id, time.Minute)
	if err != nil || second == "" {
		t.Fatalf("takeover: %q %v", second, err)
	}
	// The stalled holder's release must not end the new holder's lease.
	if err := e.s.store.releaseLease(ctx, tn.id, sb.Id, first); err != nil {
		t.Fatal(err)
	}
	if h, _ := e.s.store.acquireLease(ctx, tn.id, sb.Id, time.Second); h != "" {
		t.Fatal("a stale holder released the current lease")
	}
	if err := e.s.store.releaseLease(ctx, tn.id, sb.Id, second); err != nil {
		t.Fatal(err)
	}
	if h, _ := e.s.store.acquireLease(ctx, tn.id, sb.Id, time.Second); h == "" {
		t.Fatal("the lease was not released by its holder")
	}
}

func TestLifecycleRechecksStateUnderLease(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	if _, err := tn.sandboxes.StopSandbox(ctx, connect.NewRequest(&farstarv1.StopSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	row, err := e.s.store.sandboxAny(ctx, tn.id, sb.Id)
	if err != nil {
		t.Fatal(err)
	}
	// A delete lands between the state check and the lease: start must not
	// report success for a deleted sandbox.
	if _, err := e.s.store.deleteSandbox(ctx, tn.id, sb.Id, true, 0); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.startStopped(ctx, row)
	wantCode(t, err, connect.CodeFailedPrecondition)
	if got := tn.getSandbox(sb.Id).State; got != farstarv1.SandboxState_SANDBOX_STATE_DELETED {
		t.Fatalf("state = %s", got)
	}
}

func TestCreateTokenRules(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	tn.connect("main", newBackend(t), 0)
	res := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Lifetime: durationpb.New(10 * time.Minute), IdempotencyKey: "k1"})
	sb := res.Sandbox
	if res.TokenExpiresAt.AsTime().After(sb.ExpiresAt.AsTime().Add(time.Second)) {
		t.Errorf("create token outlives the sandbox: %s > %s", res.TokenExpiresAt.AsTime(), sb.ExpiresAt.AsTime())
	}

	// Desktop scopes can be minted; the expiry never passes the sandbox's.
	tok, err := tn.sandboxes.CreateSandboxToken(ctx, connect.NewRequest(&farstarv1.CreateSandboxTokenRequest{
		SandboxId: sb.Id, Scopes: []string{token.ScopeDesktopView, token.ScopeDesktop}, Ttl: durationpb.New(time.Hour),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if tok.Msg.ExpiresAt.AsTime().After(sb.ExpiresAt.AsTime().Add(time.Second)) {
		t.Errorf("token expires %s, after the sandbox at %s", tok.Msg.ExpiresAt.AsTime(), sb.ExpiresAt.AsTime())
	}
	claims, err := token.Verify(e.pub, tok.Msg.Token, time.Now())
	if err != nil || !claims.Has(token.ScopeDesktopView) || !claims.Has(token.ScopeDesktop) {
		t.Fatalf("claims = %+v, %v", claims, err)
	}
	_, err = tn.sandboxes.CreateSandboxToken(ctx, connect.NewRequest(&farstarv1.CreateSandboxTokenRequest{SandboxId: sb.Id, Scopes: []string{token.ScopeAgent}}))
	wantCode(t, err, connect.CodeInvalidArgument)

	// An expired sandbox gets no token.
	e.exec(`UPDATE sandboxes SET expires_at = now() - interval '1 second' WHERE id = $1`, sb.Id)
	_, err = tn.sandboxes.CreateSandboxToken(ctx, connect.NewRequest(&farstarv1.CreateSandboxTokenRequest{SandboxId: sb.Id, Scopes: []string{token.ScopeExec}}))
	wantCode(t, err, connect.CodeFailedPrecondition)

	// A retry with the key of a deleted sandbox reports it, and mints no
	// token for it.
	if _, err := tn.sandboxes.DeleteSandbox(ctx, connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	again := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", IdempotencyKey: "k1"})
	if again.Sandbox.Id != sb.Id || again.Sandbox.State != farstarv1.SandboxState_SANDBOX_STATE_DELETED || again.Token != "" || again.TokenExpiresAt != nil {
		t.Fatalf("retry of a deleted sandbox = %v", again)
	}
}

func TestInputLimitsAndNUL(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	tn.connect("main", newBackend(t), 0)

	many := make([]string, maxCreateConnections+1)
	for i := range many {
		many[i] = "main"
	}
	_, err := tn.create(&farstarv1.CreateSandboxRequest{Image: "x", Connections: many})
	wantCode(t, err, connect.CodeInvalidArgument)
	secrets := make([]string, maxCreateSecrets+1)
	for i := range secrets {
		secrets[i] = "s"
	}
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Image: "x", Secrets: secrets})
	wantCode(t, err, connect.CodeInvalidArgument)

	_, err = tn.create(&farstarv1.CreateSandboxRequest{Image: "x", Labels: map[string]string{"k": "a\x00b"}})
	wantCode(t, err, connect.CodeInvalidArgument)
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Image: "x\x00"})
	wantCode(t, err, connect.CodeInvalidArgument)
	_, err = tn.sandboxes.ListSandboxes(ctx, connect.NewRequest(&farstarv1.ListSandboxesRequest{Labels: map[string]string{"k\x00": "v"}}))
	wantCode(t, err, connect.CodeInvalidArgument)
	big := map[string]string{}
	for i := range maxLabels + 1 {
		big["k"+strconv.Itoa(i)] = "v"
	}
	_, err = tn.sandboxes.ListSandboxes(ctx, connect.NewRequest(&farstarv1.ListSandboxesRequest{Labels: big}))
	wantCode(t, err, connect.CodeInvalidArgument)
	// A NUL in an ID that reaches Postgres is still the caller's mistake.
	_, err = tn.sandboxes.GetSandbox(ctx, connect.NewRequest(&farstarv1.GetSandboxRequest{Id: "sbx\x00"}))
	wantCode(t, err, connect.CodeInvalidArgument)

	hosts := make([]string, maxSecretHosts+1)
	for i := range hosts {
		hosts[i] = "a.example.com"
	}
	_, err = tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{Name: "s", Value: "v", Hosts: hosts}))
	wantCode(t, err, connect.CodeInvalidArgument)
}

func TestPoolBrokenAgentFailedAtomically(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	if _, err := tn.pools.PutPool(ctx, connect.NewRequest(&farstarv1.PutPoolRequest{Name: "warm", Connection: "main", Image: "img", Size: 2})); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the pool to fill", func() bool {
		if err := e.s.reconcilePools(ctx); err != nil {
			t.Fatal(err)
		}
		return tn.pool("warm").Ready == 2
	})
	var broken string
	for _, id := range b.live() {
		broken = id
		b.killAgent(id)
		break
	}
	brokenRow := e.count(`SELECT count(*) FROM sandboxes WHERE provider_sandbox_id = $1 AND unassigned`, broken)
	if brokenRow != 1 {
		t.Fatal("setup: broken sandbox not found")
	}
	eventually(t, "the relay to notice the dead agent", func() bool {
		var id string
		_ = e.s.store.db.QueryRow(ctx, `SELECT id FROM sandboxes WHERE provider_sandbox_id = $1`, broken).Scan(&id)
		ok, err := e.s.agentConnected(ctx, tn.id, id)
		return err == nil && !ok
	})
	// Concurrent idempotent claims with one key: one sandbox, never the
	// broken one, and the broken one is failed without ever being handed out.
	var wg sync.WaitGroup
	got := make([]string, 4)
	for i := range got {
		wg.Go(func() {
			res, err := tn.create(&farstarv1.CreateSandboxRequest{Pool: "warm", IdempotencyKey: "same"})
			if err != nil {
				t.Errorf("claim: %v", err)
				return
			}
			got[i] = res.Sandbox.ProviderSandboxId
		})
	}
	wg.Wait()
	for _, g := range got {
		if g != got[0] {
			t.Fatalf("one key, several sandboxes: %v", got)
		}
		if g == broken {
			t.Fatal("the broken pool sandbox was handed out")
		}
	}
	if n := e.count(`SELECT count(*) FROM sandboxes WHERE provider_sandbox_id = $1 AND state = 'failed' AND unassigned AND idempotency_key IS NULL`, broken); n != 1 {
		t.Fatal("the broken pool sandbox was not failed while still hidden")
	}
	if n := e.count(`SELECT count(*) FROM sandboxes WHERE tenant_id = $1 AND idempotency_key = 'same'`, tn.id); n != 1 {
		t.Fatalf("%d sandboxes carry the key", n)
	}
}

func TestPoolScaleDownAndCapabilities(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	put := func(size int32) error {
		_, err := tn.pools.PutPool(ctx, connect.NewRequest(&farstarv1.PutPoolRequest{Name: "warm", Connection: "main", Image: "img", Size: size}))
		return err
	}
	if err := put(3); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the pool to fill", func() bool {
		if err := e.s.reconcilePools(ctx); err != nil {
			t.Fatal(err)
		}
		return tn.pool("warm").Ready == 3
	})
	if err := put(1); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the excess to be deleted", func() bool { return tn.pool("warm").Ready == 1 && len(b.live()) == 1 })
	if err := put(0); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the pool to empty", func() bool { return tn.pool("warm").Ready == 0 && len(b.live()) == 0 })

	// A pool the connection cannot serve is refused up front.
	_, err := tn.pools.PutPool(ctx, connect.NewRequest(&farstarv1.PutPoolRequest{
		Name: "gpu", Connection: "main", Size: 1, Resources: &farstarv1.Resources{Gpu: "h100"},
	}))
	wantCode(t, err, connect.CodeFailedPrecondition)
}

func TestLivenessPoolAndErrorStates(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	if _, err := tn.pools.PutPool(ctx, connect.NewRequest(&farstarv1.PutPoolRequest{Name: "warm", Connection: "main", Image: "img", Size: 1})); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the pool to fill", func() bool {
		if err := e.s.reconcilePools(ctx); err != nil {
			t.Fatal(err)
		}
		return tn.pool("warm").Ready == 1
	})
	pooled := b.live()[0]
	errored := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	leased := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox

	_ = b.Stop(ctx, pooled)
	b.set(func(b *fakeBackend) { b.sandboxes[errored.ProviderSandboxId].state = provider.StateError })
	// A snapshot in progress (docker commit pauses the container).
	_ = b.Stop(ctx, leased.ProviderSandboxId)
	if h, err := e.s.store.acquireLease(ctx, tn.id, leased.Id, time.Minute); err != nil || h == "" {
		t.Fatal("lease", err)
	}
	e.exec(`UPDATE sandboxes SET checked_at = now() - interval '1 hour'`)
	if err := e.s.checkLiveness(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM sandboxes WHERE provider_sandbox_id = $1 AND state = 'failed'`, pooled); n != 1 {
		t.Error("a stopped pool sandbox was not failed")
	}
	if b.get(pooled) != nil {
		t.Error("a stopped pool sandbox was not deleted at the provider")
	}
	if got := tn.getSandbox(errored.Id); got.State != farstarv1.SandboxState_SANDBOX_STATE_FAILED {
		t.Errorf("errored sandbox = %s", got.State)
	}
	if got := tn.getSandbox(leased.Id); got.State != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
		t.Errorf("a leased sandbox was changed by liveness: %s", got.State)
	}
	// Rows left STOPPED and unassigned by earlier releases are retired.
	e.exec(`UPDATE sandboxes SET state = 'stopped', unassigned = true, pool_id = (SELECT id FROM pools WHERE name = 'warm' AND tenant_id = $1) WHERE id = $2`, tn.id, leased.Id)
	if err := e.s.reconcilePools(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM sandboxes WHERE id = $1 AND state = 'deleted'`, leased.Id); n != 1 {
		t.Error("a stopped unassigned sandbox was not retired")
	}
}

func TestUnsupportedFailsOver(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant()
	first, second := newBackend(t), newBackend(t)
	first.set(func(b *fakeBackend) {
		b.createErr = provider.Errorf(fakeProvider, "create", provider.KindUnsupported, "no such image type")
	})
	tn.connect("first", first, 0)
	tn.connect("second", second, 10)
	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	if len(sb.Attempts) != 2 || sb.Attempts[0].ErrorKind != string(provider.KindUnsupported) {
		t.Fatalf("attempts = %v", sb.Attempts)
	}
	if c := tn.connection("first"); c.Health != farstarv1.ConnectionHealth_CONNECTION_HEALTH_HEALTHY {
		t.Error("an unsupported request counted against the connection's health")
	}
}

func TestBreakerNotResetByCreateAlone(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant()
	b := newBackend(t)
	conn := tn.connect("main", b, 0)
	e.exec(`UPDATE connections SET breaker_failures = 2 WHERE id = $1`, conn.Id)
	b.set(func(b *fakeBackend) { b.noAgent = true })
	e.s.tune.agentWait = 200 * time.Millisecond
	if _, err := tn.create(&farstarv1.CreateSandboxRequest{Image: "x"}); err == nil {
		t.Fatal("create without an agent succeeded")
	}
	if n := e.count(`SELECT breaker_failures FROM connections WHERE id = $1`, conn.Id); n != 2 {
		t.Errorf("breaker failures = %d after a create whose agent never came up, want 2", n)
	}
	b.set(func(b *fakeBackend) { b.noAgent = false })
	tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"})
	if n := e.count(`SELECT breaker_failures FROM connections WHERE id = $1`, conn.Id); n != 0 {
		t.Errorf("breaker failures = %d after a good create", n)
	}
}

func TestExpireSandboxOnce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	tn.connect("main", newBackend(t), 0)
	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Lifetime: durationpb.New(time.Hour)}).Sandbox
	e.exec(`UPDATE sandboxes SET expires_at = now() - interval '1 second' WHERE id = $1`, sb.Id)
	replica := e.newServer()
	var applied atomic.Int32
	var wg sync.WaitGroup
	for _, s := range []*Server{e.s, replica, e.s, replica} {
		wg.Go(func() {
			ok, err := s.store.expireSandbox(ctx, tn.id, sb.Id, 0)
			if err != nil {
				t.Error(err)
			}
			if ok {
				applied.Add(1)
			}
		})
	}
	wg.Wait()
	if applied.Load() != 1 {
		t.Fatalf("expiry applied %d times", applied.Load())
	}
}

func TestCloseWaitsForRun(t *testing.T) {
	e := newEnv(t)
	s := e.newServer()
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()
	time.Sleep(100 * time.Millisecond)
	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	select {
	case <-done:
	default:
		t.Fatal("Close returned before Run")
	}
	// Run after Close returns at once; a second Close is harmless.
	if err := s.Run(context.Background()); err == nil {
		t.Error("Run after Close did not refuse")
	}
	s.Close()
}
