package daytona

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"farstar.sh/farstar/internal/provider"
)

// TestLive runs create -> exec -> write file -> read back -> delete against
// the real Daytona API. It is skipped unless DAYTONA_API_KEY is set.
//
// Optional settings: DAYTONA_API_URL, DAYTONA_ORGANIZATION_ID, DAYTONA_TARGET,
// and one of DAYTONA_TEST_SNAPSHOT or DAYTONA_TEST_IMAGE to pick what the
// sandbox boots from (Daytona's default snapshot otherwise).
func TestLive(t *testing.T) {
	apiKey := os.Getenv("DAYTONA_API_KEY")
	if apiKey == "" {
		t.Skip("DAYTONA_API_KEY is not set")
	}
	d, err := New(provider.Credentials{
		"api_key":         apiKey,
		"api_url":         os.Getenv("DAYTONA_API_URL"),
		"organization_id": os.Getenv("DAYTONA_ORGANIZATION_ID"),
		"target":          os.Getenv("DAYTONA_TARGET"),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()

	spec := provider.Spec{
		Snapshot:       os.Getenv("DAYTONA_TEST_SNAPSHOT"),
		Image:          os.Getenv("DAYTONA_TEST_IMAGE"),
		Labels:         map[string]string{"farstarTest": "live"},
		Env:            map[string]string{"FARSTAR_LIVE": "1"},
		IdempotencyKey: "farstar-live-" + randomHex(8),
		AutoStopAfter:  10 * time.Minute,
	}

	// Register the cleanup before creating: a Create that fails halfway
	// cleans up after itself, and this covers everything after it. The
	// sandbox name is derived from the idempotency key, so it can be deleted
	// even if Create never returned an ID.
	id := namePrefix + keyHash(spec.IdempotencyKey)
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer ccancel()
		if err := d.Delete(cctx, id); err != nil {
			t.Errorf("cleanup: delete %s: %v", id, err)
		}
	})

	sb, err := d.Create(ctx, spec)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id = sb.ID
	t.Logf("created sandbox %s in %s", sb.ID, sb.Region)
	if sb.State != provider.StateRunning {
		t.Fatalf("state = %s, want running", sb.State)
	}

	again, err := d.Create(ctx, spec)
	if err != nil {
		t.Fatalf("idempotent Create: %v", err)
	}
	if again.ID != sb.ID {
		// Make sure the stray one goes away too.
		_ = d.Delete(ctx, again.ID)
		t.Fatalf("retry with the same key made a second sandbox %s", again.ID)
	}

	res, err := d.Exec(ctx, sb.ID, []string{"sh", "-c", "set -e\necho out; echo err >&2; exit 7"}, provider.ExecOptions{})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 7 {
		t.Errorf("exit code = %d, want 7", res.ExitCode)
	}
	t.Logf("stdout %q stderr %q", res.Stdout, res.Stderr)
	if !strings.Contains(string(res.Stdout), "out") {
		t.Errorf("stdout = %q, want it to contain \"out\"", res.Stdout)
	}

	res, err = d.Exec(ctx, sb.ID, []string{"printenv", "FARSTAR_EXEC"}, provider.ExecOptions{Env: map[string]string{"FARSTAR_EXEC": "it's set"}})
	if err != nil || strings.TrimSpace(string(res.Stdout)) != "it's set" {
		t.Errorf("exec env: %q, %v", res.Stdout, err)
	}

	const path = "/tmp/farstar-live/nested/hello.sh"
	const content = "#!/bin/sh\necho hello from farstar\n"
	if err := d.WriteFile(ctx, sb.ID, path, strings.NewReader(content), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	res, err = d.Exec(ctx, sb.ID, []string{"cat", path}, provider.ExecOptions{})
	if err != nil {
		t.Fatalf("Exec cat: %v", err)
	}
	if string(res.Stdout) != content {
		t.Errorf("read back %q, want %q", res.Stdout, content)
	}
	res, err = d.Exec(ctx, sb.ID, []string{path}, provider.ExecOptions{})
	if err != nil || res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "hello from farstar") {
		t.Errorf("running the uploaded file: %+v, %v", res, err)
	}

	if err := d.Delete(ctx, sb.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := d.Delete(ctx, sb.ID); err != nil {
		t.Fatalf("second Delete: %v", err)
	}
}
