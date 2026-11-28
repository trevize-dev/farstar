package e2b

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"farstar.sh/farstar/internal/provider"
)

// TestLive runs the whole contract against the real E2B service. It needs
// E2B_API_KEY and is skipped without it. E2B_DOMAIN, E2B_API_URL and
// E2B_TEMPLATE are optional. It always deletes the sandbox it created.
func TestLive(t *testing.T) {
	apiKey := os.Getenv("E2B_API_KEY")
	if apiKey == "" {
		t.Skip("E2B_API_KEY is not set")
	}
	d, err := New(provider.Credentials{
		"api_key": apiKey,
		"domain":  os.Getenv("E2B_DOMAIN"),
		"api_url": os.Getenv("E2B_API_URL"),
		"timeout": "5m",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	spec := provider.Spec{
		Image:          os.Getenv("E2B_TEMPLATE"),
		Env:            map[string]string{"FARSTAR_LIVE": "sandbox-env"},
		Labels:         map[string]string{"farstar-sandbox-id": "live-test"},
		IdempotencyKey: "farstar-live-" + time.Now().UTC().Format("20060102t150405.000000000"),
	}
	sb, err := d.Create(ctx, spec)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Logf("created sandbox %s", sb.ID)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cleanupCancel()
		if err := d.Delete(cleanupCtx, sb.ID); err != nil {
			t.Errorf("Delete %s: %v (delete it by hand)", sb.ID, err)
		}
	})

	// A retried Create returns the same sandbox.
	again, err := d.Create(ctx, spec)
	if err != nil {
		t.Fatalf("retried Create: %v", err)
	}
	if again.ID != sb.ID {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		_ = d.Delete(cleanupCtx, again.ID)
		cleanupCancel()
		t.Fatalf("retried Create made a second sandbox: %s and %s", sb.ID, again.ID)
	}

	got, err := d.Get(ctx, sb.ID)
	if err != nil || got.State != provider.StateRunning {
		t.Fatalf("Get: %+v, %v", got, err)
	}

	// Output, stderr, exit code, and both kinds of environment.
	res, err := d.Exec(ctx, sb.ID, []string{"sh", "-c", `echo "out:$FARSTAR_LIVE:$CALL_ENV"; echo err >&2; exit 7`},
		provider.ExecOptions{Env: map[string]string{"CALL_ENV": "call-env"}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if strings.TrimSpace(string(res.Stdout)) != "out:sandbox-env:call-env" || strings.TrimSpace(string(res.Stderr)) != "err" || res.ExitCode != 7 {
		t.Fatalf("Exec: stdout=%q stderr=%q exit=%d", res.Stdout, res.Stderr, res.ExitCode)
	}

	// Write a file into a directory that does not exist yet, read it back.
	const path = "/opt/farstar-live/nested/hello.sh"
	const content = "#!/bin/sh\necho hello from farstar\n"
	if err := d.WriteFile(ctx, sb.ID, path, strings.NewReader(content), 0o750); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	res, err = d.Exec(ctx, sb.ID, []string{"cat", path}, provider.ExecOptions{})
	if err != nil || res.ExitCode != 0 || string(res.Stdout) != content {
		t.Fatalf("read back: stdout=%q stderr=%q exit=%d err=%v", res.Stdout, res.Stderr, res.ExitCode, err)
	}
	res, err = d.Exec(ctx, sb.ID, []string{"stat", "-c", "%a %U", path}, provider.ExecOptions{})
	if err != nil || strings.TrimSpace(string(res.Stdout)) != "750 root" {
		t.Fatalf("mode and owner: stdout=%q stderr=%q err=%v", res.Stdout, res.Stderr, err)
	}

	// A detached command keeps running after Exec returns.
	if _, err := d.Exec(ctx, sb.ID, []string{"sh", "-c", "sleep 3; echo done > /tmp/farstar-detached"}, provider.ExecOptions{Detach: true}); err != nil {
		t.Fatalf("detached Exec: %v", err)
	}
	res, err = d.Exec(ctx, sb.ID, []string{"sh", "-c", "for i in $(seq 1 20); do [ -f /tmp/farstar-detached ] && exit 0; sleep 1; done; exit 1"}, provider.ExecOptions{})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("detached command did not finish: exit=%d err=%v", res.ExitCode, err)
	}

	if err := d.Delete(ctx, sb.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := d.Delete(ctx, sb.ID); err != nil {
		t.Fatalf("second Delete: %v", err)
	}
	if _, err := d.Get(ctx, sb.ID); provider.KindOf(err) != provider.KindNotFound {
		t.Fatalf("Get after Delete: %v", err)
	}
}
