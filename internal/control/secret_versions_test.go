package control

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/gen/farstar/v1/farstarv1connect"
	"farstar.sh/farstar/internal/egress"
	"farstar.sh/farstar/internal/keyring"
	"farstar.sh/farstar/internal/secretstore"
)

const testHost = "api.example.test"

func putValue(t *testing.T, tn *tenant, name, value string) *farstarv1.Secret {
	t.Helper()
	res, err := tn.secrets.PutSecret(context.Background(), connect.NewRequest(&farstarv1.PutSecretRequest{
		Name: name, Value: value, Hosts: []string{testHost}, Env: "TOKEN_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_")),
	}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg.Secret
}

// grantedSandbox creates a running sandbox holding the given secrets and
// returns its egress identity.
func grantedSandbox(t *testing.T, tn *tenant, secrets ...string) egress.Sandbox {
	t.Helper()
	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Secrets: secrets}).Sandbox
	return egress.Sandbox{ID: sb.Id, Tenant: tn.id}
}

func grantSecret(t *testing.T, s *Server, who egress.Sandbox, name string) egress.Secret {
	t.Helper()
	g, err := s.EgressResolver().Resolve(context.Background(), who)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Validate(); err != nil {
		t.Fatalf("grant does not validate: %v", err)
	}
	for _, sec := range g.Secrets {
		if sec.Name == name {
			return sec
		}
	}
	t.Fatalf("secret %s not in grant", name)
	return egress.Secret{}
}

