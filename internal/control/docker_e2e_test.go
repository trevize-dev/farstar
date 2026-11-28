package control

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/agentapi"
	_ "farstar.sh/farstar/internal/provider/docker"
	"farstar.sh/farstar/internal/relay"
)

const (
	dockerTestEnv = "FARSTAR_TEST_DOCKER"
	// dockerTestLabel marks the containers this test creates, so cleanup
	// can remove exactly those and nothing else.
	dockerTestLabel = "farstar-test"
	dockerTestValue = "control-e2e"
)

// TestDockerEndToEnd creates a real sandbox on the local Docker daemon: the
// control plane places it through the docker driver, uploads a real agent
// built for the daemon's architecture, and the agent dials a real relay.
//
// It is opt-in: set FARSTAR_TEST_DOCKER=1 (and FARSTAR_TEST_DATABASE_URL).
// FARSTAR_TEST_DOCKER_IMAGE picks the image (default alpine:3.20).
func TestDockerEndToEnd(t *testing.T) {
	if os.Getenv(dockerTestEnv) == "" {
		t.Skipf("%s is not set: skipping the Docker end-to-end test", dockerTestEnv)
	}
	archOut, err := exec.Command("docker", "info", "--format", "{{.Architecture}}").Output()
	if err != nil {
		t.Skipf("docker info failed, skipping: %v", err)
	}
	arch, err := agentArch(string(archOut))
	if err != nil {
		t.Skipf("skipping: %v", err)
	}
	image := os.Getenv("FARSTAR_TEST_DOCKER_IMAGE")
	if image == "" {
		image = "alpine:3.20"
	}

	e := newEnv(t)
	ctx := context.Background()

	// A real agent for the daemon's architecture.
	agentDir := t.TempDir()
	buildAgent := func(version string) error {
		build := exec.Command("go", "build", "-ldflags", "-s -w -X main.version="+version,
			"-o", filepath.Join(agentDir, "farstar-agent-linux-"+arch), "./cmd/farstar-agent")
		build.Dir = filepath.Join("..", "..")
		build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			return fmt.Errorf("%v\n%s", err, out)
		}
		// Ship the compressed agent too, as the server image does.
		gzipAgent(t, agentDir, arch)
		return nil
	}
	if err := buildAgent("e2e-1"); err != nil {
		t.Skipf("no linux agent binary available (go build failed), skipping: %v", err)
	}

	// The relay must be reachable from inside a container: listen on all
	// interfaces and hand the agent the host's name as seen from Docker.
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	relaySrv := httptest.NewUnstartedServer(relay.New(relay.Config{PublicKey: e.pub, Logger: testLogger(t)}))
	relaySrv.Listener.Close()
	relaySrv.Listener = ln
	relaySrv.Start()
	t.Cleanup(relaySrv.Close)
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	local := "http://127.0.0.1:" + port

	s := e.newServer(func(cfg *Config) {
		cfg.RelayPublicURL = "http://host.docker.internal:" + port
		cfg.AgentDir = agentDir
	})
	s.tune.agentWait = 60 * time.Second
	// The control plane runs on the host, where host.docker.internal may not
	// resolve: reach the relay on loopback instead.
	s.httpc = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, "127.0.0.1:"+port)
		},
	}}
	api := httptest.NewServer(s.Handler())
	t.Cleanup(api.Close)
	key, err := s.CreateTenant(ctx, "docker-e2e")
	if err != nil {
		t.Fatal(err)
	}
	tn := e.clientsAt(api.URL, key)

	containers := func(filter string) []string {
		out, err := exec.Command("docker", "ps", "-aq", "--filter", "label="+filter).Output()
		if err != nil {
			t.Fatalf("docker ps: %v", err)
		}
		return strings.Fields(string(out))
	}
	t.Cleanup(func() {
		// Only containers carrying this test's label.
		for _, id := range containers(dockerTestLabel + "=" + dockerTestValue) {
			_ = exec.Command("docker", "rm", "-f", id).Run()
		}
	})

	if _, err := tn.conns.CreateConnection(ctx, connect.NewRequest(&farstarv1.CreateConnectionRequest{Name: "local", Provider: "docker"})); err != nil {
		t.Fatal(err)
	}
	if _, err := tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{
		Name: "api", Value: "real-value-that-must-stay-out", Hosts: []string{"api.example.com"}, Env: "API_TOKEN",
	})); err != nil {
		t.Fatal(err)
	}

	created := tn.mustCreate(&farstarv1.CreateSandboxRequest{
		Image: image, Secrets: []string{"api"}, Labels: map[string]string{dockerTestLabel: dockerTestValue},
	})
	sb := created.Sandbox
	if sb.State != farstarv1.SandboxState_SANDBOX_STATE_RUNNING || sb.Provider != "docker" {
		t.Fatalf("sandbox = %v", sb)
	}
	if got := containers(labelSandboxID + "=" + sb.Id); len(got) != 1 {
		t.Fatalf("%d containers carry the sandbox ID label, want 1", len(got))
	}

	// Run a command in the container through relay and agent.
	ac := &agentapi.Client{RelayURL: local, Sandbox: sb.Id, Token: created.Token}
	run := func(script string) string {
		t.Helper()
		res, err := ac.Exec(ctx, agentapi.ExecRequest{Cmd: []string{"sh", "-c", script}, TimeoutSeconds: 30})
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("exec %q: exit %d, %v\n%s", script, res.ExitCode, err, res.Stderr)
		}
		return strings.TrimSpace(string(res.Stdout))
	}
	if got := run("uname -s"); got != "Linux" {
		t.Errorf("uname -s = %q", got)
	}
	// The sandbox holds the placeholder, never the value, and trusts the
	// grant CA through the bundle the control plane built.
	secrets, err := tn.secrets.ListSecrets(ctx, connect.NewRequest(&farstarv1.ListSecretsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if got := run(`printf %s "$API_TOKEN"`); got != secrets.Msg.Secrets[0].Placeholder {
		t.Errorf("API_TOKEN in the sandbox = %q, want the placeholder", got)
	}
	if got := run(`test "$SSL_CERT_FILE" = ` + bundlePath + ` && grep -c "BEGIN CERTIFICATE" "$SSL_CERT_FILE"`); got == "0" {
		t.Error("the CA bundle is empty")
	}
	if got := run(`test "$NODE_EXTRA_CA_CERTS" = ` + caPath + ` && grep -c "BEGIN CERTIFICATE" "$NODE_EXTRA_CA_CERTS"`); got != "1" {
		t.Errorf("the grant CA file holds %s certificates, want 1", got)
	}
	if got := run(`case "$HTTPS_PROXY" in https://farstar:fst1.*@egress.test) echo ok;; *) echo bad;; esac`); got != "ok" {
		t.Error("HTTPS_PROXY in the sandbox has the wrong shape")
	}

	// The compressed agent went over the wire, once.
	if got := s.stats.agentUploads.Load(); got != 1 {
		t.Errorf("%d agent uploads for one sandbox", got)
	}
	if got := run(`ls ` + sandboxDir + ` | grep -c 'farstar-agent\.'` + " || true"); got != "0" {
		t.Errorf("staging files were left in the sandbox: %s", got)
	}

	// Renew the agent token on the live sandbox: the real agent takes the
	// new token over the relay and keeps both tunnels.
	s.tune.tokenRenewBefore = 48 * time.Hour
	if err := s.renewTokens(ctx); err != nil {
		t.Fatal(err)
	}
	if pushes, restarts := s.stats.tokenPushes.Load(), s.stats.tokenRestarts.Load(); pushes != 1 || restarts != 0 {
		t.Errorf("token renewal: %d pushes, %d restarts, want one push", pushes, restarts)
	}
	s.tune.tokenRenewBefore = 12 * time.Hour
	if got := run("echo after-renewal"); got != "after-renewal" {
		t.Errorf("exec after the token renewal: %q", got)
	}

	// A snapshot of this sandbox contains the agent. A sandbox created from
	// it needs no upload: only the agent start runs.
	snap, err := tn.sandboxes.CreateSnapshot(ctx, connect.NewRequest(&farstarv1.CreateSnapshotRequest{SandboxId: sb.Id, Name: "with-agent"}))
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	t.Cleanup(func() {
		_, _ = tn.sandboxes.DeleteSnapshot(context.Background(), connect.NewRequest(&farstarv1.DeleteSnapshotRequest{Id: snap.Msg.Snapshot.Id}))
	})
	run(`echo marker > /root/from-snapshot 2>/dev/null || true`)
	uploads, reuses := s.stats.agentUploads.Load(), s.stats.agentReuses.Load()
	began := time.Now()
	restored := tn.mustCreate(&farstarv1.CreateSandboxRequest{
		SnapshotId: snap.Msg.Snapshot.Id, Labels: map[string]string{dockerTestLabel: dockerTestValue},
	})
	t.Logf("create from a snapshot that contains the agent took %s", time.Since(began).Round(time.Millisecond))
	if got := s.stats.agentUploads.Load(); got != uploads {
		t.Errorf("creating from a snapshot with the agent uploaded it again (%d uploads)", got-uploads)
	}
	if got := s.stats.agentReuses.Load(); got != reuses+1 {
		t.Errorf("the agent in the snapshot was not recognised (%d reuses)", got-reuses)
	}
	rc := &agentapi.Client{RelayURL: local, Sandbox: restored.Sandbox.Id, Token: restored.Token}
	if res, err := rc.Exec(ctx, agentapi.ExecRequest{Cmd: []string{"uname", "-s"}}); err != nil || strings.TrimSpace(string(res.Stdout)) != "Linux" {
		t.Errorf("exec in the restored sandbox: %q %v", res.Stdout, err)
	}
	if _, err := tn.sandboxes.DeleteSandbox(ctx, connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: restored.Sandbox.Id})); err != nil {
		t.Errorf("delete restored sandbox: %v", err)
	}

	// A newer agent binary in AgentDir: bootstrapping the running sandbox
	// again replaces the binary and the process. Exactly one agent runs
	// afterwards, and it is the new one.
	if err := buildAgent("e2e-2"); err != nil {
		t.Fatal(err)
	}
	conn, err := s.openConnection(ctx, tenantID(t, s, key), sb.ConnectionId)
	if err != nil {
		t.Fatal(err)
	}
	uploads = s.stats.agentUploads.Load()
	err = s.bootstrap(ctx, conn, bootstrapInput{
		tenant: tenantID(t, s, key), sandboxID: sb.Id, providerSandboxID: sb.ProviderSandboxId,
		tokenExpiry: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("bootstrap over a running agent: %v", err)
	}
	if got := s.stats.agentUploads.Load(); got != uploads+1 {
		t.Errorf("a changed agent binary caused %d uploads, want 1", got-uploads)
	}
	eventually(t, "the new agent to answer", func() bool {
		info, err := ac.Info(ctx)
		return err == nil && info.Version == "e2e-2"
	})
	countAgents := `n=0; for p in /proc/[0-9]*; do case "$(readlink "$p/exe" 2>/dev/null)" in *farstar-agent*) n=$((n+1));; esac; done; echo $n`
	eventually(t, "the old agent process to be gone", func() bool {
		res, err := ac.Exec(ctx, agentapi.ExecRequest{Cmd: []string{"sh", "-c", countAgents}})
		return err == nil && strings.TrimSpace(string(res.Stdout)) == "1"
	})

	// Stop and start: the agent comes back.
	if _, err := tn.sandboxes.StopSandbox(ctx, connect.NewRequest(&farstarv1.StopSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if _, err := tn.sandboxes.StartSandbox(ctx, connect.NewRequest(&farstarv1.StartSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatalf("start: %v", err)
	}
	eventually(t, "exec to work again after a restart", func() bool {
		res, err := ac.Exec(ctx, agentapi.ExecRequest{Cmd: []string{"true"}})
		return err == nil && res.ExitCode == 0
	})

	// The conformance probe against the same daemon.
	probe, err := tn.conns.TestConnection(ctx, connect.NewRequest(&farstarv1.TestConnectionRequest{Id: "local", Image: image}))
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range probe.Msg.Steps {
		if !st.Ok {
			t.Errorf("probe step %s failed: %s", st.Name, st.Error)
		}
	}
	if got := containers("farstar-probe=true"); len(got) != 0 {
		t.Errorf("the probe left containers behind: %v", got)
	}

	if _, err := tn.sandboxes.DeleteSandbox(ctx, connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := containers(labelSandboxID + "=" + sb.Id); len(got) != 0 {
		t.Errorf("the container still exists after delete: %v", got)
	}
}

// tenantID resolves an API key to its tenant.
func tenantID(t *testing.T, s *Server, key string) string {
	t.Helper()
	id, err := s.store.tenantByKeyHash(context.Background(), hashAPIKey(key))
	if err != nil {
		t.Fatal(err)
	}
	return id
}
