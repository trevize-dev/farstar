package control

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/provider"
	"farstar.sh/farstar/internal/relay"
	"farstar.sh/farstar/internal/token"
)

func TestAuthRejected(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	list := connect.NewRequest(&farstarv1.ListSandboxesRequest{})

	for name, key := range map[string]string{
		"no key":         "",
		"unknown key":    "fsk_" + strings.Repeat("a", 52),
		"not an API key": "fst1.abc.def",
	} {
		_, err := e.clients(key).sandboxes.ListSandboxes(ctx, list)
		if connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Errorf("%s: got %v, want unauthenticated", name, err)
		}
	}
	// Every service sits behind the same interceptor.
	anon := e.clients("")
	if _, err := anon.conns.ListConnections(ctx, connect.NewRequest(&farstarv1.ListConnectionsRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Errorf("connections: %v", err)
	}
	if _, err := anon.secrets.ListSecrets(ctx, connect.NewRequest(&farstarv1.ListSecretsRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Errorf("secrets: %v", err)
	}
	if _, err := anon.pools.ListPools(ctx, connect.NewRequest(&farstarv1.ListPoolsRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Errorf("pools: %v", err)
	}

	if _, err := e.newTenant().sandboxes.ListSandboxes(ctx, list); err != nil {
		t.Errorf("valid key: %v", err)
	}

	// Only the hash of a key is stored.
	tn := e.newTenant()
	if n := e.count(`SELECT count(*) FROM api_keys WHERE position(convert_to($1, 'UTF8') in key_hash) > 0`, tn.key); n != 0 {
		t.Error("an API key is stored in the clear")
	}

	res, err := http.Get(e.api.URL + "/healthz")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Errorf("healthz: %v %v", res, err)
	}
}

func TestBootstrapAPIKey(t *testing.T) {
	e := newEnv(t)
	key := "fsk_bootstrap" + randomText(20)
	withKey := func(cfg *Config) { cfg.BootstrapAPIKey = key }
	e.newServer(withKey)
	e.newServer(withKey) // a second replica with the same key is a no-op
	if _, err := e.clients(key).sandboxes.ListSandboxes(context.Background(), connect.NewRequest(&farstarv1.ListSandboxesRequest{})); err != nil {
		t.Fatalf("bootstrap key rejected: %v", err)
	}
	if n := e.count(`SELECT count(*) FROM tenants WHERE name = 'default'`); n != 1 {
		t.Fatalf("%d default tenants", n)
	}
}

func TestCreateSandboxEndToEnd(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant()
	b := newBackend(t)
	conn := tn.connect("main", b, 0)

	res := tn.mustCreate(&farstarv1.CreateSandboxRequest{
		Image: "ubuntu:24.04", Labels: map[string]string{"team": "a"}, Env: map[string]string{"FOO": "bar"},
		Lifetime: durationpb.New(time.Hour), Resources: &farstarv1.Resources{Cpu: 2, MemoryMb: 1024},
	})
	sb := res.Sandbox
	if sb.State != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
		t.Fatalf("state = %s", sb.State)
	}
	if !relay.ValidSandboxID(sb.Id) {
		t.Errorf("sandbox ID %q is not valid for the relay", sb.Id)
	}
	if sb.ConnectionId != conn.Id || sb.Provider != fakeProvider || sb.ProviderSandboxId == "" {
		t.Errorf("placement = %s/%s/%s", sb.ConnectionId, sb.Provider, sb.ProviderSandboxId)
	}
	if sb.RelayUrl != e.relay.URL || sb.PreviewDomain != "preview.test" || sb.ExpiresAt == nil {
		t.Errorf("relay_url=%q preview=%q expires=%v", sb.RelayUrl, sb.PreviewDomain, sb.ExpiresAt)
	}
	if len(sb.Attempts) != 1 || sb.Attempts[0].Error != "" || sb.Attempts[0].ConnectionId != conn.Id {
		t.Errorf("attempts = %v", sb.Attempts)
	}

	// What the driver was asked for.
	psb := b.get(sb.ProviderSandboxId)
	if psb == nil {
		t.Fatal("provider sandbox does not exist")
	}
	spec := psb.spec
	if spec.Labels[labelSandboxID] != sb.Id || spec.Labels["team"] != "a" || spec.Env["FOO"] != "bar" {
		t.Errorf("spec labels=%v env=%v", spec.Labels, spec.Env)
	}
	if !strings.HasPrefix(spec.IdempotencyKey, sb.Id) || spec.Lifetime != time.Hour || spec.CPU != 2 || spec.MemoryMB != 1024 {
		t.Errorf("spec = %+v", spec)
	}
	if got := string(b.file(psb.id, agentPath)); got != "agent binary for amd64" {
		t.Errorf("uploaded agent = %q", got)
	}

	// The returned token works on the relay, with exactly the user scopes.
	claims, err := token.Verify(e.pub, res.Token, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(claims.Scopes, []string{token.ScopeExec, token.ScopeFiles, token.ScopePorts}) || claims.Tenant != tn.id || claims.Sandbox != sb.Id {
		t.Errorf("claims = %+v", claims)
	}
	if d := time.Until(res.TokenExpiresAt.AsTime()); d < 59*time.Minute || d > 61*time.Minute {
		t.Errorf("token ttl = %s", d)
	}
	ac := &agentapi.Client{RelayURL: sb.RelayUrl, Sandbox: sb.Id, Token: res.Token}
	out, err := ac.Exec(context.Background(), agentapi.ExecRequest{Cmd: []string{"echo", "through the relay"}})
	if err != nil || strings.TrimSpace(string(out.Stdout)) != "through the relay" {
		t.Fatalf("exec through relay: %q %v", out.Stdout, err)
	}

	// Scoped tokens.
	tok, err := tn.sandboxes.CreateSandboxToken(context.Background(), connect.NewRequest(&farstarv1.CreateSandboxTokenRequest{
		SandboxId: sb.Id, Scopes: []string{"ports"}, Ttl: durationpb.New(100 * time.Hour),
	}))
	if err != nil {
		t.Fatal(err)
	}
	claims, _ = token.Verify(e.pub, tok.Msg.Token, time.Now())
	if !slices.Equal(claims.Scopes, []string{"ports"}) || time.Until(tok.Msg.ExpiresAt.AsTime()) > 25*time.Hour {
		t.Errorf("scoped token claims = %+v expires %v", claims, tok.Msg.ExpiresAt.AsTime())
	}
	_, err = tn.sandboxes.CreateSandboxToken(context.Background(), connect.NewRequest(&farstarv1.CreateSandboxTokenRequest{SandboxId: sb.Id, Scopes: []string{"agent"}}))
	wantCode(t, err, connect.CodeInvalidArgument)

	// Listing, with label filter.
	list, err := tn.sandboxes.ListSandboxes(context.Background(), connect.NewRequest(&farstarv1.ListSandboxesRequest{Labels: map[string]string{"team": "a"}}))
	if err != nil || len(list.Msg.Sandboxes) != 1 {
		t.Fatalf("list = %v, %v", list, err)
	}
	list, _ = tn.sandboxes.ListSandboxes(context.Background(), connect.NewRequest(&farstarv1.ListSandboxesRequest{Labels: map[string]string{"team": "b"}}))
	if len(list.Msg.Sandboxes) != 0 {
		t.Errorf("label filter returned %d", len(list.Msg.Sandboxes))
	}

	// Delete, twice.
	for range 2 {
		if _, err := tn.sandboxes.DeleteSandbox(context.Background(), connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: sb.Id})); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}
	if got := tn.getSandbox(sb.Id).State; got != farstarv1.SandboxState_SANDBOX_STATE_DELETED {
		t.Errorf("state after delete = %s", got)
	}
	if live := b.live(); len(live) != 0 {
		t.Errorf("provider sandboxes left: %v", live)
	}
	_, err = tn.sandboxes.DeleteSandbox(context.Background(), connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: "sbxdoesnotexist"}))
	wantCode(t, err, connect.CodeNotFound)
	list, _ = tn.sandboxes.ListSandboxes(context.Background(), connect.NewRequest(&farstarv1.ListSandboxesRequest{}))
	if len(list.Msg.Sandboxes) != 0 {
		t.Errorf("deleted sandbox still listed")
	}

	// started ... deleted: the tenant was billed for the time in between.
	usage, err := e.s.store.usage(context.Background(), tn.id, time.Now().Add(-time.Hour), time.Now())
	if err != nil || len(usage) != 1 || usage[0].Seconds <= 0 || usage[0].Seconds > 60 || usage[0].ConnectionID != conn.Id {
		t.Errorf("usage = %+v, %v", usage, err)
	}
	if n := e.count(`SELECT count(*) FROM usage_events WHERE tenant_id = $1 AND kind IN ('started', 'deleted')`, tn.id); n != 2 {
		t.Errorf("%d usage events, want started and deleted", n)
	}
}

