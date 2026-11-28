package control

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/egress"
	"farstar.sh/farstar/internal/token"
)

// A sandbox with allowed hosts and no secrets still gets a grant, a CA and
// the proxy environment.
func TestAllowedHostsWithoutSecrets(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)

	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", AllowedHosts: []string{"pypi.org", "*.pythonhosted.org"}}).Sandbox
	if len(sb.AllowedHosts) != 2 || sb.PreviewScheme != "http" {
		t.Fatalf("sandbox allowed_hosts=%v preview_scheme=%q", sb.AllowedHosts, sb.PreviewScheme)
	}
	psb := b.get(sb.ProviderSandboxId)
	env := psb.spec.Env
	proxy, err := url.Parse(env["HTTPS_PROXY"])
	if err != nil || proxy.Scheme != "https" || proxy.Host != "egress.test" {
		t.Fatalf("HTTPS_PROXY = %q, %v", env["HTTPS_PROXY"], err)
	}
	if env["SSL_CERT_FILE"] != bundlePath || env["NODE_EXTRA_CA_CERTS"] != caPath {
		t.Errorf("trust env = %v", env)
	}
	block, _ := pem.Decode(b.file(psb.id, caPath))
	if block == nil {
		t.Fatal("no grant CA was installed")
	}
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil || len(ca.PermittedDNSDomains) != 2 {
		t.Fatalf("grant CA permits %v, %v", ca.PermittedDNSDomains, err)
	}
	grant, err := e.s.EgressResolver().Resolve(ctx, egress.Sandbox{ID: sb.Id, Tenant: tn.id})
	if err != nil {
		t.Fatal(err)
	}
	if err := grant.Validate(); err != nil || len(grant.Secrets) != 0 || len(grant.AllowedHosts) != 2 {
		t.Fatalf("grant = %d secrets, allowed %v, %v", len(grant.Secrets), grant.AllowedHosts, err)
	}
	if !grant.AllowsHost("files.pythonhosted.org") || !grant.AllowsHost("pypi.org") || grant.AllowsHost("example.com") {
		t.Error("the grant allows the wrong hosts")
	}
	// The egress token lives as long as the sandbox may: with no expiry,
	// that is the grant horizon, and the grant is what revokes it.
	egressToken, _ := proxy.User.Password()
	claims, err := token.Verify(e.pub, egressToken, time.Now())
	if err != nil || !claims.Has(token.ScopeEgress) {
		t.Fatalf("egress token: %+v %v", claims, err)
	}
	if d := time.Until(time.Unix(claims.Expires, 0)); d < e.s.tune.grantTTL-time.Hour {
		t.Errorf("egress token of a sandbox without expiry lives %s", d)
	}
	if time.Until(ca.NotAfter) < e.s.tune.grantTTL {
		t.Errorf("grant CA expires %s, before the egress token", ca.NotAfter)
	}
	if _, err := tn.sandboxes.DeleteSandbox(ctx, connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.EgressResolver().Resolve(ctx, egress.Sandbox{ID: sb.Id}); !errors.Is(err, egress.ErrNoGrant) {
		t.Errorf("the grant outlived the sandbox: %v", err)
	}

	// Boot-time settings cannot be applied to a pooled sandbox.
	if _, err := tn.pools.PutPool(ctx, connect.NewRequest(&farstarv1.PutPoolRequest{Name: "warm", Connection: "main", Size: 0})); err != nil {
		t.Fatal(err)
	}
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Pool: "warm", AllowedHosts: []string{"pypi.org"}})
	wantCode(t, err, connect.CodeInvalidArgument)
	if !strings.Contains(err.Error(), "allowed_hosts") {
		t.Errorf("unhelpful error: %v", err)
	}
	for _, bad := range []string{"https://pypi.org", "10.0.0.1", "pypi.org:443", "*"} {
		_, err := tn.create(&farstarv1.CreateSandboxRequest{Image: "x", AllowedHosts: []string{bad}})
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("allowed host %q: %v", bad, err)
		}
	}

	// Without an egress proxy there is nothing to allow hosts on.
	bare := e.newServer(withoutEgress)
	_, err = sandboxAPI{bare}.CreateSandbox(context.WithValue(ctx, tenantKey{}, tn.id), connect.NewRequest(&farstarv1.CreateSandboxRequest{Image: "x", AllowedHosts: []string{"pypi.org"}}))
	wantCode(t, err, connect.CodeFailedPrecondition)
}

