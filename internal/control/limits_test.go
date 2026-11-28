package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/gen/farstar/v1/farstarv1connect"
	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/egress"
	"farstar.sh/farstar/internal/relay"
	"farstar.sh/farstar/internal/token"
)

func withLimits(l Limits) envOption { return func(cfg *Config) { cfg.Limits = l } }

func (e *testEnv) admin() *Admin {
	e.t.Helper()
	a, err := OpenAdmin(context.Background(), AdminConfig{DatabaseURL: e.dbURL, Limits: e.s.limits})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(a.Close)
	return a
}

// wantLimit checks a RESOURCE_EXHAUSTED error that names the limit and
// its value.
func wantLimit(t *testing.T, err error, l Limit, value string) {
	t.Helper()
	wantCode(t, err, connect.CodeResourceExhausted)
	if msg := err.Error(); !strings.Contains(msg, string(l)) || !strings.Contains(msg, "("+value+")") {
		t.Fatalf("error %q does not name the %s limit and its value %s", msg, l, value)
	}
}

func TestParseAndFormatLimits(t *testing.T) {
	cases := []struct {
		l    Limit
		in   string
		want int64
	}{
		{LimitRunningSandboxes, "12", 12},
		{LimitRunningSandboxes, "unlimited", 0},
		{LimitRunningSandboxes, "0", 0},
		{LimitRelayBytesPerMonth, "2TiB", 2 << 40},
		{LimitRelayBytesPerMonth, "500GB", 500e9},
		{LimitEgressBytesPerDay, "1.5 GiB", 3 << 29},
	}
	for _, c := range cases {
		got, err := ParseLimit(c.l, c.in)
		if err != nil || got != c.want {
			t.Errorf("ParseLimit(%s, %q) = %d, %v; want %d", c.l, c.in, got, err, c.want)
		}
	}
	for _, bad := range []struct {
		l  Limit
		in string
	}{{LimitSessions, "-1"}, {LimitSessions, "10GB"}, {LimitRelayBytesPerDay, "lots"}} {
		if _, err := ParseLimit(bad.l, bad.in); err == nil {
			t.Errorf("ParseLimit(%s, %q) accepted", bad.l, bad.in)
		}
	}
	if got := FormatLimit(LimitRelayBytesPerMonth, 10*tib); got != "10 TiB" {
		t.Errorf("format = %q", got)
	}
	if got := FormatLimit(LimitSessions, 0); got != "unlimited" {
		t.Errorf("format = %q", got)
	}
	// Every limit has a hint or is a rate or traffic limit, and every
	// count limit has its query.
	for _, l := range LimitNames() {
		if l.isBytes() || l == LimitAPIRate || l == LimitAPIBurst {
			continue
		}
		if limitCounts[l] == "" || limitHints[l] == "" {
			t.Errorf("limit %s has no count query or hint", l)
		}
	}
}