func TestCreateValidation(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant()

	_, err := tn.create(&farstarv1.CreateSandboxRequest{Image: "x"})
	wantCode(t, err, connect.CodeFailedPrecondition) // no connections yet

	tn.connect("main", newBackend(t), 0)
	for name, req := range map[string]*farstarv1.CreateSandboxRequest{
		"negative lifetime": {Lifetime: durationpb.New(-time.Second)},
		"bad env name":      {Env: map[string]string{"1X": "y"}},
		"reserved label":    {Labels: map[string]string{labelSandboxID: "x"}},
		"negative cpu":      {Resources: &farstarv1.Resources{Cpu: -1}},
	} {
		_, err := tn.create(req)
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Connections: []string{"nope"}})
	wantCode(t, err, connect.CodeNotFound)
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Secrets: []string{"nope"}})
	wantCode(t, err, connect.CodeNotFound)
}

func TestTenantIsolation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, b := e.newTenant(), e.newTenant()
	backend := newBackend(t)

	conn := a.connect("main", backend, 0)
	if _, err := a.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{Name: "tok", Value: "s3cr3t-value", Hosts: []string{"api.example.com"}, Env: "TOK"})); err != nil {
		t.Fatal(err)
	}
	if _, err := a.pools.PutPool(ctx, connect.NewRequest(&farstarv1.PutPoolRequest{Name: "warm", Connection: "main", Size: 0})); err != nil {
		t.Fatal(err)
	}
	sb := a.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", IdempotencyKey: "shared-key", Labels: map[string]string{"k": "v"}}).Sandbox
	snap, err := a.sandboxes.CreateSnapshot(ctx, connect.NewRequest(&farstarv1.CreateSnapshotRequest{SandboxId: sb.Id, Name: "s1"}))
	if err != nil {
		t.Fatal(err)
	}

	// B sees none of it.
	if res, _ := b.sandboxes.ListSandboxes(ctx, connect.NewRequest(&farstarv1.ListSandboxesRequest{IncludeTerminated: true})); len(res.Msg.Sandboxes) != 0 {
		t.Errorf("B lists %d sandboxes", len(res.Msg.Sandboxes))
	}
	if res, _ := b.conns.ListConnections(ctx, connect.NewRequest(&farstarv1.ListConnectionsRequest{})); len(res.Msg.Connections) != 0 {
		t.Errorf("B lists %d connections", len(res.Msg.Connections))
	}
	if res, _ := b.secrets.ListSecrets(ctx, connect.NewRequest(&farstarv1.ListSecretsRequest{})); len(res.Msg.Secrets) != 0 {
		t.Errorf("B lists %d secrets", len(res.Msg.Secrets))
	}
	if res, _ := b.pools.ListPools(ctx, connect.NewRequest(&farstarv1.ListPoolsRequest{})); len(res.Msg.Pools) != 0 {
		t.Errorf("B lists %d pools", len(res.Msg.Pools))
	}
	if res, _ := b.sandboxes.ListSnapshots(ctx, connect.NewRequest(&farstarv1.ListSnapshotsRequest{})); len(res.Msg.Snapshots) != 0 {
		t.Errorf("B lists %d snapshots", len(res.Msg.Snapshots))
	}

	// B cannot address A's objects by ID or name; they read as missing.
	notFound := map[string]func() error{
		"get sandbox": func() error {
			_, err := b.sandboxes.GetSandbox(ctx, connect.NewRequest(&farstarv1.GetSandboxRequest{Id: sb.Id}))
			return err
		},
		"delete sandbox": func() error {
			_, err := b.sandboxes.DeleteSandbox(ctx, connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: sb.Id}))
			return err
		},
		"stop sandbox": func() error {
			_, err := b.sandboxes.StopSandbox(ctx, connect.NewRequest(&farstarv1.StopSandboxRequest{Id: sb.Id}))
			return err
		},
		"sandbox token": func() error {
			_, err := b.sandboxes.CreateSandboxToken(ctx, connect.NewRequest(&farstarv1.CreateSandboxTokenRequest{SandboxId: sb.Id, Scopes: []string{"exec"}}))
			return err
		},
		"snapshot sandbox": func() error {
			_, err := b.sandboxes.CreateSnapshot(ctx, connect.NewRequest(&farstarv1.CreateSnapshotRequest{SandboxId: sb.Id}))
			return err
		},
		"delete snapshot": func() error {
			_, err := b.sandboxes.DeleteSnapshot(ctx, connect.NewRequest(&farstarv1.DeleteSnapshotRequest{Id: snap.Msg.Snapshot.Id}))
			return err
		},
		"restore snapshot": func() error {
			_, err := b.create(&farstarv1.CreateSandboxRequest{SnapshotId: snap.Msg.Snapshot.Id})
			return err
		},
		"place on connection by id": func() error {
			_, err := b.create(&farstarv1.CreateSandboxRequest{Connections: []string{conn.Id}})
			return err
		},
		"place on connection by name": func() error {
			_, err := b.create(&farstarv1.CreateSandboxRequest{Connections: []string{"main"}})
			return err
		},
		"use secret": func() error {
			b.connect("own", newBackend(t), 0)
			_, err := b.create(&farstarv1.CreateSandboxRequest{Secrets: []string{"tok"}})
			return err
		},
		"use pool": func() error {
			_, err := b.create(&farstarv1.CreateSandboxRequest{Pool: "warm"})
			return err
		},
		"update connection": func() error {
			p := int32(9)
			_, err := b.conns.UpdateConnection(ctx, connect.NewRequest(&farstarv1.UpdateConnectionRequest{Id: conn.Id, Priority: &p}))
			return err
		},
		"delete connection": func() error {
			_, err := b.conns.DeleteConnection(ctx, connect.NewRequest(&farstarv1.DeleteConnectionRequest{Id: conn.Id}))
			return err
		},
		"test connection": func() error {
			_, err := b.conns.TestConnection(ctx, connect.NewRequest(&farstarv1.TestConnectionRequest{Id: conn.Id}))
			return err
		},
		"delete secret": func() error {
			_, err := b.secrets.DeleteSecret(ctx, connect.NewRequest(&farstarv1.DeleteSecretRequest{Name: "tok"}))
			return err
		},
		"delete pool": func() error {
			_, err := b.pools.DeletePool(ctx, connect.NewRequest(&farstarv1.DeletePoolRequest{Name: "warm"}))
			return err
		},
		"pool on connection": func() error {
			_, err := b.pools.PutPool(ctx, connect.NewRequest(&farstarv1.PutPoolRequest{Name: "p", Connection: conn.Id, Size: 1}))
			return err
		},
	}
	for name, fn := range notFound {
		if err := fn(); connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("B %s: got %v, want not found", name, err)
		}
	}

	// The same idempotency key and names are independent per tenant.
	other := newBackend(t)
	b.connect("main", other, 0)
	own := b.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", IdempotencyKey: "shared-key"}).Sandbox
	if own.Id == sb.Id {
		t.Fatal("B was handed A's sandbox through a shared idempotency key")
	}
	if got := b.getSandbox(own.Id); got.ConnectionId == conn.Id {
		t.Error("B's sandbox was placed on A's connection")
	}

	// Nothing of A changed.
	if got := a.getSandbox(sb.Id).State; got != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
		t.Errorf("A's sandbox is %s", got)
	}
	if a.connection("main").Priority != 0 {
		t.Error("A's connection was changed")
	}
}