func TestPreviewScheme(t *testing.T) {
	for raw, want := range map[string]string{"https://relay.example.com": "https", "http://localhost:8081/": "http"} {
		u, err := parseBaseURL("RelayPublicURL", raw)
		if err != nil {
			t.Fatal(err)
		}
		s := &Server{relayURL: u}
		if got := s.sandboxProto(&sandboxRow{}, nil).PreviewScheme; got != want {
			t.Errorf("preview scheme for %s = %q, want %q", raw, got, want)
		}
	}
}

func TestGetUsage(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn, other := e.newTenant(), e.newTenant()
	usage := farstarUsageClient(e, tn.key)

	// The period is ten hours, starting twenty hours ago.
	t0 := time.Now().Add(-20 * time.Hour).Truncate(time.Second)
	at := func(h float64) time.Time { return t0.Add(time.Duration(h * float64(time.Hour))) }
	event := func(tenant, sandbox, conn, kind string, when time.Time) {
		e.exec(`INSERT INTO usage_events (tenant_id, sandbox_id, kind, at, connection_id, provider) VALUES ($1, $2, $3, $4, $5, 'fake')`,
			tenant, sandbox, kind, when, conn)
	}
	// s1 on c1: started before the period, stopped and started again in it.
	event(tn.id, "s1", "c1", "started", at(-2))
	event(tn.id, "s1", "c1", "stopped", at(1)) // 1h in the period
	event(tn.id, "s1", "c1", "started", at(2))
	event(tn.id, "s1", "c1", "deleted", at(3)) // +1h
	// s2 on c2: started near the end of the period and still running.
	event(tn.id, "s2", "c2", "started", at(9)) // 1h up to the end
	// s3 on c1: over before the period began.
	event(tn.id, "s3", "c1", "started", at(-5))
	event(tn.id, "s3", "c1", "deleted", at(-4))
	// s4 on c2: started after the period ended.
	event(tn.id, "s4", "c2", "started", at(11))
	event(tn.id, "s4", "c2", "deleted", at(12))
	// s5 on c1: started before the period and never stopped: all ten hours.
	event(tn.id, "s5", "c1", "started", at(-1))
	// Another tenant's sandbox on a connection of the same name.
	event(other.id, "o1", "c1", "started", at(0))

	res, err := usage.GetUsage(ctx, connect.NewRequest(&farstarv1.GetUsageRequest{Start: timestamppb.New(at(0)), End: timestamppb.New(at(10))}))
	if err != nil {
		t.Fatal(err)
	}
	got := res.Msg
	if !got.Start.AsTime().Equal(at(0)) || !got.End.AsTime().Equal(at(10)) {
		t.Errorf("period = %v .. %v", got.Start.AsTime(), got.End.AsTime())
	}
	if got.SandboxSeconds != 13*3600 || got.Sandboxes != 3 {
		t.Errorf("total = %d seconds over %d sandboxes, want %d over 3", got.SandboxSeconds, got.Sandboxes, 13*3600)
	}
	if len(got.Connections) != 2 {
		t.Fatalf("connections = %v", got.Connections)
	}
	c1, c2 := got.Connections[0], got.Connections[1]
	if c1.ConnectionId != "c1" || c1.SandboxSeconds != 12*3600 || c1.Sandboxes != 2 || c1.Provider != "fake" {
		t.Errorf("c1 = %v, want 12h over s1 and s5", c1)
	}
	if c2.ConnectionId != "c2" || c2.SandboxSeconds != 3600 || c2.Sandboxes != 1 {
		t.Errorf("c2 = %v, want 1h for s2", c2)
	}

	// Defaults: the last 30 days up to now. s2 and s5 are still running and
	// count up to now; s4 is now inside the period.
	began := time.Now()
	res, err = usage.GetUsage(ctx, connect.NewRequest(&farstarv1.GetUsageRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	got = res.Msg
	if d := got.End.AsTime().Sub(began); d < 0 || d > 5*time.Second {
		t.Errorf("default end is %s from now", d)
	}
	if d := got.End.AsTime().Sub(got.Start.AsTime()); d != 30*24*time.Hour {
		t.Errorf("default period is %s", d)
	}
	// s1 4h, s2 11h, s3 1h, s4 1h, s5 21h.
	want := int64(38 * 3600)
	if got.Sandboxes != 5 || got.SandboxSeconds < want-5 || got.SandboxSeconds > want+10 {
		t.Errorf("default period: %d seconds over %d sandboxes, want about %d over 5", got.SandboxSeconds, got.Sandboxes, want)
	}
	// An end in the future does not count time that has not happened.
	res, err = usage.GetUsage(ctx, connect.NewRequest(&farstarv1.GetUsageRequest{Start: timestamppb.New(at(0)), End: timestamppb.New(time.Now().Add(100 * time.Hour))}))
	if err != nil || res.Msg.End.AsTime().After(time.Now().Add(time.Second)) {
		t.Errorf("future end: %v %v", res, err)
	}

	_, err = usage.GetUsage(ctx, connect.NewRequest(&farstarv1.GetUsageRequest{Start: timestamppb.New(at(5)), End: timestamppb.New(at(5))}))
	wantCode(t, err, connect.CodeInvalidArgument)
	_, err = farstarUsageClient(e, "").GetUsage(ctx, connect.NewRequest(&farstarv1.GetUsageRequest{}))
	wantCode(t, err, connect.CodeUnauthenticated)

	// The other tenant sees only its own sandbox.
	res, err = farstarUsageClient(e, other.key).GetUsage(ctx, connect.NewRequest(&farstarv1.GetUsageRequest{Start: timestamppb.New(at(0)), End: timestamppb.New(at(10))}))
	if err != nil || res.Msg.Sandboxes != 1 || res.Msg.SandboxSeconds != 10*3600 {
		t.Errorf("other tenant: %v %v", res, err)
	}
	// A tenant with nothing gets zeros, not an error.
	res, err = farstarUsageClient(e, e.newTenant().key).GetUsage(ctx, connect.NewRequest(&farstarv1.GetUsageRequest{}))
	if err != nil || res.Msg.Sandboxes != 0 || res.Msg.SandboxSeconds != 0 || len(res.Msg.Connections) != 0 {
		t.Errorf("empty tenant: %v %v", res, err)
	}
}

// agentClaims returns the claims of the token a sandbox's agent was last
// started with.
func agentClaims(t *testing.T, e *testEnv, b *fakeBackend, providerID string) token.Claims {
	t.Helper()
	b.mu.Lock()
	tok := b.sandboxes[providerID].agentToken
	b.mu.Unlock()
	claims, err := token.Verify(e.pub, tok, time.Now())
	if err != nil {
		t.Fatalf("agent token: %v", err)
	}
	return claims
}

func TestAgentTokenRenewal(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	tokenExpiry := func(id string) time.Time {
		t.Helper()
		row, err := e.s.store.sandboxAny(ctx, tn.id, id)
		if err != nil || row.AgentTokenExpiresAt == nil {
			t.Fatalf("no agent token expiry recorded for %s: %v", id, err)
		}
		return *row.AgentTokenExpiresAt
	}
	connected := func(id string) bool {
		ok, err := e.s.agentConnected(ctx, tn.id, id)
		return err == nil && ok
	}
	due := func(id string) {
		t.Helper()
		e.exec(`UPDATE sandboxes SET token_renew_attempt_at = NULL WHERE id = $1`, id)
	}

	// Token lifetimes as issued: a day, or the sandbox's own life if shorter.
	longLived := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	claims := agentClaims(t, e, b, longLived.ProviderSandboxId)
	if d := time.Until(time.Unix(claims.Expires, 0)); d < 23*time.Hour || d > 25*time.Hour || !claims.Has(token.ScopeAgent) || len(claims.Scopes) != 1 {
		t.Fatalf("agent token lives %s with scopes %v, want about a day and only the agent scope", d, claims.Scopes)
	}
	if d := time.Until(tokenExpiry(longLived.Id)); d < 23*time.Hour || d > 25*time.Hour {
		t.Fatalf("recorded expiry is %s away", d)
	}
	short := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Lifetime: durationpb.New(time.Hour)}).Sandbox
	if got := time.Unix(agentClaims(t, e, b, short.ProviderSandboxId).Expires, 0).Sub(short.ExpiresAt.AsTime()); got < -time.Second || got > time.Second {
		t.Errorf("agent token of a one-hour sandbox ends %s from the sandbox", got)
	}
	// Nothing is due yet: tokens are fresh, and a token that already lasts
	// until the sandbox expires can never be extended.
	if err := e.s.renewTokens(ctx); err != nil {
		t.Fatal(err)
	}
	e.s.tune.tokenRenewBefore = 48 * time.Hour
	due(short.Id)
	e.exec(`UPDATE sandboxes SET token_renew_attempt_at = now() WHERE id = $1`, longLived.Id)
	if err := e.s.renewTokens(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.s.stats.tokenPushes.Load(); n != 0 {
		t.Fatalf("%d tokens renewed, want none", n)
	}

	// --- A tunnel outlives its first token -----------------------------------
	e.s.tune.agentTokenTTL = 3 * time.Second
	created := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"})
	sb := created.Sandbox
	began := time.Now()
	starts := b.agentStarts()
	e.s.tune.agentTokenTTL = 24 * time.Hour
	if err := e.s.renewTokens(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.s.stats.tokenPushes.Load(); n != 1 {
		t.Fatalf("%d tokens pushed, want 1", n)
	}
	if d := time.Until(tokenExpiry(sb.Id)); d < 23*time.Hour {
		t.Fatalf("after renewal the token expires in %s", d)
	}
	// A second pass right away does not push again.
	if err := e.s.renewTokens(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.s.stats.tokenPushes.Load(); n != 1 {
		t.Fatalf("%d tokens pushed after a second pass, want still 1", n)
	}
	time.Sleep(time.Until(began.Add(4500 * time.Millisecond)))
	if !connected(sb.Id) {
		t.Fatal("the agent lost its relay connection when its first token expired")
	}
	ac := &agentapi.Client{RelayURL: e.relay.URL, Sandbox: sb.Id, Token: created.Token}
	if res, err := ac.Exec(ctx, agentapi.ExecRequest{Cmd: []string{"echo", "alive"}}); err != nil || strings.TrimSpace(string(res.Stdout)) != "alive" {
		t.Fatalf("exec after the first token expired: %q %v", res.Stdout, err)
	}
	if b.agentStarts() != starts || e.s.stats.tokenRestarts.Load() != 0 {
		t.Fatal("the agent was restarted; the token should have been pushed to the running agent")
	}

	// --- An agent that cannot be reached -------------------------------------
	uploads := e.s.stats.agentUploads.Load()
	b.killAgent(sb.ProviderSandboxId)
	eventually(t, "the agent to be gone", func() bool { return !connected(sb.Id) })
	// Plenty of time left: keep trying the push, do not disturb the sandbox.
	e.exec(`UPDATE sandboxes SET agent_token_expires_at = now() + interval '6 hours', token_renew_attempt_at = NULL WHERE id = $1`, sb.Id)
	e.exec(`UPDATE sandboxes SET token_renew_attempt_at = now() WHERE id <> $1`, sb.Id)
	if err := e.s.renewTokens(ctx); err != nil {
		t.Fatal(err)
	}
	if b.agentStarts() != starts || connected(sb.Id) {
		t.Fatal("the agent was restarted although its token was not about to expire")
	}
	if d := time.Until(tokenExpiry(sb.Id)); d > 7*time.Hour {
		t.Fatal("a failed push was recorded as a renewal")
	}
	// Retries are spaced out.
	if err := e.s.renewTokens(ctx); err != nil {
		t.Fatal(err)
	}
	// About to expire (or expired: the agent is then locked out of the
	// relay for good): restart it through the provider with a fresh token.
	e.exec(`UPDATE sandboxes SET agent_token_expires_at = now() - interval '1 minute', token_renew_attempt_at = NULL WHERE id = $1`, sb.Id)
	if err := e.s.renewTokens(ctx); err != nil {
		t.Fatal(err)
	}
	if e.s.stats.tokenRestarts.Load() != 1 || b.agentStarts() != starts+1 || !connected(sb.Id) {
		t.Fatalf("restarts=%d starts=%d connected=%v, want the agent restarted once", e.s.stats.tokenRestarts.Load(), b.agentStarts()-starts, connected(sb.Id))
	}
	if d := time.Until(time.Unix(agentClaims(t, e, b, sb.ProviderSandboxId).Expires, 0)); d < 23*time.Hour {
		t.Errorf("the restarted agent got a token for %s", d)
	}
	if e.s.stats.agentUploads.Load() != uploads {
		t.Error("restarting the agent uploaded the binary again")
	}

	// --- Stop and start ------------------------------------------------------
	e.exec(`UPDATE sandboxes SET agent_token_expires_at = now() + interval '1 minute' WHERE id = $1`, sb.Id)
	if _, err := tn.sandboxes.StopSandbox(ctx, connect.NewRequest(&farstarv1.StopSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	// A stopped sandbox is not renewed...
	due(sb.Id)
	pushes, restarts := e.s.stats.tokenPushes.Load(), e.s.stats.tokenRestarts.Load()
	if err := e.s.renewTokens(ctx); err != nil {
		t.Fatal(err)
	}
	if e.s.stats.tokenPushes.Load() != pushes || e.s.stats.tokenRestarts.Load() != restarts {
		t.Fatal("a stopped sandbox was renewed")
	}
	// ...it gets a fresh token when it starts.
	if _, err := tn.sandboxes.StartSandbox(ctx, connect.NewRequest(&farstarv1.StartSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	if d := time.Until(time.Unix(agentClaims(t, e, b, sb.ProviderSandboxId).Expires, 0)); d < 23*time.Hour {
		t.Errorf("the agent token after start lives %s", d)
	}
	if d := time.Until(tokenExpiry(sb.Id)); d < 23*time.Hour {
		t.Errorf("the recorded expiry after start is %s away", d)
	}
}

// gzipAgent writes farstar-agent-linux-<arch>.gz next to the plain agent.
func gzipAgent(t *testing.T, dir, arch string) {
	t.Helper()
	plain, err := os.ReadFile(filepath.Join(dir, "farstar-agent-linux-"+arch))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(plain)
	_ = zw.Close()
	if err := os.WriteFile(filepath.Join(dir, "farstar-agent-linux-"+arch+".gz"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAgentInstall(t *testing.T) {
	const want = "agent binary for amd64"
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	newConn := func(name string) *fakeBackend {
		b := newBackend(t)
		tn.connect(name, b, 0)
		return b
	}
	create := func(name string) *farstarv1.Sandbox {
		t.Helper()
		return tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Connections: []string{name}}).Sandbox
	}
	plainPath, gzPath := agentPath+".new", agentPath+".gz"

	// Only the plain binary is available: it is uploaded and verified.
	b := newConn("plain")
	sb := create("plain")
	if b.written(plainPath) != 1 || b.written(gzPath) != 0 || string(b.file(sb.ProviderSandboxId, agentPath)) != want {
		t.Fatalf("plain upload: writes plain=%d gz=%d, installed %q", b.written(plainPath), b.written(gzPath), b.file(sb.ProviderSandboxId, agentPath))
	}
	if b.file(sb.ProviderSandboxId, plainPath) != nil {
		t.Error("the staging file was left behind")
	}

	// A restart finds the right agent in place: nothing is uploaded, only
	// the start step runs.
	starts := b.agentStarts()
	if _, err := tn.sandboxes.StopSandbox(ctx, connect.NewRequest(&farstarv1.StopSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.sandboxes.StartSandbox(ctx, connect.NewRequest(&farstarv1.StartSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	if b.written(plainPath) != 1 || b.agentStarts() != starts+1 {
		t.Fatalf("restart: %d uploads, %d starts", b.written(plainPath), b.agentStarts()-starts)
	}

	// So does a sandbox restored from a snapshot that contains the agent.
	snap, err := tn.sandboxes.CreateSnapshot(ctx, connect.NewRequest(&farstarv1.CreateSnapshotRequest{SandboxId: sb.Id, Name: "base"}))
	if err != nil {
		t.Fatal(err)
	}
	reuses := e.s.stats.agentReuses.Load()
	restored := tn.mustCreate(&farstarv1.CreateSandboxRequest{SnapshotId: snap.Msg.Snapshot.Id}).Sandbox
	if b.written(plainPath) != 1 || b.written(gzPath) != 0 {
		t.Fatalf("restore from a snapshot with the agent uploaded it again (%d plain, %d gz)", b.written(plainPath), b.written(gzPath))
	}
	if e.s.stats.agentReuses.Load() != reuses+1 || restored.State != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
		t.Fatalf("restore: reuses=%d state=%s", e.s.stats.agentReuses.Load()-reuses, restored.State)
	}
	// A snapshot holding another agent version does not count as a match.
	b.set(func(b *fakeBackend) {
		for _, files := range b.snapshotFiles {
			files[agentPath] = []byte("an older agent")
		}
	})
	stale := tn.mustCreate(&farstarv1.CreateSandboxRequest{SnapshotId: snap.Msg.Snapshot.Id}).Sandbox
	if b.written(plainPath) != 2 || string(b.file(stale.ProviderSandboxId, agentPath)) != want {
		t.Fatalf("an outdated agent was not replaced: %d uploads, installed %q", b.written(plainPath), b.file(stale.ProviderSandboxId, agentPath))
	}

	// With a compressed binary in AgentDir, that is what goes over the wire.
	gzipAgent(t, e.agentFS, "amd64")
	b = newConn("gz")
	sb = create("gz")
	if b.written(gzPath) != 1 || b.written(plainPath) != 0 || string(b.file(sb.ProviderSandboxId, agentPath)) != want {
		t.Fatalf("gzip upload: writes gz=%d plain=%d, installed %q", b.written(gzPath), b.written(plainPath), b.file(sb.ProviderSandboxId, agentPath))
	}
	if b.file(sb.ProviderSandboxId, gzPath) != nil {
		t.Error("the compressed upload was left behind")
	}

	// A sandbox without gzip gets the plain binary.
	b = newConn("nogzip")
	b.set(func(b *fakeBackend) { b.noGzip = true })
	sb = create("nogzip")
	if b.written(plainPath) != 1 || b.written(gzPath) != 0 || string(b.file(sb.ProviderSandboxId, agentPath)) != want {
		t.Fatalf("no gzip: writes plain=%d gz=%d", b.written(plainPath), b.written(gzPath))
	}

	// Without sha256sum nothing can be verified or recognised: install
	// works, and a restart uploads again.
	b = newConn("nosha")
	b.set(func(b *fakeBackend) { b.noSHA256 = true })
	sb = create("nosha")
	if _, err := tn.sandboxes.StopSandbox(ctx, connect.NewRequest(&farstarv1.StopSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.sandboxes.StartSandbox(ctx, connect.NewRequest(&farstarv1.StartSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	if b.written(gzPath) != 2 {
		t.Fatalf("no sha256sum: %d uploads over a create and a restart, want 2", b.written(gzPath))
	}

	// A corrupted upload is caught by the checksum and the sandbox is not
	// handed out (nor left behind).
	b = newConn("corrupt")
	b.set(func(b *fakeBackend) { b.corruptUploads = true })
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Image: "x", Connections: []string{"corrupt"}})
	wantCode(t, err, connect.CodeUnavailable)
	if !strings.Contains(err.Error(), "SHA-256") {
		t.Errorf("error does not mention the checksum: %v", err)
	}
	if len(b.live()) != 0 || b.agentStarts() != 0 {
		t.Fatalf("after a corrupted upload: live %v, %d agent starts", b.live(), b.agentStarts())
	}

	// Only the compressed binary in AgentDir: fine with gzip, an error
	// without. The checksum is still that of the uncompressed binary.
	if err := os.Remove(filepath.Join(e.agentFS, "farstar-agent-linux-amd64")); err != nil {
		t.Fatal(err)
	}
	b = newConn("gzonly")
	sb = create("gzonly")
	if string(b.file(sb.ProviderSandboxId, agentPath)) != want {
		t.Fatalf("gz-only install: %q", b.file(sb.ProviderSandboxId, agentPath))
	}
	b = newConn("gzonly-nogzip")
	b.set(func(b *fakeBackend) { b.noGzip = true })
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Image: "x", Connections: []string{"gzonly-nogzip"}})
	wantCode(t, err, connect.CodeUnavailable)
	if !strings.Contains(err.Error(), "no gzip") || len(b.live()) != 0 {
		t.Errorf("gz-only without gzip: %v, live %v", err, b.live())
	}
}
