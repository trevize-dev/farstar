package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"farstar.sh/farstar/internal/control"
)

// operatorDB returns a migrated database in a schema of its own, or skips
// without FARSTAR_TEST_DATABASE_URL.
func operatorDB(t *testing.T) (string, *control.Server) {
	t.Helper()
	base := os.Getenv("FARSTAR_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("FARSTAR_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	schema := "cmd_" + strings.ToLower(randomSuffix()+randomSuffix())
	if _, err := conn.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	conn.Close(ctx)
	t.Cleanup(func() {
		if c, err := pgx.Connect(ctx, base); err == nil {
			_, _ = c.Exec(ctx, `DROP SCHEMA `+schema+` CASCADE`)
			c.Close(ctx)
		}
	})
	u, _ := url.Parse(base)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	cp, err := control.New(ctx, control.Config{DatabaseURL: u.String(), SigningKey: priv, EncryptionKey: key, RelayPublicURL: "http://relay.test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cp.Close)
	t.Setenv("FARSTAR_DATABASE_URL", u.String())
	return u.String(), cp
}

func runOperator(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	old := stdout
	stdout = &out
	defer func() { stdout = old }()
	err := serverCommand(context.Background(), args)
	return out.String(), err
}

func TestOperatorCommands(t *testing.T) {
	_, cp := operatorDB(t)
	ctx := context.Background()
	if _, err := cp.CreateTenant(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FARSTAR_LIMIT_RUNNING_SANDBOXES", "7")

	out, err := runOperator(t, "tenants", "list")
	if err != nil || !strings.Contains(out, "acme") || !strings.Contains(out, "active") {
		t.Fatalf("list: %v\n%s", err, out)
	}
	out, err = runOperator(t, "tenants", "limits", "set", "acme", "sessions=3", "relay_bytes_per_month=50GB", "--actor", "alice")
	if err != nil || !strings.Contains(out, "sessions") || !strings.Contains(out, "override") {
		t.Fatalf("limits set: %v\n%s", err, out)
	}
	out, err = runOperator(t, "tenants", "show", "acme")
	if err != nil || !strings.Contains(out, "46.6 GiB") || !regexpLine(out, "running_sandboxes", "7", "default") || !regexpLine(out, "sessions", "3", "override") {
		t.Fatalf("show: %v\n%s", err, out)
	}
	if _, err := runOperator(t, "tenants", "limits", "set", "acme", "bogus=1"); err == nil {
		t.Fatal("an unknown limit was accepted")
	}
	if _, err := runOperator(t, "tenants", "limits", "clear", "acme", "sessions"); err != nil {
		t.Fatal(err)
	}
	out, err = runOperator(t, "tenants", "suspend", "acme", "--reason", "spam", "--actor", "alice")
	if err != nil || !strings.Contains(out, "State:     suspended") || !strings.Contains(out, "(spam)") {
		t.Fatalf("suspend: %v\n%s", err, out)
	}
	if _, err := runOperator(t, "tenants", "unsuspend", "acme"); err != nil {
		t.Fatal(err)
	}

	// Delete asks first; a wrong answer changes nothing.
	old := stdin
	stdin = strings.NewReader("no\n")
	_, err = runOperator(t, "tenants", "delete", "acme", "--no-wait")
	stdin = old
	if err == nil || !strings.Contains(err.Error(), "not confirmed") {
		t.Fatalf("unconfirmed delete: %v", err)
	}
	if _, err := runOperator(t, "tenants", "delete", "acme", "--yes", "--no-wait"); err != nil {
		t.Fatal(err)
	}
	out, err = runOperator(t, "tenants", "show", "acme")
	if err != nil || !strings.Contains(out, "State:     deleting") {
		t.Fatalf("show after delete: %v\n%s", err, out)
	}
	out, err = runOperator(t, "audit", "--tenant", "acme")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"operator:alice", control.AuditLimitsSet, control.AuditSuspended, control.AuditUnsuspended, control.AuditDeleteRequested, "reason=spam"} {
		if !strings.Contains(out, want) {
			t.Errorf("audit lacks %q:\n%s", want, out)
		}
	}
	if _, err := runOperator(t, "takedown", "port", "nope"); err == nil {
		t.Fatal("a bad label was accepted")
	}
	if _, err := runOperator(t, "tenants", "show", "nobody"); err == nil {
		t.Fatal("an unknown tenant was shown")
	}
}

// regexpLine reports whether a line starts with name and holds the words.
func regexpLine(out, name string, words ...string) bool {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != name {
			continue
		}
		ok := true
		for _, w := range words {
			found := false
			for _, x := range f[1:] {
				if x == w {
					found = true
				}
			}
			ok = ok && found
		}
		if ok {
			return true
		}
	}
	return false
}