func TestIdempotentCreateUnderConcurrency(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant()
	b := newBackend(t)
	b.set(func(b *fakeBackend) { b.createDelay = 100 * time.Millisecond })
	tn.connect("main", b, 0)

	const n = 12
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			res, err := tn.create(&farstarv1.CreateSandboxRequest{Image: "x", IdempotencyKey: "once", NoWait: i%3 == 0})
			if err == nil {
				ids[i] = res.Sandbox.Id
				if !res.Sandbox.GetCreatedAt().IsValid() || res.Token == "" {
					err = errTest
				}
				// Waiting calls only return once the sandbox runs.
				if i%3 != 0 && res.Sandbox.State != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
					t.Errorf("call %d returned state %s", i, res.Sandbox.State)
				}
			}
			errs[i] = err
		})
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("call %d got sandbox %s, call 0 got %s", i, ids[i], ids[0])
		}
	}
	eventually(t, "the sandbox to run", func() bool {
		return tn.getSandbox(ids[0]).State == farstarv1.SandboxState_SANDBOX_STATE_RUNNING
	})
	if creates, _ := b.counts(); creates != 1 {
		t.Errorf("%d provider creates, want 1", creates)
	}
	if n := e.count(`SELECT count(*) FROM sandboxes WHERE tenant_id = $1`, tn.id); n != 1 {
		t.Errorf("%d sandbox rows, want 1", n)
	}

	// A later retry still returns it; a different key does not.
	again := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", IdempotencyKey: "once"})
	if again.Sandbox.Id != ids[0] {
		t.Error("a retry created a new sandbox")
	}
	if other := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", IdempotencyKey: "twice"}); other.Sandbox.Id == ids[0] {
		t.Error("a different key returned the same sandbox")
	}
}

func TestFailoverOrderAndAttempts(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant()
	b1, b2, b3 := newBackend(t), newBackend(t), newBackend(t)
	// Created out of order: priority decides, not creation time.
	c3 := tn.connect("third", b3, 30)
	c1 := tn.connect("first", b1, 10)
	c2 := tn.connect("second", b2, 20)

	b1.set(func(b *fakeBackend) { b.createErr = capacityErr() })
	b2.set(func(b *fakeBackend) {
		b.createErr = provider.Errorf(fakeProvider, "create", provider.KindRateLimited, "slow down")
	})
	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	if sb.ConnectionId != c3.Id {
		t.Fatalf("placed on %s, want the third connection", sb.ConnectionId)
	}
	var got []string
	for _, a := range sb.Attempts {
		got = append(got, a.ConnectionId+":"+a.ErrorKind)
		if a.Provider != fakeProvider || a.Duration == nil {
			t.Errorf("attempt = %v", a)
		}
	}
	want := []string{c1.Id + ":capacity", c2.Id + ":rate_limited", c3.Id + ":"}
	if !slices.Equal(got, want) {
		t.Fatalf("attempts = %v, want %v", got, want)
	}
	if sb.Attempts[0].Error == "" || sb.Attempts[2].Error != "" {
		t.Errorf("attempt errors = %q / %q", sb.Attempts[0].Error, sb.Attempts[2].Error)
	}

	// The order given in the request wins over priority.
	b2.set(func(b *fakeBackend) { b.createErr = nil })
	sb = tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Connections: []string{"second", c1.Id}}).Sandbox
	if sb.ConnectionId != c2.Id || len(sb.Attempts) != 1 {
		t.Errorf("explicit order: placed on %s after %d attempts", sb.ConnectionId, len(sb.Attempts))
	}

	// An error that cannot be fixed by another provider stops the search.
	b1.set(func(b *fakeBackend) {
		b.createErr = provider.Errorf(fakeProvider, "create", provider.KindInvalid, "no such image")
	})
	before, _ := b2.counts()
	_, err := tn.create(&farstarv1.CreateSandboxRequest{Image: "nope", IdempotencyKey: "invalid"})
	wantCode(t, err, connect.CodeInvalidArgument)
	if after, _ := b2.counts(); after != before {
		t.Error("the next connection was tried after a non-failover error")
	}
	// The same key reports the same failure instead of trying again.
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Image: "nope", IdempotencyKey: "invalid"})
	wantCode(t, err, connect.CodeInvalidArgument)

	// Every candidate out of capacity: RESOURCE_EXHAUSTED, a FAILED sandbox
	// that lists every attempt, and nothing left at any provider.
	for _, b := range []*fakeBackend{b1, b2, b3} {
		b.set(func(b *fakeBackend) { b.createErr = capacityErr() })
	}
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Image: "x", Labels: map[string]string{"case": "exhausted"}})
	wantCode(t, err, connect.CodeResourceExhausted)
	list, err := tn.sandboxes.ListSandboxes(context.Background(), connect.NewRequest(&farstarv1.ListSandboxesRequest{
		Labels: map[string]string{"case": "exhausted"}, IncludeTerminated: true,
	}))
	if err != nil || len(list.Msg.Sandboxes) != 1 {
		t.Fatalf("list failed sandbox: %v %v", list, err)
	}
	failed := list.Msg.Sandboxes[0]
	if failed.State != farstarv1.SandboxState_SANDBOX_STATE_FAILED || failed.Error == "" || len(failed.Attempts) != 3 {
		t.Errorf("failed sandbox = %v", failed)
	}
}