func TestCountLimits(t *testing.T) {
	e := newEnv(t, withLimits(Limits{
		LimitRunningSandboxes: 2, LimitSandboxesPerHour: 3, LimitSessions: 1, LimitSecrets: 1,
		LimitConnections: 2, LimitPublicPorts: 1, LimitEnvironments: 1, LimitSecretStores: 1, LimitAPIKeys: 2,
	}))
	ctx := context.Background()
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	tn.connect("second", b, 1)
	_, err := tn.conns.CreateConnection(ctx, connect.NewRequest(&farstarv1.CreateConnectionRequest{
		Name: "third", Provider: fakeProvider, Credentials: map[string]string{"backend": b.name}}))
	wantLimit(t, err, LimitConnections, "2")

	// Running sandboxes, then sandboxes per hour.
	s1 := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	s2 := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Image: "x"})
	wantLimit(t, err, LimitRunningSandboxes, "2")
	if _, err := tn.sandboxes.StopSandbox(ctx, connect.NewRequest(&farstarv1.StopSandboxRequest{Id: s2.Id})); err != nil {
		t.Fatal(err)
	}
	s3 := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	// Starting the stopped one would make three running.
	_, err = tn.sandboxes.StartSandbox(ctx, connect.NewRequest(&farstarv1.StartSandboxRequest{Id: s2.Id}))
	wantLimit(t, err, LimitRunningSandboxes, "2")
	if _, err := tn.sandboxes.DeleteSandbox(ctx, connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: s3.Id})); err != nil {
		t.Fatal(err)
	}
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Image: "x"})
	wantLimit(t, err, LimitSandboxesPerHour, "3")
	// An override lifts it for this tenant only.
	if _, err := e.admin().SetLimits(ctx, tn.id, Limits{LimitSandboxesPerHour: 0}, OperatorActor("test")); err != nil {
		t.Fatal(err)
	}
	tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"})
	// Another tenant is not held back by this one's sandboxes.
	other := e.newTenant()
	other.connect("main", b, 0)
	other.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"})

	// Sessions.
	sessions := farstarv1connect.NewSessionServiceClient(http.DefaultClient, e.api.URL, bearerAuth(tn.key))
	if _, err := sessions.CreateSession(ctx, connect.NewRequest(&farstarv1.CreateSessionRequest{Name: "one", SandboxId: s1.Id})); err != nil {
		t.Fatal(err)
	}
	_, err = sessions.CreateSession(ctx, connect.NewRequest(&farstarv1.CreateSessionRequest{Name: "two", SandboxId: s1.Id}))
	wantLimit(t, err, LimitSessions, "1")

	// Secrets: replacing one is not a new one.
	put := func(name string) error {
		_, err := tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{Name: name, Value: "v", Hosts: []string{"a.example.com"}}))
		return err
	}
	if err := put("a"); err != nil {
		t.Fatal(err)
	}
	if err := put("a"); err != nil {
		t.Fatalf("replacing a secret at the limit: %v", err)
	}
	wantLimit(t, put("b"), LimitSecrets, "1")

	// Public ports: publishing the same port again is not a new one.
	ports := farstarv1connect.NewPublicPortServiceClient(http.DefaultClient, e.api.URL, bearerAuth(tn.key))
	publish := func(port int32) error {
		_, err := ports.PublishPort(ctx, connect.NewRequest(&farstarv1.PublishPortRequest{SandboxId: s1.Id, Port: port}))
		return err
	}
	if err := publish(3000); err != nil {
		t.Fatal(err)
	}
	if err := publish(3000); err != nil {
		t.Fatalf("publishing a public port again: %v", err)
	}
	wantLimit(t, publish(3001), LimitPublicPorts, "1")

	// Environments.
	conn := tn.connection("main")
	e.exec(`INSERT INTO snapshots (id, tenant_id, name, sandbox_id, connection_id, provider, provider_ref) VALUES ('snp1', $1, 's', $2, $3, 'fake', 'ref1')`,
		tn.id, s1.Id, conn.Id)
	envs := farstarv1connect.NewEnvironmentServiceClient(http.DefaultClient, e.api.URL, bearerAuth(tn.key))
	putEnv := func(name string) error {
		_, err := envs.PutEnvironment(ctx, connect.NewRequest(&farstarv1.PutEnvironmentRequest{Name: name, SnapshotId: "snp1"}))
		return err
	}
	if err := putEnv("e1"); err != nil {
		t.Fatal(err)
	}
	if err := putEnv("e1"); err != nil {
		t.Fatalf("replacing an environment at the limit: %v", err)
	}
	wantLimit(t, putEnv("e2"), LimitEnvironments, "1")

	// Secret stores, at the store level (a store needs a reachable Vault).
	e.exec(`INSERT INTO secret_stores (id, tenant_id, name, kind, credentials) VALUES ('sst1', $1, 'vault1', 'vault', '\x00')`, tn.id)
	if err := e.s.checkLimit(ctx, e.s.store.db, tn.id, LimitSecretStores, "vault1"); err != nil {
		t.Fatalf("replacing a store at the limit: %v", err)
	}
	wantLimit(t, e.s.checkLimit(ctx, e.s.store.db, tn.id, LimitSecretStores, "vault2"), LimitSecretStores, "1")

	// API keys: the tenant has one; sign-in may add one more.
	if _, err := e.s.issueSignInKey(ctx, tn.id, hashAPIKey(newAPIKey())); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.issueSignInKey(ctx, tn.id, hashAPIKey(newAPIKey()))
	var kr *keyRefusal
	if !errors.As(err, &kr) || kr.status != http.StatusTooManyRequests || !strings.Contains(kr.msg, "api_keys") {
		t.Fatalf("third API key: %v", err)
	}
}