func TestSecretVersions(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	tn.connect("main", newBackend(t), 0)

	v1 := putValue(t, tn, "gh", "value-one-0123456789")
	if v1.Version != 1 {
		t.Fatalf("first version = %d", v1.Version)
	}
	who := grantedSandbox(t, tn, "gh")
	if sec := grantSecret(t, e.s, who, "gh"); sec.Value != "value-one-0123456789" || sec.Version != "1" || len(sec.Retired) != 0 {
		t.Fatalf("v1 grant: version %q, %d retired", sec.Version, len(sec.Retired))
	}

	// Same value: no new version.
	if again := putValue(t, tn, "gh", "value-one-0123456789"); again.Version != 1 {
		t.Fatalf("same value made version %d", again.Version)
	}
	v2 := putValue(t, tn, "gh", "value-two-0123456789")
	if v2.Version != 2 || v2.Placeholder != v1.Placeholder {
		t.Fatalf("v2 = %d, placeholder kept: %v", v2.Version, v2.Placeholder == v1.Placeholder)
	}
	// A running sandbox picks the new value up, and the old one is
	// scrubbed (never sent) during the grace period.
	sec := grantSecret(t, e.s, who, "gh")
	if sec.Value != "value-two-0123456789" || sec.Version != "2" || len(sec.Retired) != 1 || sec.Retired[0] != "value-one-0123456789" {
		t.Fatalf("after rotation: value ok %v, version %q, retired %d", sec.Value == "value-two-0123456789", sec.Version, len(sec.Retired))
	}
	e.exec(`UPDATE secrets SET rotated_at = now() - interval '1 hour' WHERE tenant_id = $1 AND name = 'gh'`, tn.id)
	if sec := grantSecret(t, e.s, who, "gh"); len(sec.Retired) != 0 {
		t.Fatal("the previous value is still scrubbed after the grace period")
	}

	list := func() []*farstarv1.SecretVersion {
		res, err := tn.secrets.ListSecretVersions(ctx, connect.NewRequest(&farstarv1.ListSecretVersionsRequest{Name: "gh"}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Versions
	}
	vs := list()
	if len(vs) != 2 || vs[0].Version != 2 || !vs[0].Current || vs[1].Current {
		t.Fatalf("versions = %v", vs)
	}

	// Rollback makes the old value current as a new version.
	rb, err := tn.secrets.RollbackSecret(ctx, connect.NewRequest(&farstarv1.RollbackSecretRequest{Name: "gh", Version: 1}))
	if err != nil || rb.Msg.Secret.Version != 3 {
		t.Fatalf("rollback: %v %v", rb, err)
	}
	if sec := grantSecret(t, e.s, who, "gh"); sec.Value != "value-one-0123456789" || sec.Version != "3" || len(sec.Retired) != 1 || sec.Retired[0] != "value-two-0123456789" {
		t.Fatalf("after rollback: version %q retired %d", sec.Version, len(sec.Retired))
	}
	_, err = tn.secrets.RollbackSecret(ctx, connect.NewRequest(&farstarv1.RollbackSecretRequest{Name: "gh", Version: 9}))
	wantCode(t, err, connect.CodeNotFound)

	// Delete: never the current one; deleting the previous ends its scrub.
	_, err = tn.secrets.DeleteSecretVersion(ctx, connect.NewRequest(&farstarv1.DeleteSecretVersionRequest{Name: "gh", Version: 3}))
	wantCode(t, err, connect.CodeFailedPrecondition)
	if _, err := tn.secrets.DeleteSecretVersion(ctx, connect.NewRequest(&farstarv1.DeleteSecretVersionRequest{Name: "gh", Version: 2})); err != nil {
		t.Fatal(err)
	}
	if sec := grantSecret(t, e.s, who, "gh"); len(sec.Retired) != 0 {
		t.Fatal("a deleted version is still scrubbed")
	}
	_, err = tn.secrets.DeleteSecretVersion(ctx, connect.NewRequest(&farstarv1.DeleteSecretVersionRequest{Name: "gh", Version: 2}))
	wantCode(t, err, connect.CodeNotFound)

	// Retention: only the newest maxSecretVersions are kept, numbers keep
	// increasing.
	for i := range maxSecretVersions + 3 {
		putValue(t, tn, "gh", fmt.Sprintf("value-%02d-0123456789", i))
	}
	vs = list()
	if len(vs) != maxSecretVersions || vs[0].Version != 3+maxSecretVersions+3 || !vs[0].Current {
		t.Fatalf("retained %d versions, newest %d", len(vs), vs[0].Version)
	}
	if n := e.count(`SELECT count(*) FROM secret_versions v JOIN secrets s ON s.id = v.secret_id WHERE s.tenant_id = $1`, tn.id); n != maxSecretVersions {
		t.Fatalf("%d version rows stored", n)
	}
	// Every stored version is sealed, none in the clear.
	rows, _ := e.s.store.db.Query(ctx, `SELECT value FROM secret_versions WHERE tenant_id = $1`, tn.id)
	for rows.Next() {
		var v []byte
		_ = rows.Scan(&v)
		if bytes.Contains(v, []byte("0123456789")) {
			t.Fatal("a version is stored in the clear")
		}
	}
	rows.Close()
}

func TestSecretMetadataRules(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	long := strings.Repeat("A", 255)
	res, err := tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{
		Name: long, Value: "v-0123456789", Hosts: []string{testHost}, Description: "deploy key",
		HeaderFormat: farstarv1.HeaderFormat_HEADER_FORMAT_BEARER,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if s := res.Msg.Secret; s.Description != "deploy key" || s.HeaderName != "Authorization" || s.HeaderFormat != farstarv1.HeaderFormat_HEADER_FORMAT_BEARER {
		t.Fatalf("secret = %v", s)
	}
	hosts := make([]string, 21)
	for i := range hosts {
		hosts[i] = fmt.Sprintf("h%d.example.com", i)
	}
	for name, req := range map[string]*farstarv1.PutSecretRequest{
		"name too long":       {Name: long + "A", Value: "v", Hosts: []string{testHost}},
		"21 hosts":            {Name: "x", Value: "v", Hosts: hosts},
		"ipv6 host":           {Name: "x", Value: "v", Hosts: []string{"::1"}},
		"name without format": {Name: "x", Value: "v", Hosts: []string{testHost}, HeaderName: "X-Key"},
		"bearer on X-Key":     {Name: "x", Value: "v", Hosts: []string{testHost}, HeaderName: "X-Key", HeaderFormat: farstarv1.HeaderFormat_HEADER_FORMAT_BEARER},
		"rule on Cookie":      {Name: "x", Value: "v", Hosts: []string{testHost}, HeaderName: "Cookie", HeaderFormat: farstarv1.HeaderFormat_HEADER_FORMAT_RAW},
		"value and reference": {Name: "x", Value: "v", Hosts: []string{testHost}, Reference: &farstarv1.SecretReference{Store: "s", Path: "a", Key: "b"}},
	} {
		if _, err := tn.secrets.PutSecret(ctx, connect.NewRequest(req)); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A raw rule on a custom header reaches the grant.
	tn.connect("main", newBackend(t), 0)
	if _, err := tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{
		Name: "ruled", Value: "ruled-0123456789", Hosts: []string{testHost}, HeaderName: "X-Api-Key", HeaderFormat: farstarv1.HeaderFormat_HEADER_FORMAT_RAW,
	})); err != nil {
		t.Fatal(err)
	}
	sec := grantSecret(t, e.s, grantedSandbox(t, tn, "ruled"), "ruled")
	if sec.Header == nil || sec.Header.Name != "X-Api-Key" || sec.Header.Format != egress.HeaderRaw {
		t.Fatalf("header rule = %+v", sec.Header)
	}
}

func mustAES(t *testing.T, raw []byte) keyring.Cipher {
	c, err := keyring.NewAESKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestKeyRotationAndRekey walks the operator's rotation: a database sealed
// with the legacy key, a new primary key next to it, rekey, and the legacy
// key removed.
func TestKeyRotationAndRekey(t *testing.T) {
	e := newEnv(t) // legacy FARSTAR_ENCRYPTION_KEY only
	ctx := context.Background()
	tn := e.newTenant()
	tn.connect("main", newBackend(t), 0)
	putValue(t, tn, "a", "alpha-0123456789")
	putValue(t, tn, "a", "alpha-v2-0123456789")
	who := grantedSandbox(t, tn, "a")
	usage, err := keyUsage(ctx, e.s.store.db)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range usage {
		if u.KeyID != keyring.LegacyID {
			t.Fatalf("before rotation: %+v", u)
		}
	}

	newKey := mustAES(t, bytes.Repeat([]byte{2}, 32))
	legacy := mustAES(t, e.encKey)
	both, _ := keyring.New([]keyring.Key{{ID: "k2", Cipher: newKey}}, legacy)
	rotated := e.newServer(func(cfg *Config) { cfg.Keyring = both })
	if sec := grantSecret(t, rotated, who, "a"); sec.Value != "alpha-v2-0123456789" {
		t.Fatal("old values do not open after adding a primary key")
	}

	// A write on the rotated server seals under the new key at once.
	api := httptest.NewServer(rotated.Handler())
	t.Cleanup(api.Close)
	rtn := e.clientsAt(api.URL, tn.key)
	putValue(t, rtn, "b", "beta-0123456789")

	results, err := rekey(ctx, rotated.store.db, RekeyConfig{Keyring: both, BatchSize: 2, Logger: testLogger(t)})
	if err != nil {
		t.Fatal(err)
	}
	var resealed int64
	for _, r := range results {
		if r.Failed != 0 {
			t.Fatalf("%s: %d failed", r.Column, r.Failed)
		}
		resealed += r.Resealed
	}
	// connection credentials, secrets.value (a), two versions of a, the
	// grant CA key; b was written under k2 already.
	if resealed != 5 {
		t.Fatalf("resealed %d rows: %+v", resealed, results)
	}
	usage, _ = keyUsage(ctx, rotated.store.db)
	for _, u := range usage {
		if u.KeyID != "k2" {
			t.Fatalf("after rekey: %+v", u)
		}
	}
	// Rerunning finds nothing to do.
	again, _ := rekey(ctx, rotated.store.db, RekeyConfig{Keyring: both, Logger: testLogger(t)})
	for _, r := range again {
		if r.Resealed != 0 {
			t.Fatalf("rerun resealed %+v", r)
		}
	}

	// The legacy key can go.
	only, _ := keyring.New([]keyring.Key{{ID: "k2", Cipher: newKey}}, nil)
	final := e.newServer(func(cfg *Config) { cfg.Keyring = only })
	if sec := grantSecret(t, final, who, "a"); sec.Value != "alpha-v2-0123456789" {
		t.Fatal("values do not open with the new key alone")
	}
	finalAPI := httptest.NewServer(final.Handler())
	t.Cleanup(finalAPI.Close)
	if _, err := e.clientsAt(finalAPI.URL, tn.key).conns.ListConnections(ctx, connect.NewRequest(&farstarv1.ListConnectionsRequest{})); err != nil {
		t.Fatal(err)
	}
	ftn := e.clientsAt(finalAPI.URL, tn.key)
	if _, err := ftn.secrets.RollbackSecret(ctx, connect.NewRequest(&farstarv1.RollbackSecretRequest{Name: "a", Version: 1})); err != nil {
		t.Fatalf("rollback to a re-sealed version: %v", err)
	}

	// A wrong key does not open anything; rekey reports it as failed.
	wrong, _ := keyring.New([]keyring.Key{{ID: "k3", Cipher: mustAES(t, bytes.Repeat([]byte{3}, 32))}, {ID: "k2", Cipher: mustAES(t, bytes.Repeat([]byte{4}, 32))}}, nil)
	bad, _ := rekey(ctx, rotated.store.db, RekeyConfig{Keyring: wrong, Logger: testLogger(t), DryRun: true})
	var failed int64
	for _, r := range bad {
		failed += r.Failed
	}
	if failed == 0 {
		t.Fatal("rekey with a wrong key reported no failures")
	}
}

// memoryKind is registered for these tests only.
const memoryKind = "memory-test"

// memoryStore adds a store of the in-memory kind directly, since the API
// only takes kinds with a typed configuration.
func memoryStore(t *testing.T, s *Server, tenant, name string, ttl time.Duration) *secretstore.Memory {
	t.Helper()
	m := secretstore.NewMemory()
	kind := memoryKind + "-" + name + "-" + tenant
	secretstore.RegisterMemory(kind, m)
	_, err := s.store.putStore(context.Background(), tenant, name, kind, ttl, func(id string, _ bool) ([]byte, []byte, error) {
		sealed, err := s.box.seal([]byte(`{}`), storeBind(id))
		return []byte(`{}`), sealed, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestReferencedSecrets(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	tn.connect("main", newBackend(t), 0)
	m := memoryStore(t, e.s, tn.id, "mem", 30*time.Second)
	m.Put("app/github", map[string]string{"token": "store-value-one-0123"})
	now := time.Now()
	e.s.refs.now = func() time.Time { return now }

	res, err := tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{
		Name: "ref", Hosts: []string{testHost}, Env: "GH",
		Reference: &farstarv1.SecretReference{Store: "mem", Path: "app/github", Key: "token"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if r := res.Msg.Secret.Reference; r == nil || r.Store != "mem" || r.Path != "app/github" || res.Msg.Secret.Version != 0 {
		t.Fatalf("reference = %v", res.Msg.Secret)
	}
	putValue(t, tn, "inline", "inline-value-0123456789")
	who := grantedSandbox(t, tn, "ref", "inline")

	// The value is never written to Postgres.
	if n := e.count(`SELECT count(*) FROM secrets WHERE tenant_id = $1 AND name = 'ref' AND length(value) > 0`, tn.id); n != 0 {
		t.Fatal("a referenced secret has a stored value")
	}
	if n := e.count(`SELECT count(*) FROM secret_versions v JOIN secrets s ON s.id = v.secret_id WHERE s.name = 'ref' AND s.tenant_id = $1`, tn.id); n != 0 {
		t.Fatal("a referenced secret has versions")
	}

	sec := grantSecret(t, e.s, who, "ref")
	if sec.Value != "store-value-one-0123" || sec.Version != "store:1" || sec.Unavailable != "" {
		t.Fatalf("grant: version %q unavailable %q", sec.Version, sec.Unavailable)
	}
	// Cached within the TTL.
	reads := m.Reads()
	grantSecret(t, e.s, who, "ref")
	if m.Reads() != reads {
		t.Fatal("the store was read again within the TTL")
	}

	// A change in the store reaches the sandbox after the TTL, and the old
	// value is still scrubbed.
	m.Put("app/github", map[string]string{"token": "store-value-two-0123"})
	if sec := grantSecret(t, e.s, who, "ref"); sec.Value != "store-value-one-0123" {
		t.Fatal("value changed before the TTL")
	}
	now = now.Add(31 * time.Second)
	sec = grantSecret(t, e.s, who, "ref")
	if sec.Value != "store-value-two-0123" || sec.Version != "store:2" || len(sec.Retired) != 1 || sec.Retired[0] != "store-value-one-0123" {
		t.Fatalf("after rotation in the store: version %q retired %d", sec.Version, len(sec.Retired))
	}

	// Store down while the value is fresh: still served.
	m.SetDown(true)
	if sec := grantSecret(t, e.s, who, "ref"); sec.Value != "store-value-two-0123" {
		t.Fatal("a fresh cached value was not used while the store is down")
	}
	// Store down and the value expired: fail closed for this secret only.
	now = now.Add(31 * time.Second)
	sec = grantSecret(t, e.s, who, "ref")
	if sec.Value != "" || !strings.Contains(sec.Unavailable, "secret store mem") {
		t.Fatalf("fail closed: value set %v, unavailable %q", sec.Value != "", sec.Unavailable)
	}
	if other := grantSecret(t, e.s, who, "inline"); other.Value != "inline-value-0123456789" {
		t.Fatal("an inline secret stopped working while a store is down")
	}
	m.SetDown(false)
	if sec := grantSecret(t, e.s, who, "ref"); sec.Value != "store-value-two-0123" {
		t.Fatal("the secret did not recover with the store")
	}

	// A pinned version.
	if _, err := tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{
		Name: "ref", Hosts: []string{testHost}, Env: "GH",
		Reference: &farstarv1.SecretReference{Store: "mem", Path: "app/github", Key: "token", Version: 1},
	})); err != nil {
		t.Fatal(err)
	}
	if sec := grantSecret(t, e.s, who, "ref"); sec.Value != "store-value-one-0123" {
		t.Fatal("pinned version not used")
	}
	// A missing key is unavailable with a reason, not a grant error.
	if _, err := tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{
		Name: "ref", Hosts: []string{testHost}, Env: "GH",
		Reference: &farstarv1.SecretReference{Store: "mem", Path: "app/github", Key: "nope"},
	})); err != nil {
		t.Fatal(err)
	}
	if sec := grantSecret(t, e.s, who, "ref"); !strings.Contains(sec.Unavailable, "no key nope") {
		t.Fatalf("missing key: %q", sec.Unavailable)
	}

	for name, ref := range map[string]*farstarv1.SecretReference{
		"traversal":     {Store: "mem", Path: "../x", Key: "k"},
		"leading slash": {Store: "mem", Path: "/x", Key: "k"},
		"no key":        {Store: "mem", Path: "x"},
	} {
		_, err := tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{Name: "bad", Hosts: []string{testHost}, Reference: ref}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	_, err = tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{Name: "bad", Hosts: []string{testHost}, Reference: &farstarv1.SecretReference{Store: "absent", Path: "x", Key: "k"}}))
	wantCode(t, err, connect.CodeNotFound)

	// Switching back to an inline value, and rolling back to it later.
	v := putValue(t, tn, "ref", "inline-now-0123456789")
	if v.Reference != nil || v.Version != 1 {
		t.Fatalf("back to inline: %v", v)
	}
}

func TestSecretStoreAPI(t *testing.T) {
	var sawToken bool
	vault := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != "root" {
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"errors":["VAULT-INTERNAL-DETAIL"]}`))
			return
		}
		sawToken = true
		switch r.URL.Path {
		case "/v1/auth/token/lookup-self":
			_, _ = w.Write([]byte(`{"data":{}}`))
		case "/v1/kv/data/app":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": map[string]any{"token": "from-vault-0123456789"}, "metadata": map[string]any{"version": 4}}})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(vault.Close)

	e := newEnv(t, func(cfg *Config) { cfg.SecretStores = secretstore.Options{AllowPrivate: true} })
	shared := e.newServer() // private addresses not allowed
	ctx := context.Background()
	tn := e.newTenant()
	stores := farstarv1connect.NewSecretStoreServiceClient(http.DefaultClient, e.api.URL, bearerAuth(tn.key))

	put := func(c farstarv1connect.SecretStoreServiceClient, token string) (*farstarv1.SecretStore, error) {
		req := &farstarv1.PutSecretStoreRequest{
			Name:     "main",
			Config:   &farstarv1.PutSecretStoreRequest_Vault{Vault: &farstarv1.VaultStoreConfig{Address: vault.URL, Mount: "kv", AuthMethod: "token"}},
			CacheTtl: durationpb.New(10 * time.Second),
		}
		if token != "" {
			req.Credentials = &farstarv1.PutSecretStoreRequest_VaultCredentials{VaultCredentials: &farstarv1.VaultCredentials{Token: token}}
		}
		res, err := c.PutSecretStore(ctx, connect.NewRequest(req))
		if err != nil {
			return nil, err
		}
		return res.Msg.Store, nil
	}
	_, err := put(stores, "")
	wantCode(t, err, connect.CodeInvalidArgument) // credentials required on create
	st, err := put(stores, "root")
	if err != nil {
		t.Fatal(err)
	}
	if st.Kind != "vault" || st.GetVault().GetAddress() != vault.URL || st.CacheTtl.AsDuration() != 10*time.Second {
		t.Fatalf("store = %v", st)
	}
	// Credentials are sealed, never returned.
	var creds []byte
	_ = e.s.store.db.QueryRow(ctx, `SELECT credentials FROM secret_stores WHERE tenant_id = $1`, tn.id).Scan(&creds)
	if bytes.Contains(creds, []byte("root")) {
		t.Fatal("store credentials stored in the clear")
	}
	// Updating without credentials keeps them.
	if _, err := put(stores, ""); err != nil {
		t.Fatal(err)
	}
	test := func(path, key string) *farstarv1.TestSecretStoreResponse {
		res, err := stores.TestSecretStore(ctx, connect.NewRequest(&farstarv1.TestSecretStoreRequest{Name: "main", Path: path, Key: key}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg
	}
	if r := test("", ""); !r.Ok {
		t.Fatalf("test: %v", r.Error)
	}
	if r := test("app", "token"); !r.Ok || strings.Contains(fmt.Sprint(r), "from-vault") {
		t.Fatalf("test read: %v", r)
	}
	if r := test("missing", "token"); r.Ok || !strings.Contains(r.Error, "no secret at missing") {
		t.Fatalf("test missing: %v", r)
	}
	if _, err := put(stores, "wrong"); err != nil {
		t.Fatal(err)
	}
	if r := test("", ""); r.Ok || strings.Contains(r.Error, "VAULT-INTERNAL-DETAIL") || !strings.Contains(r.Error, "refused") {
		t.Fatalf("bad token: %v", r)
	}
	if _, err := put(stores, "root"); err != nil {
		t.Fatal(err)
	}

	// On a server that does not allow private networks, the loopback
	// address is refused.
	sharedAPI := httptest.NewServer(shared.Handler())
	t.Cleanup(sharedAPI.Close)
	_, err = put(farstarv1connect.NewSecretStoreServiceClient(http.DefaultClient, sharedAPI.URL, bearerAuth(tn.key)), "root")
	wantCode(t, err, connect.CodeInvalidArgument)

	// End to end through the grant.
	tn.connect("main", newBackend(t), 0)
	if _, err := tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{
		Name: "v", Hosts: []string{testHost}, Reference: &farstarv1.SecretReference{Store: "main", Path: "app", Key: "token"},
	})); err != nil {
		t.Fatal(err)
	}
	if sec := grantSecret(t, e.s, grantedSandbox(t, tn, "v"), "v"); sec.Value != "from-vault-0123456789" || sec.Version != "store:4" {
		t.Fatalf("vault value: version %q unavailable %q", sec.Version, sec.Unavailable)
	}
	if !sawToken {
		t.Fatal("vault never saw the token")
	}
	list, err := stores.ListSecretStores(ctx, connect.NewRequest(&farstarv1.ListSecretStoresRequest{}))
	if err != nil || len(list.Msg.Stores) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}
	_, err = stores.DeleteSecretStore(ctx, connect.NewRequest(&farstarv1.DeleteSecretStoreRequest{Name: "main"}))
	wantCode(t, err, connect.CodeFailedPrecondition)
	if _, err := tn.secrets.DeleteSecret(ctx, connect.NewRequest(&farstarv1.DeleteSecretRequest{Name: "v"})); err != nil {
		t.Fatal(err)
	}
	if _, err := stores.DeleteSecretStore(ctx, connect.NewRequest(&farstarv1.DeleteSecretStoreRequest{Name: "main"})); err != nil {
		t.Fatal(err)
	}
	_, err = stores.DeleteSecretStore(ctx, connect.NewRequest(&farstarv1.DeleteSecretStoreRequest{Name: "main"}))
	wantCode(t, err, connect.CodeNotFound)
}