func TestNoOrphanAfterFailedBootstrap(t *testing.T) {
	e := newEnv(t)
	e.s.tune.agentWait = 300 * time.Millisecond
	tn := e.newTenant()
	broken, good := newBackend(t), newBackend(t)
	broken.set(func(b *fakeBackend) { b.noAgent = true }) // sandbox comes up, agent never connects
	c1 := tn.connect("broken", broken, 1)
	c2 := tn.connect("good", good, 2)

	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	if sb.ConnectionId != c2.Id {
		t.Fatalf("placed on %s", sb.ConnectionId)
	}
	if len(sb.Attempts) != 2 || sb.Attempts[0].ConnectionId != c1.Id || sb.Attempts[0].ErrorKind != kindBootstrap {
		t.Fatalf("attempts = %v", sb.Attempts)
	}
	if !strings.Contains(sb.Attempts[0].Error, "agent did not connect") {
		t.Errorf("attempt error = %q", sb.Attempts[0].Error)
	}
	creates, deletes := broken.counts()
	if creates != 1 || deletes != 1 || len(broken.live()) != 0 {
		t.Fatalf("broken provider: %d creates, %d deletes, live %v", creates, deletes, broken.live())
	}
	if n := e.count(`SELECT count(*) FROM provider_cleanups`); n != 0 {
		t.Errorf("%d cleanups still queued", n)
	}

	// Every candidate fails to bootstrap: the sandbox is FAILED and nothing
	// is left behind anywhere.
	good.set(func(b *fakeBackend) { b.noAgent = true })
	_, err := tn.create(&farstarv1.CreateSandboxRequest{Image: "x"})
	wantCode(t, err, connect.CodeUnavailable)
	if len(broken.live()) != 0 || len(good.live()) != 1 { // good still hosts the first sandbox
		t.Fatalf("live: broken %v good %v", broken.live(), good.live())
	}

	// When the provider also refuses the delete, the orphan is remembered
	// and deleted once the provider recovers.
	broken.set(func(b *fakeBackend) {
		b.deleteErr = provider.Errorf(fakeProvider, "delete", provider.KindUnavailable, "down")
	})
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Image: "x", Connections: []string{"broken"}})
	wantCode(t, err, connect.CodeUnavailable)
	if len(broken.live()) != 1 {
		t.Fatalf("expected the undeletable sandbox to still exist: %v", broken.live())
	}
	if n := e.count(`SELECT count(*) FROM provider_cleanups WHERE connection_id = $1`, c1.Id); n != 1 {
		t.Fatalf("%d cleanups queued, want 1", n)
	}
	// While a delete is owed, the connection (and its credentials) stays.
	_, err = tn.conns.DeleteConnection(context.Background(), connect.NewRequest(&farstarv1.DeleteConnectionRequest{Id: c1.Id}))
	wantCode(t, err, connect.CodeFailedPrecondition)

	broken.set(func(b *fakeBackend) { b.deleteErr = nil })
	eventually(t, "the queued delete to succeed", func() bool {
		if err := e.s.retryCleanups(context.Background()); err != nil {
			t.Fatal(err)
		}
		return len(broken.live()) == 0 && e.count(`SELECT count(*) FROM provider_cleanups`) == 0
	})
}