func TestRunningLimitAndWarmPool(t *testing.T) {
	e := newEnv(t, withLimits(Limits{LimitRunningSandboxes: 2}))
	ctx := context.Background()
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	if _, err := tn.pools.PutPool(ctx, connect.NewRequest(&farstarv1.PutPoolRequest{Name: "warm", Connection: "main", Size: 3})); err != nil {
		t.Fatal(err)
	}
	// The pool fills only up to the tenant's limit.
	eventually(t, "the pool to fill to the limit", func() bool {
		if err := e.s.reconcilePools(ctx); err != nil {
			t.Fatal(err)
		}
		return tn.pool("warm").Ready == 2
	})
	for range 3 {
		if err := e.s.reconcilePools(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if creates, _ := b.counts(); creates != 2 {
		t.Fatalf("%d provider creates; the limit is 2", creates)
	}
	// A claim at the limit works: it adds no sandbox.
	claimed := tn.mustCreate(&farstarv1.CreateSandboxRequest{Pool: "warm"}).Sandbox
	if claimed.GetPool() != "warm" {
		t.Fatalf("not claimed from the pool: %+v", claimed)
	}
	// A fresh sandbox does not fit, and the pool is not refilled past it.
	_, err := tn.create(&farstarv1.CreateSandboxRequest{Image: "x"})
	wantLimit(t, err, LimitRunningSandboxes, "2")
	if err := e.s.reconcilePools(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM sandboxes WHERE tenant_id = $1 AND state IN ('pending', 'provisioning', 'running')`, tn.id); n != 2 {
		t.Fatalf("%d live sandboxes; the limit is 2", n)
	}
}

func TestAPIRateLimit(t *testing.T) {
	e := newEnv(t, withLimits(Limits{LimitAPIRate: 1, LimitAPIBurst: 3}))
	tn := e.newTenant()
	ctx := context.Background()
	list := func() error {
		_, err := tn.conns.ListConnections(ctx, connect.NewRequest(&farstarv1.ListConnectionsRequest{}))
		return err
	}
	for i := range 3 {
		if err := list(); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	err := list()
	wantCode(t, err, connect.CodeResourceExhausted)
	if !strings.Contains(err.Error(), "api_requests_per_second") || !strings.Contains(err.Error(), "1 per second") {
		t.Fatalf("message %q", err)
	}
	// Another tenant has a bucket of its own.
	other := e.newTenant()
	if _, err := other.conns.ListConnections(ctx, connect.NewRequest(&farstarv1.ListConnectionsRequest{})); err != nil {
		t.Fatal(err)
	}
	// Unlimited by override.
	if _, err := e.admin().SetLimits(ctx, tn.id, Limits{LimitAPIRate: 0}, OperatorActor("test")); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if err := list(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAPIRateLimitAcrossReplicas(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	clock := time.Now()
	a, b := newRateLimiter(), newRateLimiter()
	a.now = func() time.Time { return clock }
	b.now = a.now
	limits := func(string) (int64, int64) { return 10, 10 }
	sync := func() {
		t.Helper()
		for _, rl := range []*rateLimiter{a, b} {
			if err := rl.sync(ctx, e.s.store.db, limits); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Each replica sees the tenant once and learns of the other.
	if !a.allow("t1", 10, 10) || !b.allow("t1", 10, 10) {
		t.Fatal("first requests refused")
	}
	sync()
	sync()
	// Replica a uses up the rest of the tenant's burst...
	for i := range 9 {
		if !a.allow("t1", 10, 10) {
			t.Fatalf("a refused request %d", i)
		}
	}
	if a.allow("t1", 10, 10) {
		t.Fatal("a admitted more than its bucket")
	}
	// ...and once synced, b has no tokens left either.
	sync()
	admitted := 0
	for range 10 {
		if b.allow("t1", 10, 10) {
			admitted++
		}
	}
	if admitted > 1 {
		t.Fatalf("b admitted %d requests of a tenant whose burst a used up", admitted)
	}
	// Tokens come back with time.
	clock = clock.Add(time.Second)
	if !b.allow("t1", 10, 10) {
		t.Fatal("b refused after the bucket refilled")
	}
}

func TestTrafficGate(t *testing.T) {
	e := newEnv(t, withLimits(Limits{LimitRelayBytesPerDay: 1000, LimitRelayBytesPerMonth: 5000, LimitEgressBytesPerMonth: 0}))
	ctx := context.Background()
	tn := e.newTenant()
	g := e.s.gate
	g.ttl = 0
	if rf := g.check(ctx, tn.id, TrafficRelay); rf != nil {
		t.Fatalf("fresh tenant refused: %v", rf.reason)
	}
	g.Count(tn.id, TrafficRelay, 600)
	// Not yet flushed, but counted locally.
	g.Count(tn.id, TrafficRelay, 500)
	rf := g.check(ctx, tn.id, TrafficRelay)
	if rf == nil || rf.blocked || !strings.Contains(rf.reason, "relay_bytes_per_day") || !strings.Contains(rf.reason, "1000") {
		t.Fatalf("over the day: %+v", rf)
	}
	if err := g.flush(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT bytes FROM tenant_traffic WHERE tenant_id = $1 AND kind = 'relay'`, tn.id); n != 1100 {
		t.Fatalf("flushed %d bytes", n)
	}
	// Another replica's gate sees the same total: it is not reset by
	// reconnecting elsewhere.
	other := newTenantGate(e.s.store.db, e.s.limits, e.s.log)
	other.ttl = 0
	if rf := other.check(ctx, tn.id, TrafficRelay); rf == nil {
		t.Fatal("a second gate let the tenant through")
	}
	// Egress is unlimited here.
	g.Count(tn.id, TrafficEgress, 1<<40)
	if rf := g.check(ctx, tn.id, TrafficEgress); rf != nil {
		t.Fatalf("egress refused: %v", rf.reason)
	}
	// The month limit, after yesterday's traffic.
	yesterday := time.Now().UTC().AddDate(0, 0, -1)
	if yesterday.Month() == time.Now().UTC().Month() {
		e.exec(`INSERT INTO tenant_traffic (tenant_id, kind, day, bytes) VALUES ($1, 'relay', $2::date, 4500)`, tn.id, yesterday.Format(time.DateOnly))
		if _, err := e.admin().SetLimits(ctx, tn.id, Limits{LimitRelayBytesPerDay: 0}, OperatorActor("test")); err != nil {
			t.Fatal(err)
		}
		rf := g.check(ctx, tn.id, TrafficRelay)
		if rf == nil || !strings.Contains(rf.reason, "relay_bytes_per_month") {
			t.Fatalf("over the month: %+v", rf)
		}
	}
	// A tenant that does not exist is refused as deleted.
	if rf := g.check(ctx, "tntnosuchtenant", TrafficRelay); rf == nil || !rf.blocked {
		t.Fatalf("unknown tenant: %+v", rf)
	}
}

func TestRelayTrafficIsCounted(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	tn.connect("main", newBackend(t), 0)
	res := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"})
	c := &agentapi.Client{RelayURL: e.relay.URL, Sandbox: res.Sandbox.Id, Token: res.Token}
	if _, err := c.Exec(ctx, agentapi.ExecRequest{Cmd: []string{"sh", "-c", "head -c 50000 /dev/zero"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.gate.flush(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT COALESCE(sum(bytes), 0)::integer FROM tenant_traffic WHERE tenant_id = $1 AND kind = 'relay'`, tn.id); n < 50000 {
		t.Fatalf("counted %d relay bytes for the tenant", n)
	}
	// Over the allowance: the relay refuses with the limit's name.
	if _, err := e.admin().SetLimits(ctx, tn.id, Limits{LimitRelayBytesPerDay: 1000}, OperatorActor("test")); err != nil {
		t.Fatal(err)
	}
	e.s.gate.forget(tn.id)
	_, err := c.Exec(ctx, agentapi.ExecRequest{Cmd: []string{"true"}})
	var se *agentapi.StatusError
	if !errors.As(err, &se) || se.Code != http.StatusTooManyRequests || !strings.Contains(err.Error(), "relay_bytes_per_day") {
		t.Fatalf("exec over the allowance: %v", err)
	}
}

func TestSuspension(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.s.gate.ttl = 0
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	tn.connectAs(fakeBasicProvider, "basic", b, 1)
	if _, err := tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{Name: "tok", Value: "v", Hosts: []string{"api.example.com"}})); err != nil {
		t.Fatal(err)
	}
	res := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Secrets: []string{"tok"}})
	sb := res.Sandbox
	basic := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Connections: []string{"basic"}}).Sandbox
	ports := farstarv1connect.NewPublicPortServiceClient(http.DefaultClient, e.api.URL, bearerAuth(tn.key))
	pp, err := ports.PublishPort(ctx, connect.NewRequest(&farstarv1.PublishPortRequest{SandboxId: sb.Id, Port: 3000}))
	if err != nil {
		t.Fatal(err)
	}
	label := pp.Msg.PublicPort.Label
	resolver := e.s.PublicPortResolver()
	if _, err := resolver.ResolvePublicPort(ctx, label); err != nil {
		t.Fatal(err)
	}
	grant := egress.Sandbox{ID: sb.Id, Tenant: tn.id}
	if _, err := e.s.EgressResolver().Resolve(ctx, grant); err != nil {
		t.Fatal(err)
	}
	bystander := e.newTenant()

	a := e.admin()
	if _, err := a.Suspend(ctx, tn.id, "abuse report 42", OperatorActor("test")); err != nil {
		t.Fatal(err)
	}

	// The API key is refused with the reason.
	_, err = tn.conns.ListConnections(ctx, connect.NewRequest(&farstarv1.ListConnectionsRequest{}))
	wantCode(t, err, connect.CodePermissionDenied)
	if !strings.Contains(err.Error(), "suspended: abuse report 42") {
		t.Fatalf("message %q", err)
	}
	// Other tenants are not affected.
	if _, err := bystander.conns.ListConnections(ctx, connect.NewRequest(&farstarv1.ListConnectionsRequest{})); err != nil {
		t.Fatal(err)
	}
	// The egress proxy refuses its grant.
	_, err = e.s.EgressResolver().Resolve(ctx, grant)
	var rf *egress.Refusal
	if !errors.As(err, &rf) || rf.Code != egress.CodeAccountSuspended || rf.Status != http.StatusForbidden {
		t.Fatalf("egress: %v", err)
	}
	// The public port stops answering.
	if _, err := resolver.ResolvePublicPort(ctx, label); !errors.Is(err, relay.ErrNoPublicPort) {
		t.Fatalf("public port of a suspended tenant: %v", err)
	}
	// The relay refuses its requests and its agents, and closes the
	// tunnels it holds.
	c := &agentapi.Client{RelayURL: e.relay.URL, Sandbox: sb.Id, Token: res.Token}
	_, err = c.Info(ctx)
	var se *agentapi.StatusError
	if !errors.As(err, &se) || se.Code != http.StatusForbidden || !strings.Contains(err.Error(), "suspended") {
		t.Fatalf("relay request of a suspended tenant: %v", err)
	}
	agentTok, err := e.s.signToken(tn.id, sb.Id, time.Now().Add(time.Hour), token.ScopeAgent)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, e.relay.URL+"/agent/connect?class=control", nil)
	req.Header.Set("Authorization", "Bearer "+agentTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("agent connect of a suspended tenant: %d", resp.StatusCode)
	}
	eventually(t, "the relay to close the suspended tenant's tunnels", func() bool { return !e.relayRL.Status(sb.Id).Connected })

	// The reconciler stops what can stop and deletes what cannot.
	if err := e.s.enforceSuspensions(ctx); err != nil {
		t.Fatal(err)
	}
	stateOf := func(id string) string {
		var st string
		if err := e.s.store.db.QueryRow(ctx, `SELECT state FROM sandboxes WHERE id = $1`, id).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := stateOf(sb.Id); st != stateStopped {
		t.Fatalf("sandbox of a suspended tenant is %s", st)
	}
	if st := stateOf(basic.Id); st != stateDeleted {
		t.Fatalf("sandbox without stop support is %s", st)
	}
	// Nothing was deleted from the database.
	if n := e.count(`SELECT count(*) FROM secrets WHERE tenant_id = $1`, tn.id); n != 1 {
		t.Fatalf("%d secrets left", n)
	}
	// Pools are not refilled.
	e.exec(`INSERT INTO pools (id, tenant_id, name, connection_id, size, max_age_seconds)
		SELECT 'pol1', $1, 'p', id, 2, 3600 FROM connections WHERE tenant_id = $1 AND name = 'main'`, tn.id)
	if err := e.s.reconcilePools(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM sandboxes WHERE pool_id = 'pol1'`); n != 0 {
		t.Fatalf("a suspended tenant's pool got %d sandboxes", n)
	}

	// Unsuspend: the key works, the sandbox stays stopped until started.
	if _, err := a.Unsuspend(ctx, tn.id, OperatorActor("test")); err != nil {
		t.Fatal(err)
	}
	if got := tn.getSandbox(sb.Id); got.State != farstarv1.SandboxState_SANDBOX_STATE_STOPPED {
		t.Fatalf("after unsuspend the sandbox is %s", got.State)
	}
	if _, err := resolver.ResolvePublicPort(ctx, label); err != nil {
		t.Fatalf("public port after unsuspend: %v", err)
	}
	evs, err := a.Audit(ctx, tn.id, time.Time{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, ev := range evs {
		actions = append(actions, ev.Action)
	}
	if !strings.Contains(strings.Join(actions, ","), AuditUnsuspended+","+AuditSuspended) {
		t.Fatalf("audit actions %v", actions)
	}
}

func TestDeletionSurvivesPartialFailure(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	for range 2 {
		tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"})
	}
	if _, err := tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{Name: "s", Value: "v", Hosts: []string{"a.example.com"}})); err != nil {
		t.Fatal(err)
	}
	e.s.gate.Count(tn.id, TrafficRelay, 10)
	if err := e.s.gate.flush(ctx); err != nil {
		t.Fatal(err)
	}
	bystander := e.newTenant()
	bystander.connect("main", b, 0)
	kept := bystander.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox

	// The provider fails the deletes: the first attempt stops part-way.
	b.set(func(b *fakeBackend) { b.deleteErr = errTest })
	a := e.admin()
	if _, err := a.RequestDeletion(ctx, tn.id, false, OperatorActor("test")); err != nil {
		t.Fatal(err)
	}
	_, err := tn.conns.ListConnections(ctx, connect.NewRequest(&farstarv1.ListConnectionsRequest{}))
	wantCode(t, err, connect.CodePermissionDenied)
	if err := e.s.processDeletions(ctx); err != nil {
		t.Fatal(err)
	}
	exists, derr, err := a.TenantExists(ctx, tn.id)
	if err != nil || !exists || !strings.Contains(derr, "provider sandbox deletes failed") {
		t.Fatalf("after a failed attempt: exists=%v error=%q %v", exists, derr, err)
	}
	if n := len(b.live()); n != 3 {
		t.Fatalf("%d provider sandboxes after the failed attempt", n)
	}
	// Running it again (the operator re-queues it) finishes the job.
	b.set(func(b *fakeBackend) { b.deleteErr = nil })
	if _, err := a.RequestDeletion(ctx, tn.id, false, OperatorActor("test")); err != nil {
		t.Fatal(err)
	}
	if err := e.s.processDeletions(ctx); err != nil {
		t.Fatal(err)
	}
	if exists, derr, _ := a.TenantExists(ctx, tn.id); exists {
		t.Fatalf("tenant still exists: %s", derr)
	}
	if live := b.live(); len(live) != 1 || live[0] != kept.ProviderSandboxId {
		t.Fatalf("provider sandboxes left: %v (want only the bystander's)", live)
	}
	for _, table := range []string{"sandboxes", "secrets", "connections", "api_keys", "usage_events", "provider_cleanups", "tenant_traffic", "api_rate_counts"} {
		if n := e.count(`SELECT count(*) FROM `+table+` WHERE tenant_id = $1`, tn.id); n != 0 {
			t.Errorf("%d rows left in %s", n, table)
		}
	}
	if got := bystander.getSandbox(kept.Id); got.State != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
		t.Fatalf("bystander's sandbox is %s", got.State)
	}
	evs, err := a.Audit(ctx, tn.id, time.Time{}, 10)
	if err != nil || len(evs) == 0 || evs[0].Action != AuditDeleted || evs[0].Actor != actorSystem {
		t.Fatalf("audit after deletion: %+v %v", evs, err)
	}
	// Running it once more is harmless.
	if _, err := a.RequestDeletion(ctx, tn.id, false, OperatorActor("test")); !errors.Is(err, ErrNoTenant) {
		t.Fatalf("deleting a deleted tenant: %v", err)
	}
	if err := e.s.processDeletions(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSelfServiceDeletionRevokesBoat(t *testing.T) {
	fb := newFakeBoat(t)
	e := newBoatEnv(t, fb)
	ctx := context.Background()
	tok := signIn(t, e)
	key, tenant := tok["api_key"], tok["tenant_id"]

	post := func(key string) (int, map[string]string) {
		req, _ := http.NewRequest(http.MethodPost, e.api.URL+"/auth/account/delete", nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		out := map[string]string{}
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	if status, _ := post(""); status != http.StatusUnauthorized {
		t.Fatalf("without a key: %d", status)
	}
	// An operator-made tenant cannot delete itself.
	op := e.newTenant()
	if status, body := post(op.key); status != http.StatusForbidden || !strings.Contains(body["error_description"], "operator") {
		t.Fatalf("operator tenant: %d %v", status, body)
	}
	status, body := post(key)
	if status != http.StatusAccepted || body["status"] != "deletion_queued" || body["tenant_id"] != tenant {
		t.Fatalf("delete: %d %v", status, body)
	}
	// The key stops working at once.
	_, err := e.clients(key).conns.ListConnections(ctx, connect.NewRequest(&farstarv1.ListConnectionsRequest{}))
	wantCode(t, err, connect.CodePermissionDenied)
	if err := e.s.processDeletions(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM tenants WHERE id = $1`, tenant); n != 0 {
		t.Fatal("tenant not deleted")
	}
	if _, _, revoked := fb.snapshot(); len(revoked) == 0 {
		t.Fatal("the boat grant was not revoked")
	}
	evs, err := e.admin().Audit(ctx, tenant, time.Time{}, 20)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, ev := range evs {
		actions = append(actions, ev.Action+"/"+ev.Actor)
	}
	joined := strings.Join(actions, ",")
	for _, want := range []string{AuditDeleted + "/system", AuditDeleteRequested + "/tenant:" + tenant, AuditAPIKeyCreated, AuditSignIn} {
		if !strings.Contains(joined, want) {
			t.Errorf("audit %v lacks %s", actions, want)
		}
	}
	// Signing in again makes a new, empty account.
	again := signIn(t, e)
	if again["tenant_id"] == tenant || again["tenant_id"] == "" {
		t.Fatalf("sign-in after deletion: %v", again)
	}
}

func TestTakedowns(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	tn.connect("main", newBackend(t), 0)
	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	ports := farstarv1connect.NewPublicPortServiceClient(http.DefaultClient, e.api.URL, bearerAuth(tn.key))
	pp, err := ports.PublishPort(ctx, connect.NewRequest(&farstarv1.PublishPortRequest{SandboxId: sb.Id, Port: 3000}))
	if err != nil {
		t.Fatal(err)
	}
	a := e.admin()
	if _, err := a.TakedownPublicPort(ctx, "not-a-label", "", OperatorActor("test")); err == nil {
		t.Fatal("bad label accepted")
	}
	td, err := a.TakedownPublicPort(ctx, pp.Msg.PublicPort.Url+"/some/path", "phishing", OperatorActor("test"))
	if err != nil || td.SandboxID != sb.Id || td.TenantID != tn.id || td.Port != 3000 {
		t.Fatalf("port takedown = %+v, %v", td, err)
	}
	if _, err := e.s.PublicPortResolver().ResolvePublicPort(ctx, td.Label); !errors.Is(err, relay.ErrNoPublicPort) {
		t.Fatalf("taken-down port resolves: %v", err)
	}
	// A sandbox by its preview hostname.
	td, err = a.TakedownSandbox(ctx, "8080-"+sb.Id+".preview.test", "malware", OperatorActor("test"))
	if err != nil || td.SandboxID != sb.Id {
		t.Fatalf("sandbox takedown = %+v, %v", td, err)
	}
	if got := tn.getSandbox(sb.Id); got.State != farstarv1.SandboxState_SANDBOX_STATE_DELETED {
		t.Fatalf("sandbox is %s", got.State)
	}
	if n := e.count(`SELECT count(*) FROM provider_cleanups WHERE sandbox_id = $1`, sb.Id); n != 1 {
		t.Fatalf("%d provider deletes queued", n)
	}
	evs, err := a.Audit(ctx, "", time.Time{}, 10)
	if err != nil || len(evs) < 2 || evs[0].Action != AuditTakedownSandbox || evs[1].Action != AuditTakedownPort || evs[0].Detail["reason"] != "malware" {
		t.Fatalf("audit = %+v, %v", evs, err)
	}
}

func TestTrustedProxyHeader(t *testing.T) {
	req := func(remote string, h map[string][]string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = remote
		for k, v := range h {
			r.Header[k] = v
		}
		return r
	}
	none, err := clientIPFunc("", 0)
	if err != nil {
		t.Fatal(err)
	}
	// Not configured: a header is never trusted.
	if got := none(req("10.0.0.1:5000", map[string][]string{"X-Forwarded-For": {"1.2.3.4"}, "Fly-Client-Ip": {"1.2.3.4"}})); got != "10.0.0.1" {
		t.Fatalf("untrusted header used: %s", got)
	}
	fly, _ := clientIPFunc("Fly-Client-IP", 0)
	if got := fly(req("10.0.0.1:5000", map[string][]string{"Fly-Client-Ip": {"203.0.113.9"}})); got != "203.0.113.9" {
		t.Fatalf("Fly-Client-IP: %s", got)
	}
	for _, h := range [][]string{nil, {"garbage"}, {"1.1.1.1", "2.2.2.2"}} {
		if got := fly(req("10.0.0.1:5000", map[string][]string{"Fly-Client-Ip": h})); got != "10.0.0.1" {
			t.Fatalf("Fly-Client-IP %v: %s, want the socket address", h, got)
		}
	}
	xff1, _ := clientIPFunc("x-forwarded-for", 1)
	xff2, _ := clientIPFunc("X-Forwarded-For", 2)
	spoofed := map[string][]string{"X-Forwarded-For": {"6.6.6.6, 198.51.100.7", "192.0.2.1"}}
	if got := xff1(req("10.0.0.1:5000", spoofed)); got != "192.0.2.1" {
		t.Fatalf("XFF with 1 hop: %s", got)
	}
	if got := xff2(req("10.0.0.1:5000", spoofed)); got != "198.51.100.7" {
		t.Fatalf("XFF with 2 hops: %s", got)
	}
	if got := xff2(req("10.0.0.1:5000", map[string][]string{"X-Forwarded-For": {"192.0.2.1"}})); got != "10.0.0.1" {
		t.Fatalf("XFF with too few entries: %s", got)
	}
	if _, err := clientIPFunc("X-Forwarded-For: 2", 0); err == nil {
		t.Fatal("a bad header name was accepted")
	}

	// End to end: the sign-in rate limit counts the address the proxy
	// reports, not the proxy's own.
	e := newEnv(t, func(cfg *Config) { cfg.TrustedProxyHeader = "Fly-Client-IP" })
	e.s.tune.authRate = 2
	h := e.s.limited(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	hit := func(client string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req("10.9.9.9:443", map[string][]string{"Fly-Client-Ip": {client}}))
		return w.Code
	}
	for range 2 {
		if code := hit("203.0.113.1"); code != http.StatusOK {
			t.Fatalf("first requests: %d", code)
		}
	}
	if code := hit("203.0.113.1"); code != http.StatusTooManyRequests {
		t.Fatalf("third request of one client: %d", code)
	}
	if code := hit("203.0.113.2"); code != http.StatusOK {
		t.Fatalf("another client behind the same proxy was limited: %d", code)
	}
}
