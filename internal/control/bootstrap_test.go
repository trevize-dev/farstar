package control

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/provider"
)

// scriptSandbox runs the bootstrap scripts with a real sh, with sandboxDir
// and shmRunDir mapped to temporary directories (as the host driver does).
type scriptSandbox struct {
	t        *testing.T
	dir, shm string
}

func newScriptSandbox(t *testing.T) *scriptSandbox {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	root := t.TempDir()
	return &scriptSandbox{t: t, dir: filepath.Join(root, "farstar"), shm: filepath.Join(root, "shm-farstar")}
}

func (s *scriptSandbox) mapScript(script string) string {
	script = strings.ReplaceAll(script, shmRunDir, s.shm)
	return strings.ReplaceAll(script, sandboxDir, s.dir)
}

func (s *scriptSandbox) run(script string, env ...string) (string, string, error) {
	s.t.Helper()
	cmd := exec.Command("sh", "-c", s.mapScript(script))
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func (s *scriptSandbox) mustRun(script string, env ...string) string {
	s.t.Helper()
	out, stderr, err := s.run(script, env...)
	if err != nil {
		s.t.Fatalf("script failed: %v\n%s", err, stderr)
	}
	return out
}

func (s *scriptSandbox) path(p string) string { return s.mapScript(p) }

func perm(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestProbeScriptPreparesPrivateDirs(t *testing.T) {
	s := newScriptSandbox(t)
	kv := parseKeyValues([]byte(s.mustRun(probeScript(false))))
	if kv["arch"] == "" || kv["shm"] != "" {
		t.Fatalf("probe output %v", kv)
	}
	if got := perm(t, s.dir); got != 0o755 {
		t.Errorf("%s has mode %o, want 755", s.dir, got)
	}
	if got := perm(t, s.path(runDir)); got != 0o700 {
		t.Errorf("%s has mode %o, want 700", runDir, got)
	}
	if _, err := os.Lstat(s.shm); err == nil {
		t.Error("the probe created the tmpfs directory although it was not asked to")
	}

	// A group-writable directory is tightened again.
	if err := os.Chmod(s.dir, 0o777); err != nil {
		t.Fatal(err)
	}
	s.mustRun(probeScript(false))
	if got := perm(t, s.dir); got != 0o755 {
		t.Errorf("after a second probe %s has mode %o, want 755", s.dir, got)
	}
}

func TestProbeScriptRefusesSymlinkedDir(t *testing.T) {
	s := newScriptSandbox(t)
	target := t.TempDir()
	if err := os.Symlink(target, s.dir); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := s.run(probeScript(false))
	if err == nil || !strings.Contains(stderr, "symbolic link") {
		t.Fatalf("probe with a symlinked directory: err %v, stderr %q", err, stderr)
	}
	// Nothing was created through the link.
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Errorf("the probe wrote through the symlink: %v", entries)
	}

	// The same for a symlinked run directory.
	s = newScriptSandbox(t)
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, s.path(runDir)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.run(probeScript(false)); err == nil {
		t.Fatal("probe accepted a symlinked run directory")
	}
}

func TestInstallScriptUsesOnlyThisUpload(t *testing.T) {
	s := newScriptSandbox(t)
	s.mustRun(probeScript(false))
	const fresh = "#!/bin/sh\necho fresh\n"
	// A plain upload with a stale compressed file from an earlier, failed
	// install next to it.
	if err := os.WriteFile(s.path(agentPath+".new"), []byte(fresh), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path(agentPath+".gz"), []byte("stale, not even gzip"), 0o644); err != nil {
		t.Fatal(err)
	}
	kv := parseKeyValues([]byte(s.mustRun(installScript(false))))
	got, err := os.ReadFile(s.path(agentPath))
	if err != nil || string(got) != fresh {
		t.Fatalf("installed %q (%v), want the plain upload", got, err)
	}
	if _, err := os.Stat(s.path(agentPath + ".gz")); err == nil {
		t.Error("the stale compressed file was left behind")
	}
	if perm(t, s.path(agentPath)) != 0o755 {
		t.Error("the installed agent is not executable")
	}
	sum := sha256.Sum256([]byte(fresh))
	bin := agentBinary{sha256: hex.EncodeToString(sum[:]), size: int64(len(fresh))}
	if kv["size"] != strconv.Itoa(len(fresh)) {
		t.Errorf("size=%q, want %d", kv["size"], len(fresh))
	}
	if err := verifyInstall(kv, bin); err != nil {
		t.Error(err)
	}
}

func TestVerifyInstall(t *testing.T) {
	bin := agentBinary{sha256: "abc", size: 10}
	for _, tc := range []struct {
		kv map[string]string
		ok bool
	}{
		{map[string]string{"size": "10", "sha": "abc"}, true},
		{map[string]string{"size": "10"}, true}, // no checksum tool
		{map[string]string{}, true},             // an older or fake script
		{map[string]string{"size": "9"}, false}, // truncated, no checksum tool
		{map[string]string{"size": "10", "sha": "def"}, false},
	} {
		if err := verifyInstall(tc.kv, bin); (err == nil) != tc.ok {
			t.Errorf("verifyInstall(%v) = %v, want ok=%v", tc.kv, err, tc.ok)
		}
	}
}

func TestStartScriptPassesOnlyTheTokenFile(t *testing.T) {
	s := newScriptSandbox(t)
	s.mustRun(probeScript(false))
	// A stand-in agent that records what it was started with. It is
	// installed without the execute bit: the start script must set it,
	// because a reused binary is not installed again.
	fake := "#!/bin/sh\necho \"file=$FARSTAR_TOKEN_FILE\"\necho \"token=$FARSTAR_TOKEN\"\nls \"$(dirname \"$FARSTAR_TOKEN_FILE\")\"\n"
	if err := os.WriteFile(s.path(agentPath), []byte(fake), 0o644); err != nil {
		t.Fatal(err)
	}
	stale, err := tokenFileName(runDir)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := tokenFileName(runDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{stale, cur} {
		if err := os.WriteFile(s.path(f), []byte("tok"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s.mustRun(startAgentScript(runDir), "FARSTAR_TOKEN_FILE="+s.path(cur))
	log, err := os.ReadFile(filepath.Join(s.dir, "agent.log"))
	if err != nil {
		t.Fatal(err)
	}
	out := string(log)
	if !strings.Contains(out, "file="+s.path(cur)) || !strings.Contains(out, "token=\n") {
		t.Errorf("agent started with:\n%s", out)
	}
	if strings.Contains(out, filepath.Base(stale)) || !strings.Contains(out, filepath.Base(cur)) {
		t.Errorf("stale token files were not removed, or the current one was:\n%s", out)
	}
	if perm(t, s.path(agentPath)) != 0o755 {
		t.Error("the start script did not make the agent executable")
	}
}

func TestTokenDir(t *testing.T) {
	for _, tc := range []struct {
		driver string
		shm    bool
		want   string
	}{
		{"daytona", true, shmRunDir},
		{"e2b", false, runDir},
		{"docker", true, runDir},
		{"host", true, runDir},
	} {
		c := &connHandle{drv: namedDriver{name: tc.driver}}
		if got := tokenDir(c, sandboxProbe{shm: tc.shm}); got != tc.want {
			t.Errorf("tokenDir(%s, shm=%v) = %s, want %s", tc.driver, tc.shm, got, tc.want)
		}
	}
	a, _ := tokenFileName(runDir)
	b, _ := tokenFileName(runDir)
	if a == b || !strings.HasPrefix(a, runDir+"/agent-") || !strings.HasSuffix(a, ".token") {
		t.Errorf("token file names %q, %q", a, b)
	}
}

// namedDriver is a driver that only has a name.
type namedDriver struct {
	provider.Driver
	name string
}

func (d namedDriver) Name() string { return d.name }

// TestBootstrapPassesTheTokenInAFile checks that the agent token reaches the
// sandbox only as a file the agent deletes, never in an environment.
func TestBootstrapPassesTheTokenInAFile(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("c", b, 0)
	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Connections: []string{"c"}}).Sandbox

	b.mu.Lock()
	defer b.mu.Unlock()
	if slices.Contains(b.seen, "FARSTAR_TOKEN") {
		t.Error("FARSTAR_TOKEN was passed to the driver")
	}
	psb := b.sandboxes[sb.ProviderSandboxId]
	if psb.agentToken == "" {
		t.Fatal("the agent was not started with a token")
	}
	var tokenFiles []string
	for p := range b.writes {
		if strings.HasPrefix(p, runDir+"/agent-") && strings.HasSuffix(p, ".token") {
			tokenFiles = append(tokenFiles, p)
		}
	}
	if len(tokenFiles) != 1 {
		t.Fatalf("token files written: %v", tokenFiles)
	}
	if _, ok := psb.files[tokenFiles[0]]; ok {
		t.Error("the token file is still there after the agent started")
	}
}