func TestDeleteWhileCreating(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant()
	b := newBackend(t)
	b.set(func(b *fakeBackend) { b.createDelay = 300 * time.Millisecond })
	tn.connect("main", b, 0)

	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", NoWait: true}).Sandbox
	if sb.State != farstarv1.SandboxState_SANDBOX_STATE_PENDING {
		t.Fatalf("no_wait returned state %s", sb.State)
	}
	if _, err := tn.sandboxes.DeleteSandbox(context.Background(), connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	// The create finishes after the delete and must clean up after itself.
	eventually(t, "the late provider sandbox to be deleted", func() bool {
		creates, _ := b.counts()
		return creates == 1 && len(b.live()) == 0 && e.count(`SELECT count(*) FROM provider_cleanups`) == 0
	})
	time.Sleep(100 * time.Millisecond)
	if got := tn.getSandbox(sb.Id).State; got != farstarv1.SandboxState_SANDBOX_STATE_DELETED {
		t.Errorf("state = %s", got)
	}
	if len(b.live()) != 0 {
		t.Errorf("orphans: %v", b.live())
	}
}

func TestCircuitBreaker(t *testing.T) {
	e := newEnv(t)
	e.s.tune.breakerThreshold = 2
	e.s.tune.breakerCooldown = 400 * time.Millisecond
	tn := e.newTenant()
	flaky, steady := newBackend(t), newBackend(t)
	c1 := tn.connect("flaky", flaky, 1)
	c2 := tn.connect("steady", steady, 2)
	down := provider.Errorf(fakeProvider, "create", provider.KindUnavailable, "503")
	flaky.set(func(b *fakeBackend) { b.createErr = down })
	health := func(name string) farstarv1.ConnectionHealth { return tn.connection(name).Health }
	create := func() *farstarv1.Sandbox {
		t.Helper()
		return tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	}

	// Closed: one failure is not enough to open.
	create()
	if health("flaky") != farstarv1.ConnectionHealth_CONNECTION_HEALTH_HEALTHY {
		t.Fatal("breaker opened after one failure")
	}
	// The second consecutive failure opens it.
	create()
	if health("flaky") != farstarv1.ConnectionHealth_CONNECTION_HEALTH_UNHEALTHY {
		t.Fatal("breaker did not open after two failures")
	}
	if health("steady") != farstarv1.ConnectionHealth_CONNECTION_HEALTH_HEALTHY {
		t.Fatal("the healthy connection is reported unhealthy")
	}

	// Open: the connection is skipped entirely.
	before, _ := flaky.counts()
	sb := create()
	if after, _ := flaky.counts(); after != before {
		t.Fatal("an open breaker let a create through")
	}
	if len(sb.Attempts) != 1 || sb.Attempts[0].ConnectionId != c2.Id {
		t.Fatalf("attempts with open breaker = %v", sb.Attempts)
	}

	// The state is in the database: a second replica sees it too.
	replica := e.newServer()
	rows, err := replica.store.listConnections(context.Background(), tn.id)
	if err != nil || len(rows) != 2 || rows[0].BreakerOpenedAt == nil {
		t.Fatalf("replica does not see the open breaker: %+v %v", rows, err)
	}

	// Half-open after the cool-down: exactly one trial goes through. It
	// fails, so the breaker stays open for another cool-down.
	time.Sleep(450 * time.Millisecond)
	sb = create()
	if len(sb.Attempts) != 2 || sb.Attempts[0].ConnectionId != c1.Id || sb.Attempts[0].ErrorKind != "unavailable" {
		t.Fatalf("trial attempts = %v", sb.Attempts)
	}
	trial, _ := flaky.counts()
	create()
	if after, _ := flaky.counts(); after != trial {
		t.Fatal("a failed trial did not re-open the breaker")
	}
	if health("flaky") != farstarv1.ConnectionHealth_CONNECTION_HEALTH_UNHEALTHY {
		t.Fatal("breaker closed after a failed trial")
	}

	// The provider recovers: the next trial succeeds and closes the breaker.
	flaky.set(func(b *fakeBackend) { b.createErr = nil })
	time.Sleep(450 * time.Millisecond)
	sb = create()
	if sb.ConnectionId != c1.Id {
		t.Fatalf("recovered connection not used: placed on %s, attempts %v", sb.ConnectionId, sb.Attempts)
	}
	if health("flaky") != farstarv1.ConnectionHealth_CONNECTION_HEALTH_HEALTHY {
		t.Fatal("breaker did not close after a successful trial")
	}

	// Errors that say nothing about the provider's health do not count.
	flaky.set(func(b *fakeBackend) {
		b.createErr = provider.Errorf(fakeProvider, "create", provider.KindInvalid, "bad image")
	})
	for range 3 {
		_, err := tn.create(&farstarv1.CreateSandboxRequest{Image: "x"})
		wantCode(t, err, connect.CodeInvalidArgument)
	}
	if health("flaky") != farstarv1.ConnectionHealth_CONNECTION_HEALTH_HEALTHY {
		t.Fatal("invalid-request errors opened the breaker")
	}
}

func TestOpenBreakerIsLastResort(t *testing.T) {
	e := newEnv(t)
	e.s.tune.breakerThreshold = 1
	e.s.tune.breakerCooldown = time.Hour
	tn := e.newTenant()
	only := newBackend(t)
	tn.connect("only", only, 0)
	only.set(func(b *fakeBackend) { b.createErrs = []error{capacityErr()} })

	_, err := tn.create(&farstarv1.CreateSandboxRequest{Image: "x"})
	wantCode(t, err, connect.CodeResourceExhausted)
	if tn.connection("only").Health != farstarv1.ConnectionHealth_CONNECTION_HEALTH_UNHEALTHY {
		t.Fatal("breaker did not open")
	}
	// Nothing else is left, so the unhealthy connection is still tried, and
	// its success closes the breaker.
	tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"})
	if tn.connection("only").Health != farstarv1.ConnectionHealth_CONNECTION_HEALTH_HEALTHY {
		t.Fatal("breaker did not close after a success")
	}
}

func TestHungProviderDoesNotBlockOthers(t *testing.T) {
	e := newEnv(t)
	e.s.tune.createTimeout = 700 * time.Millisecond
	e.s.tune.maxInFlight = 2
	hungTenant, okTenant := e.newTenant(), e.newTenant()
	hung, ok := newBackend(t), newBackend(t)
	release := make(chan struct{})
	hung.set(func(b *fakeBackend) { b.hang = release }) // ignores its context
	hungTenant.connect("hung", hung, 0)
	okTenant.connect("ok", ok, 0)

	type result struct {
		err  error
		took time.Duration
	}
	start := time.Now()
	results := make(chan result, 3)
	for range 3 {
		go func() {
			_, err := hungTenant.create(&farstarv1.CreateSandboxRequest{Image: "x"})
			results <- result{err, time.Since(start)}
		}()
	}
	eventually(t, "the hung creates to be in flight", func() bool {
		creates, _ := hung.counts()
		return creates == 2
	})

	// While those hang, another tenant creates, lists and deletes normally.
	began := time.Now()
	sb := okTenant.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	if _, err := okTenant.sandboxes.DeleteSandbox(context.Background(), connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 500*time.Millisecond {
		t.Errorf("an unrelated create and delete took %s while another provider hung", took)
	}
	if time.Since(start) > 650*time.Millisecond {
		t.Log("the machine is slow; the hung calls may already have timed out")
	} else {
		select {
		case r := <-results:
			// Only the call that did not get a bulkhead slot may be back.
			if r.took > 300*time.Millisecond {
				t.Errorf("a hung create returned early with %v after %s", r.err, r.took)
			}
			results <- r
		default:
		}
	}

	// The hung calls come back at their deadline, not when the driver does;
	// the third never reached the driver because the connection was full.
	for range 3 {
		select {
		case r := <-results:
			wantCode(t, r.err, connect.CodeUnavailable)
			if r.took > 5*time.Second {
				t.Errorf("a hung create took %s", r.took)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a create against the hung provider never returned")
		}
	}
	if creates, _ := hung.counts(); creates != 2 {
		t.Errorf("%d calls reached the hung driver, want 2 (bulkhead)", creates)
	}

	// The driver finally answers. The sandboxes it created belong to nobody
	// any more and must be deleted.
	close(release)
	eventually(t, "late provider sandboxes to be deleted", func() bool {
		_, deletes := hung.counts()
		return deletes >= 2 && len(hung.live()) == 0 && e.count(`SELECT count(*) FROM provider_cleanups`) == 0
	})
}

func TestPoolClaimAndRefill(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	b := newBackend(t)
	conn := tn.connect("main", b, 0)

	put := func(size int32, image string, maxAge time.Duration) *farstarv1.Pool {
		t.Helper()
		res, err := tn.pools.PutPool(ctx, connect.NewRequest(&farstarv1.PutPoolRequest{
			Name: "warm", Connection: "main", Image: image, Size: size, MaxAge: durationpb.New(maxAge),
			Resources: &farstarv1.Resources{MemoryMb: 512},
		}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Pool
	}
	fill := func(want int32) {
		t.Helper()
		eventually(t, "the pool to fill", func() bool {
			if err := e.s.reconcilePools(ctx); err != nil {
				t.Fatal(err)
			}
			return tn.pool("warm").Ready == want
		})
	}
	const size = 4
	p := put(size, "img:1", 0)
	if p.ConnectionId != conn.Id || p.MaxAge.AsDuration() != e.s.tune.poolDefaultAge {
		t.Fatalf("pool = %v", p)
	}
	fill(size)
	// Not more than asked for, also when two replicas reconcile at once.
	replica := e.newServer()
	var wg sync.WaitGroup
	for _, s := range []*Server{e.s, replica, e.s, replica} {
		wg.Go(func() { _ = s.reconcilePools(ctx) })
	}
	wg.Wait()
	time.Sleep(200 * time.Millisecond)
	if creates, _ := b.counts(); creates != size {
		t.Fatalf("%d provider creates for a pool of %d", creates, size)
	}
	warm := b.live()

	// Pooled sandboxes are not the tenant's until claimed.
	if list, _ := tn.sandboxes.ListSandboxes(ctx, connect.NewRequest(&farstarv1.ListSandboxesRequest{})); len(list.Msg.Sandboxes) != 0 {
		t.Fatalf("unclaimed pool sandboxes are listed: %d", len(list.Msg.Sandboxes))
	}

	// What cannot be applied to a running sandbox is refused, with a reason.
	_, err := tn.create(&farstarv1.CreateSandboxRequest{Pool: "warm", Env: map[string]string{"A": "b"}})
	wantCode(t, err, connect.CodeInvalidArgument)
	if !strings.Contains(err.Error(), "env is set when a sandbox boots") {
		t.Errorf("unhelpful error: %v", err)
	}
	if _, err := tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{Name: "s", Value: "v", Hosts: []string{"a.example.com"}})); err != nil {
		t.Fatal(err)
	}
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Pool: "warm", Secrets: []string{"s"}})
	wantCode(t, err, connect.CodeInvalidArgument)
	_, err = tn.create(&farstarv1.CreateSandboxRequest{Pool: "nope"})
	wantCode(t, err, connect.CodeNotFound)

	// More concurrent claims than the pool holds: every caller gets its own
	// sandbox, the pool's are handed out exactly once, the rest are created.
	const callers = 3 * size
	got := make([]*farstarv1.Sandbox, callers)
	for i := range callers {
		wg.Go(func() {
			res, err := tn.create(&farstarv1.CreateSandboxRequest{Pool: "warm", Labels: map[string]string{"n": "x"}, Lifetime: durationpb.New(time.Hour)})
			if err != nil {
				t.Errorf("claim %d: %v", i, err)
				return
			}
			got[i] = res.Sandbox
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	seen := map[string]bool{}
	fromPool := 0
	for _, sb := range got {
		if seen[sb.Id] || seen[sb.ProviderSandboxId] {
			t.Fatalf("sandbox %s was handed out twice", sb.Id)
		}
		seen[sb.Id], seen[sb.ProviderSandboxId] = true, true
		if sb.State != farstarv1.SandboxState_SANDBOX_STATE_RUNNING || sb.Pool != "warm" || sb.Image != "img:1" || sb.Resources.MemoryMb != 512 {
			t.Errorf("claimed sandbox = %v", sb)
		}
		if sb.Labels["n"] != "x" || sb.ExpiresAt == nil {
			t.Errorf("labels and lifetime were not applied on claim: %v", sb)
		}
		if slices.Contains(warm, sb.ProviderSandboxId) {
			fromPool++
		}
	}
	if fromPool != size {
		t.Fatalf("%d sandboxes came from the pool, want %d", fromPool, size)
	}
	if list, _ := tn.sandboxes.ListSandboxes(ctx, connect.NewRequest(&farstarv1.ListSandboxesRequest{})); len(list.Msg.Sandboxes) != callers {
		t.Fatalf("%d sandboxes listed, want %d", len(list.Msg.Sandboxes), callers)
	}

	// An idempotent claim hands out one sandbox, however often it is sent.
	fill(size)
	first := tn.mustCreate(&farstarv1.CreateSandboxRequest{Pool: "warm", IdempotencyKey: "claim-1"}).Sandbox
	second := tn.mustCreate(&farstarv1.CreateSandboxRequest{Pool: "warm", IdempotencyKey: "claim-1"}).Sandbox
	if first.Id != second.Id {
		t.Fatal("an idempotent claim took two sandboxes")
	}
	if got := tn.pool("warm").Ready; got != size-1 {
		t.Fatalf("ready = %d after one idempotent claim, want %d", got, size-1)
	}

	// Refill, then replace sandboxes older than max_age.
	fill(size)
	old := b.live()
	put(size, "img:1", time.Second)
	time.Sleep(1100 * time.Millisecond)
	eventually(t, "aged sandboxes to be replaced", func() bool {
		if err := e.s.reconcilePools(ctx); err != nil {
			t.Fatal(err)
		}
		if tn.pool("warm").Ready != size {
			return false
		}
		live := b.live()
		for _, sb := range got {
			if !slices.Contains(live, sb.ProviderSandboxId) {
				t.Fatalf("a claimed sandbox was deleted by pool rotation")
			}
		}
		aged := 0
		for _, id := range old {
			if slices.Contains(live, id) {
				aged++
			}
		}
		// Claimed sandboxes stay; only the unclaimed old ones go.
		return aged == callers+1
	})

	// A changed spec retires what was warmed for the old one; deleting the
	// pool retires the rest and leaves claimed sandboxes alone.
	put(size, "img:2", time.Hour)
	fill(size)
	for _, id := range b.live() {
		if sb := b.get(id); sb != nil && sb.spec.Image == "img:1" && !seen[id] && id != first.ProviderSandboxId {
			t.Errorf("a sandbox warmed for the old image is still in the pool")
		}
	}
	if _, err := tn.pools.DeletePool(ctx, connect.NewRequest(&farstarv1.DeletePoolRequest{Name: "warm"})); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the pool's sandboxes to be deleted", func() bool { return len(b.live()) == callers+1 })
	if got := tn.getSandbox(first.Id); got.State != farstarv1.SandboxState_SANDBOX_STATE_RUNNING || got.Pool != "warm" {
		t.Errorf("claimed sandbox after pool delete = %v", got)
	}
}

func TestPoolFallsBackWhenEmpty(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant()
	b := newBackend(t)
	conn := tn.connect("main", b, 0)
	if _, err := tn.pools.PutPool(context.Background(), connect.NewRequest(&farstarv1.PutPoolRequest{Name: "cold", Connection: conn.Id, Image: "img", Size: 2})); err != nil {
		t.Fatal(err)
	}
	// Nothing has been warmed yet.
	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Pool: "cold"}).Sandbox
	if sb.State != farstarv1.SandboxState_SANDBOX_STATE_RUNNING || sb.Image != "img" || sb.Pool != "cold" || len(sb.Attempts) != 1 {
		t.Fatalf("fallback sandbox = %v", sb)
	}
}

func TestReconciler(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	state := func(id string) farstarv1.SandboxState { return tn.getSandbox(id).State }

	t.Run("expiry", func(t *testing.T) {
		short := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Lifetime: durationpb.New(time.Second)}).Sandbox
		long := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Lifetime: durationpb.New(time.Hour)}).Sandbox
		forever := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
		// The agent token lives exactly as long as the sandbox.
		if d := time.Until(short.ExpiresAt.AsTime()); d > time.Second {
			t.Errorf("expires in %s", d)
		}
		if err := e.s.reapExpired(ctx); err != nil {
			t.Fatal(err)
		}
		if state(short.Id) != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
			t.Fatal("reaped before expiry")
		}
		time.Sleep(1100 * time.Millisecond)
		// Two replicas reaping at once is fine.
		replica := e.newServer()
		var wg sync.WaitGroup
		for _, s := range []*Server{e.s, replica} {
			wg.Go(func() {
				if err := s.reapExpired(ctx); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if state(short.Id) != farstarv1.SandboxState_SANDBOX_STATE_DELETED {
			t.Fatal("expired sandbox was not deleted")
		}
		if b.get(short.ProviderSandboxId) != nil {
			t.Fatal("expired sandbox still exists at the provider")
		}
		if state(long.Id) != farstarv1.SandboxState_SANDBOX_STATE_RUNNING || state(forever.Id) != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
			t.Fatal("a sandbox that has not expired was reaped")
		}
		if n := e.count(`SELECT count(*) FROM usage_events WHERE sandbox_id = $1 AND kind = 'deleted'`, short.Id); n != 1 {
			t.Errorf("%d deleted usage events, want exactly 1", n)
		}
	})

	t.Run("stuck", func(t *testing.T) {
		// A replica died after the provider sandbox was created...
		orphaned := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
		e.exec(`UPDATE sandboxes SET state = 'provisioning', created_at = now() - interval '1 hour' WHERE id = $1`, orphaned.Id)
		// ...and another before it got that far.
		early := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
		earlyProvider := early.ProviderSandboxId
		e.exec(`UPDATE sandboxes SET state = 'pending', provider_sandbox_id = '', created_at = now() - interval '1 hour' WHERE id = $1`, early.Id)
		// A create that is merely slow is left alone.
		fresh := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
		e.exec(`UPDATE sandboxes SET state = 'provisioning' WHERE id = $1`, fresh.Id)

		if err := e.s.failStuck(ctx); err != nil {
			t.Fatal(err)
		}
		got := tn.getSandbox(orphaned.Id)
		if got.State != farstarv1.SandboxState_SANDBOX_STATE_FAILED || !strings.Contains(got.Error, "not running after") {
			t.Fatalf("stuck sandbox = %v", got)
		}
		if b.get(orphaned.ProviderSandboxId) != nil {
			t.Fatal("the stuck sandbox's provider sandbox was not cleaned up")
		}
		if state(early.Id) != farstarv1.SandboxState_SANDBOX_STATE_FAILED {
			t.Fatal("stuck PENDING sandbox was not failed")
		}
		if state(fresh.Id) != farstarv1.SandboxState_SANDBOX_STATE_PROVISIONING {
			t.Fatal("a sandbox within the timeout was failed")
		}
		// Tidy up what this subtest detached from its rows.
		_ = b.Delete(ctx, earlyProvider)
		e.exec(`UPDATE sandboxes SET state = 'running' WHERE id = $1`, fresh.Id)
	})

	t.Run("lost and auto-stopped", func(t *testing.T) {
		lost := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
		stopped := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
		healthy := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
		_ = b.Delete(ctx, lost.ProviderSandboxId)      // gone behind our back
		_ = b.Stop(ctx, stopped.ProviderSandboxId)     // provider auto-stop
		if err := e.s.checkLiveness(ctx); err != nil { // checked recently: nothing happens
			t.Fatal(err)
		}
		if state(lost.Id) != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
			t.Fatal("liveness ran before it was due")
		}
		e.exec(`UPDATE sandboxes SET checked_at = now() - interval '1 hour' WHERE tenant_id = $1`, tn.id)
		if err := e.s.checkLiveness(ctx); err != nil {
			t.Fatal(err)
		}
		got := tn.getSandbox(lost.Id)
		if got.State != farstarv1.SandboxState_SANDBOX_STATE_FAILED || !strings.Contains(got.Error, "no longer exists") {
			t.Fatalf("lost sandbox = %v", got)
		}
		if state(stopped.Id) != farstarv1.SandboxState_SANDBOX_STATE_STOPPED {
			t.Fatal("provider-stopped sandbox is not STOPPED")
		}
		if state(healthy.Id) != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
			t.Fatal("healthy sandbox changed state")
		}
		// A provider that cannot answer is not the same as a missing sandbox.
		b.set(func(b *fakeBackend) { b.hang = nil })
		e.exec(`UPDATE sandboxes SET checked_at = NULL WHERE id = $1`, healthy.Id)
		if n := e.count(`SELECT count(*) FROM provider_cleanups`); n != 0 {
			t.Errorf("%d cleanups queued for a sandbox that is already gone", n)
		}
	})
}

func TestRunLoops(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.s.Run(ctx) }()

	if _, err := tn.pools.PutPool(ctx, connect.NewRequest(&farstarv1.PutPoolRequest{Name: "warm", Connection: "main", Size: 2})); err != nil {
		t.Fatal(err)
	}
	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Lifetime: durationpb.New(time.Second)}).Sandbox
	eventually(t, "Run to fill the pool", func() bool { return tn.pool("warm").Ready == 2 })
	eventually(t, "Run to reap the expired sandbox", func() bool {
		return tn.getSandbox(sb.Id).State == farstarv1.SandboxState_SANDBOX_STATE_DELETED && b.get(sb.ProviderSandboxId) == nil
	})
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
}

func TestStopStartSnapshot(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	b, other := newBackend(t), newBackend(t)
	conn := tn.connect("full", b, 0)
	tn.connect("other", other, 5)
	tn.connectAs(fakeBasicProvider, "basic", newBackend(t), 9)

	// A driver without the optional interfaces.
	basic := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Connections: []string{"basic"}}).Sandbox
	_, err := tn.sandboxes.StopSandbox(ctx, connect.NewRequest(&farstarv1.StopSandboxRequest{Id: basic.Id}))
	wantCode(t, err, connect.CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "cannot stop sandboxes") {
		t.Errorf("unclear error: %v", err)
	}
	_, err = tn.sandboxes.CreateSnapshot(ctx, connect.NewRequest(&farstarv1.CreateSnapshotRequest{SandboxId: basic.Id}))
	wantCode(t, err, connect.CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "cannot snapshot sandboxes") {
		t.Errorf("unclear error: %v", err)
	}
	if caps := tn.connection("basic").Capabilities; caps.Stop || caps.Snapshot || !caps.CustomImage {
		t.Errorf("basic capabilities = %v", caps)
	}

	created := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Connections: []string{"full"}})
	sb := created.Sandbox
	connected := func() bool {
		st, err := (&agentapi.Client{RelayURL: e.relay.URL, Sandbox: sb.Id, Token: created.Token}).Status(ctx)
		return err == nil && st.Connected
	}
	_, err = tn.sandboxes.StartSandbox(ctx, connect.NewRequest(&farstarv1.StartSandboxRequest{Id: basic.Id}))
	if err != nil {
		t.Errorf("starting a running sandbox: %v", err)
	}

	stopped, err := tn.sandboxes.StopSandbox(ctx, connect.NewRequest(&farstarv1.StopSandboxRequest{Id: sb.Id}))
	if err != nil || stopped.Msg.Sandbox.State != farstarv1.SandboxState_SANDBOX_STATE_STOPPED {
		t.Fatalf("stop: %v %v", stopped, err)
	}
	if b.get(sb.ProviderSandboxId).state != provider.StateStopped {
		t.Fatal("the provider sandbox was not stopped")
	}
	if _, err := tn.sandboxes.StopSandbox(ctx, connect.NewRequest(&farstarv1.StopSandboxRequest{Id: sb.Id})); err != nil {
		t.Errorf("stopping twice: %v", err)
	}
	eventually(t, "the agent to disconnect", func() bool { return !connected() })

	started, err := tn.sandboxes.StartSandbox(ctx, connect.NewRequest(&farstarv1.StartSandboxRequest{Id: sb.Id}))
	if err != nil || started.Msg.Sandbox.State != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
		t.Fatalf("start: %v %v", started, err)
	}
	if !connected() {
		t.Fatal("the agent is not connected after start")
	}
	var kinds []string
	rows, err := e.s.store.db.Query(ctx, `SELECT kind FROM usage_events WHERE sandbox_id = $1 ORDER BY id`, sb.Id)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k string
		_ = rows.Scan(&k)
		kinds = append(kinds, k)
	}
	if !slices.Equal(kinds, []string{"started", "stopped", "started"}) {
		t.Errorf("usage events = %v", kinds)
	}

	// Snapshot and restore.
	snapRes, err := tn.sandboxes.CreateSnapshot(ctx, connect.NewRequest(&farstarv1.CreateSnapshotRequest{SandboxId: sb.Id, Name: "before"}))
	if err != nil {
		t.Fatal(err)
	}
	snap := snapRes.Msg.Snapshot
	if snap.ConnectionId != conn.Id || snap.SandboxId != sb.Id || snap.Name != "before" || snap.Provider != fakeProvider {
		t.Errorf("snapshot = %v", snap)
	}
	if list, _ := tn.sandboxes.ListSnapshots(ctx, connect.NewRequest(&farstarv1.ListSnapshotsRequest{})); len(list.Msg.Snapshots) != 1 {
		t.Errorf("%d snapshots listed", len(list.Msg.Snapshots))
	}
	// Only on the connection that took it: asking for another one is an
	// error, and with no preference the snapshot's connection is used even
	// though another one has a better priority.
	_, err = tn.create(&farstarv1.CreateSandboxRequest{SnapshotId: snap.Id, Connections: []string{"other"}})
	wantCode(t, err, connect.CodeFailedPrecondition)
	if creates, _ := other.counts(); creates != 0 {
		t.Error("a snapshot restore reached another connection")
	}
	e.exec(`UPDATE connections SET priority = 100 WHERE id = $1`, conn.Id)
	restored := tn.mustCreate(&farstarv1.CreateSandboxRequest{SnapshotId: snap.Id, Image: "ignored"}).Sandbox
	if restored.ConnectionId != conn.Id {
		t.Fatalf("restored on %s", restored.ConnectionId)
	}
	if got := b.get(restored.ProviderSandboxId).spec; got.Snapshot == "" || got.Image != "" {
		t.Errorf("restore spec = %+v", got)
	}
	_, err = tn.conns.DeleteConnection(ctx, connect.NewRequest(&farstarv1.DeleteConnectionRequest{Id: conn.Id}))
	wantCode(t, err, connect.CodeFailedPrecondition)

	if _, err := tn.sandboxes.DeleteSnapshot(ctx, connect.NewRequest(&farstarv1.DeleteSnapshotRequest{Id: snap.Id})); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	left := len(b.snapshots)
	b.mu.Unlock()
	if left != 0 {
		t.Error("the provider snapshot was not deleted")
	}
	_, err = tn.create(&farstarv1.CreateSandboxRequest{SnapshotId: snap.Id})
	wantCode(t, err, connect.CodeNotFound)
}

func TestConnections(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	b := newBackend(t)

	providers, err := tn.conns.ListProviders(ctx, connect.NewRequest(&farstarv1.ListProvidersRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range providers.Msg.Providers {
		names = append(names, p.Name)
	}
	if !slices.Equal(names, provider.Names()) || !slices.Contains(names, fakeProvider) {
		t.Errorf("providers = %v, registered = %v", names, provider.Names())
	}
	if !slices.Equal(providerCredentialKeys["daytona"], []string{"api_key", "api_url", "organization_id", "target"}) ||
		!slices.Equal(providerCredentialKeys["e2b"], []string{"api_key", "api_url", "domain", "timeout", "max_timeout"}) ||
		!slices.Equal(providerCredentialKeys["docker"], []string{"host"}) {
		t.Error("credential key table changed")
	}

	c := tn.connect("main", b, 3)
	if c.Health != farstarv1.ConnectionHealth_CONNECTION_HEALTH_HEALTHY || !c.Capabilities.Stop || c.Priority != 3 {
		t.Errorf("connection = %v", c)
	}
	_, err = tn.conns.CreateConnection(ctx, connect.NewRequest(&farstarv1.CreateConnectionRequest{Name: "main", Provider: fakeProvider, Credentials: map[string]string{"backend": b.name}}))
	wantCode(t, err, connect.CodeAlreadyExists)
	_, err = tn.conns.CreateConnection(ctx, connect.NewRequest(&farstarv1.CreateConnectionRequest{Name: "x", Provider: "nope"}))
	wantCode(t, err, connect.CodeInvalidArgument)
	_, err = tn.conns.CreateConnection(ctx, connect.NewRequest(&farstarv1.CreateConnectionRequest{Name: "x", Provider: fakeProvider, Credentials: map[string]string{"backend": "unknown"}}))
	wantCode(t, err, connect.CodeInvalidArgument)

	// Credentials are encrypted at rest and never part of a response.
	var stored []byte
	if err := e.s.store.db.QueryRow(ctx, `SELECT credentials FROM connections WHERE id = $1`, c.Id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored, []byte(b.name)) {
		t.Error("credentials are stored in the clear")
	}
	if raw, _ := protojson.Marshal(c); bytes.Contains(raw, []byte(b.name)) {
		t.Error("credentials are in the API response")
	}

	// Updating swaps the account the connection points at.
	b2 := newBackend(t)
	p := int32(7)
	upd, err := tn.conns.UpdateConnection(ctx, connect.NewRequest(&farstarv1.UpdateConnectionRequest{Id: "main", Priority: &p, Credentials: map[string]string{"backend": b2.name}}))
	if err != nil || upd.Msg.Connection.Priority != 7 {
		t.Fatalf("update: %v %v", upd, err)
	}
	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	if b2.get(sb.ProviderSandboxId) == nil || len(b.live()) != 0 {
		t.Fatal("the updated credentials were not used")
	}

	// The probe: five ordered steps and nothing left behind.
	probe, err := tn.conns.TestConnection(ctx, connect.NewRequest(&farstarv1.TestConnectionRequest{Id: c.Id}))
	if err != nil {
		t.Fatal(err)
	}
	stepNames := func(res *farstarv1.TestConnectionResponse) (names []string, failed []string) {
		for _, s := range res.Steps {
			names = append(names, s.Name)
			if !s.Ok {
				failed = append(failed, s.Name+": "+s.Error)
			}
		}
		return
	}
	wantSteps := []string{"create", "exec", "write_file", "agent", "delete"}
	got, failed := stepNames(probe.Msg)
	if !probe.Msg.Ok || !slices.Equal(got, wantSteps) || len(failed) != 0 {
		t.Fatalf("probe ok=%v steps=%v failed=%v", probe.Msg.Ok, got, failed)
	}
	if live := b2.live(); len(live) != 1 || live[0] != sb.ProviderSandboxId {
		t.Fatalf("the probe left a sandbox behind: %v", live)
	}
	if n := e.count(`SELECT count(*) FROM provider_cleanups`); n != 0 {
		t.Errorf("%d cleanups left by the probe", n)
	}

	// A failing step is reported, later steps still run or are accounted
	// for, and the sandbox is deleted anyway.
	e.s.tune.agentWait = 200 * time.Millisecond
	b2.set(func(b *fakeBackend) { b.noAgent = true })
	probe, err = tn.conns.TestConnection(ctx, connect.NewRequest(&farstarv1.TestConnectionRequest{Id: c.Id}))
	if err != nil {
		t.Fatal(err)
	}
	got, failed = stepNames(probe.Msg)
	if probe.Msg.Ok || !slices.Equal(got, wantSteps) || len(failed) != 1 || !strings.HasPrefix(failed[0], "agent:") {
		t.Fatalf("probe ok=%v steps=%v failed=%v", probe.Msg.Ok, got, failed)
	}
	if len(b2.live()) != 1 {
		t.Fatalf("a failed probe left a sandbox behind: %v", b2.live())
	}
	b2.set(func(b *fakeBackend) { b.createErr = capacityErr() })
	probe, _ = tn.conns.TestConnection(ctx, connect.NewRequest(&farstarv1.TestConnectionRequest{Id: c.Id}))
	got, failed = stepNames(probe.Msg)
	if probe.Msg.Ok || !slices.Equal(got, wantSteps) || len(failed) != 5 {
		t.Fatalf("probe with failing create: ok=%v steps=%v failed=%v", probe.Msg.Ok, got, failed)
	}

	// A connection with a live sandbox cannot be deleted; afterwards it can.
	_, err = tn.conns.DeleteConnection(ctx, connect.NewRequest(&farstarv1.DeleteConnectionRequest{Id: c.Id}))
	wantCode(t, err, connect.CodeFailedPrecondition)
	if _, err := tn.sandboxes.DeleteSandbox(ctx, connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.conns.DeleteConnection(ctx, connect.NewRequest(&farstarv1.DeleteConnectionRequest{Id: c.Id})); err != nil {
		t.Fatal(err)
	}
}

func TestListPagination(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	tn.connect("main", newBackend(t), 0)
	var want []string
	for range 5 {
		want = append(want, tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox.Id)
	}
	slices.Reverse(want) // newest first
	var got []string
	tok := ""
	for page := 0; ; page++ {
		res, err := tn.sandboxes.ListSandboxes(ctx, connect.NewRequest(&farstarv1.ListSandboxesRequest{PageSize: 2, PageToken: tok}))
		if err != nil {
			t.Fatal(err)
		}
		for _, sb := range res.Msg.Sandboxes {
			got = append(got, sb.Id)
		}
		if tok = res.Msg.NextPageToken; tok == "" {
			break
		}
		if page > 5 {
			t.Fatal("pagination does not end")
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("pages = %v, want %v", got, want)
	}
	_, err := tn.sandboxes.ListSandboxes(ctx, connect.NewRequest(&farstarv1.ListSandboxesRequest{PageToken: "%%%"}))
	wantCode(t, err, connect.CodeInvalidArgument)
}
