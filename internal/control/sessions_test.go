package control

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/gen/farstar/v1/farstarv1connect"
	"farstar.sh/farstar/internal/agentapi"
)

type sessionClients struct {
	sessions farstarv1connect.SessionServiceClient
	envs     farstarv1connect.EnvironmentServiceClient
}

func (tn *tenant) sessionClients() sessionClients {
	auth := bearerAuth(tn.key)
	return sessionClients{
		sessions: farstarv1connect.NewSessionServiceClient(http.DefaultClient, tn.e.api.URL, auth),
		envs:     farstarv1connect.NewEnvironmentServiceClient(http.DefaultClient, tn.e.api.URL, auth),
	}
}

func (c sessionClients) get(t *testing.T, ref string) *farstarv1.Session {
	t.Helper()
	res, err := c.sessions.GetSession(context.Background(), connect.NewRequest(&farstarv1.GetSessionRequest{Id: ref}))
	if err != nil {
		t.Fatalf("get session %s: %v", ref, err)
	}
	return res.Msg.Session
}

func (c sessionClients) create(t *testing.T, req *farstarv1.CreateSessionRequest) *farstarv1.CreateSessionResponse {
	t.Helper()
	res, err := c.sessions.CreateSession(context.Background(), connect.NewRequest(req))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return res.Msg
}

func TestSessionLifecycle(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	c := tn.sessionClients()
	ctx := context.Background()

	res := c.create(t, &farstarv1.CreateSessionRequest{
		Name: "fix-login", Sandbox: &farstarv1.CreateSandboxRequest{Image: "img"}, Tool: "opencode",
		ToolConfig: map[string]string{"port": "4096", "process": "opencode"},
		Source:     &farstarv1.SessionSource{Repo: "github.com/acme/app", RepoPath: "/home/me/app", Host: "laptop", BaseBranch: "main", BaseCommit: "abc"},
		Directory:  "/home/me/app", Branch: "main",
	})
	s := res.Session
	if res.CreatedSandbox.GetId() == "" || res.Token == "" || s.GetSandboxId() != res.CreatedSandbox.GetId() {
		t.Fatalf("create: %+v", res)
	}
	if s.GetState() != farstarv1.SessionState_SESSION_STATE_RUNNING || !s.GetCanStop() || s.GetProvider() != fakeProvider {
		t.Errorf("new session: state %s can_stop %v provider %q", s.GetState(), s.GetCanStop(), s.GetProvider())
	}
	if got := s.GetAutoStopAfter().AsDuration(); got != defaultSessionAutoStop {
		t.Errorf("auto_stop_after = %s, want the default %s", got, defaultSessionAutoStop)
	}

	// By name and by ID.
	if got := c.get(t, "fix-login"); got.GetId() != s.GetId() {
		t.Errorf("by name: %s", got.GetId())
	}
	if got := c.get(t, s.GetId()); got.GetName() != "fix-login" || got.GetSource().GetRepo() != "github.com/acme/app" {
		t.Errorf("by ID: %+v", got)
	}

	// Names are unique among open sessions.
	_, err := c.sessions.CreateSession(ctx, connect.NewRequest(&farstarv1.CreateSessionRequest{Name: "fix-login", SandboxId: s.GetSandboxId()}))
	wantCode(t, err, connect.CodeAlreadyExists)
	_, err = c.sessions.CreateSession(ctx, connect.NewRequest(&farstarv1.CreateSessionRequest{Name: "x"}))
	wantCode(t, err, connect.CodeInvalidArgument)

	// A second session of the same repository, on an existing sandbox.
	other := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "img"})
	two := c.create(t, &farstarv1.CreateSessionRequest{
		Name: "add-tests", SandboxId: other.Sandbox.GetId(), Tool: "t3code",
		Source: &farstarv1.SessionSource{Repo: "github.com/acme/app"}, AutoStopAfter: durationpb.New(0),
	})
	if two.CreatedSandbox != nil || two.Token == "" || two.Session.GetAutoStopAfter().AsDuration() != 0 {
		t.Errorf("session on an existing sandbox: %+v", two)
	}
	list, err := c.sessions.ListSessions(ctx, connect.NewRequest(&farstarv1.ListSessionsRequest{Repo: "github.com/acme/app"}))
	if err != nil || len(list.Msg.Sessions) != 2 {
		t.Fatalf("list by repo: %v %v", list, err)
	}
	list, _ = c.sessions.ListSessions(ctx, connect.NewRequest(&farstarv1.ListSessionsRequest{Tool: "t3code"}))
	if len(list.Msg.Sessions) != 1 || list.Msg.Sessions[0].GetName() != "add-tests" {
		t.Errorf("list by tool: %+v", list.Msg.Sessions)
	}

	// Other tenants see nothing.
	stranger := e.newTenant().sessionClients()
	_, err = stranger.sessions.GetSession(ctx, connect.NewRequest(&farstarv1.GetSessionRequest{Id: s.GetId()}))
	wantCode(t, err, connect.CodeNotFound)

	// tool_config is merged; an empty value removes a key.
	branch := "farstar/fix"
	up, err := c.sessions.UpdateSession(ctx, connect.NewRequest(&farstarv1.UpdateSessionRequest{
		Id: "fix-login", ToolConfig: map[string]string{"process": "", "version": "2.4.1"}, Branch: &branch,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg := up.Msg.Session.GetToolConfig(); len(cfg) != 2 || cfg["port"] != "4096" || cfg["version"] != "2.4.1" || up.Msg.Session.GetBranch() != branch {
		t.Errorf("update: %+v", up.Msg.Session)
	}

	// Stopping the sandbox directly shows on the session.
	if _, err := tn.sandboxes.StopSandbox(ctx, connect.NewRequest(&farstarv1.StopSandboxRequest{Id: s.GetSandboxId()})); err != nil {
		t.Fatal(err)
	}
	if got := c.get(t, "fix-login"); got.GetState() != farstarv1.SessionState_SESSION_STATE_STOPPED || got.GetStopReason() != stopByUser {
		t.Errorf("after stop: state %s reason %q", got.GetState(), got.GetStopReason())
	}
	starts := b.agentStarts()
	rs, err := c.sessions.ResumeSession(ctx, connect.NewRequest(&farstarv1.ResumeSessionRequest{Id: "fix-login"}))
	if err != nil {
		t.Fatal(err)
	}
	if !rs.Msg.Started || rs.Msg.Token == "" || rs.Msg.Session.GetState() != farstarv1.SessionState_SESSION_STATE_RUNNING || rs.Msg.Session.GetStopReason() != "" {
		t.Errorf("resume: %+v", rs.Msg)
	}
	if b.agentStarts() != starts+1 {
		t.Errorf("the agent was not started again on resume")
	}
	// The token works at once.
	rc := &agentapi.Client{RelayURL: e.relay.URL, Sandbox: s.GetSandboxId(), Token: rs.Msg.Token}
	if _, err := rc.Exec(ctx, agentapi.ExecRequest{Cmd: []string{"true"}}); err != nil {
		t.Errorf("exec after resume: %v", err)
	}
	again, err := c.sessions.ResumeSession(ctx, connect.NewRequest(&farstarv1.ResumeSessionRequest{Id: "fix-login"}))
	if err != nil || again.Msg.Started {
		t.Errorf("resume of a running session: %+v %v", again, err)
	}

	// End deletes the sandbox; the name is free again.
	end, err := c.sessions.EndSession(ctx, connect.NewRequest(&farstarv1.EndSessionRequest{Id: "fix-login"}))
	if err != nil {
		t.Fatal(err)
	}
	if end.Msg.Session.GetState() != farstarv1.SessionState_SESSION_STATE_ENDED || end.Msg.Session.GetEndedAt() == nil {
		t.Errorf("end: %+v", end.Msg.Session)
	}
	if got := tn.getSandbox(s.GetSandboxId()); got.GetState() != farstarv1.SandboxState_SANDBOX_STATE_DELETED {
		t.Errorf("sandbox after end: %s", got.GetState())
	}
	if _, err := c.sessions.EndSession(ctx, connect.NewRequest(&farstarv1.EndSessionRequest{Id: s.GetId()})); err != nil {
		t.Errorf("ending twice: %v", err)
	}
	_, err = c.sessions.ResumeSession(ctx, connect.NewRequest(&farstarv1.ResumeSessionRequest{Id: s.GetId()}))
	wantCode(t, err, connect.CodeFailedPrecondition)
	list, _ = c.sessions.ListSessions(ctx, connect.NewRequest(&farstarv1.ListSessionsRequest{}))
	if len(list.Msg.Sessions) != 1 {
		t.Errorf("ended sessions are listed by default: %d", len(list.Msg.Sessions))
	}
	list, _ = c.sessions.ListSessions(ctx, connect.NewRequest(&farstarv1.ListSessionsRequest{IncludeEnded: true}))
	if len(list.Msg.Sessions) != 2 {
		t.Errorf("include_ended: %d sessions", len(list.Msg.Sessions))
	}
	c.create(t, &farstarv1.CreateSessionRequest{Name: "fix-login", SandboxId: other.Sandbox.GetId()})

	// keep_sandbox leaves the sandbox alone.
	if _, err := c.sessions.EndSession(ctx, connect.NewRequest(&farstarv1.EndSessionRequest{Id: "add-tests", KeepSandbox: true})); err != nil {
		t.Fatal(err)
	}
	if got := tn.getSandbox(other.Sandbox.GetId()); got.GetState() != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
		t.Errorf("keep_sandbox: sandbox is %s", got.GetState())
	}

	// A sandbox deleted behind the session's back makes it LOST.
	if _, err := tn.sandboxes.DeleteSandbox(ctx, connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: other.Sandbox.GetId()})); err != nil {
		t.Fatal(err)
	}
	if got := c.get(t, "fix-login"); got.GetState() != farstarv1.SessionState_SESSION_STATE_LOST {
		t.Errorf("after the sandbox was deleted: %s", got.GetState())
	}
}

// The idle reconciler stops a session's sandbox only when the agent reports
// nothing going on for longer than auto_stop_after, and never one whose
// session did not ask or whose provider cannot stop.
func TestIdleStop(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	basic := newBackend(t)
	tn.connectAs(fakeBasicProvider, "basic", basic, 5)
	c := tn.sessionClients()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = e.s.Run(ctx) }()

	short := durationpb.New(time.Second)
	idle := c.create(t, &farstarv1.CreateSessionRequest{Name: "idle", Sandbox: &farstarv1.CreateSandboxRequest{Image: "img", Connections: []string{"main"}}, AutoStopAfter: short})
	held := c.create(t, &farstarv1.CreateSessionRequest{Name: "held", Sandbox: &farstarv1.CreateSandboxRequest{Image: "img", Connections: []string{"main"}}, AutoStopAfter: short})
	never := c.create(t, &farstarv1.CreateSessionRequest{Name: "never", Sandbox: &farstarv1.CreateSandboxRequest{Image: "img", Connections: []string{"main"}}, AutoStopAfter: durationpb.New(0)})
	plain := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "img", Connections: []string{"main"}})
	nostop := c.create(t, &farstarv1.CreateSessionRequest{Name: "nostop", Sandbox: &farstarv1.CreateSandboxRequest{Image: "img", Connections: []string{"basic"}}, AutoStopAfter: short})
	if nostop.Session.GetCanStop() {
		t.Error("a session on a provider without stop reports can_stop")
	}

	// A workload holds the second sandbox awake, the way a running agent
	// with nobody attached does.
	hc := &agentapi.Client{RelayURL: e.relay.URL, Sandbox: held.Session.GetSandboxId(), Token: held.Token}
	if err := hc.Hold(context.Background(), "agent-working", time.Minute); err != nil {
		t.Fatal(err)
	}

	eventually(t, "the idle session to be stopped", func() bool {
		return c.get(t, "idle").GetState() == farstarv1.SessionState_SESSION_STATE_STOPPED
	})
	got := c.get(t, "idle")
	if got.GetStopReason() != stopByIdle || got.GetActivity() == nil || got.GetActivity().GetBusy() {
		t.Errorf("idle session: reason %q activity %+v", got.GetStopReason(), got.GetActivity())
	}
	// Give the reconciler a few more rounds to get the others wrong.
	time.Sleep(1500 * time.Millisecond)
	h := c.get(t, "held")
	if h.GetState() != farstarv1.SessionState_SESSION_STATE_RUNNING {
		t.Errorf("a held session was stopped: %s", h.GetState())
	}
	if a := h.GetActivity(); a == nil || !a.GetBusy() || !slices.Contains(a.GetReasons(), "hold:agent-working") {
		t.Errorf("held session activity: %+v", a)
	}
	if s := c.get(t, "never"); s.GetState() != farstarv1.SessionState_SESSION_STATE_RUNNING || s.GetActivity() != nil {
		t.Errorf("a session without auto-stop was touched: %s %+v", s.GetState(), s.GetActivity())
	}
	if sb := tn.getSandbox(plain.Sandbox.GetId()); sb.GetState() != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
		t.Errorf("a sandbox without a session was stopped: %s", sb.GetState())
	}
	if s := c.get(t, "nostop"); s.GetState() != farstarv1.SessionState_SESSION_STATE_RUNNING || s.GetActivity() == nil || s.GetActivity().GetBusy() {
		t.Errorf("a session on a provider without stop: %s %+v (want running, idle)", s.GetState(), s.GetActivity())
	}
	_ = never

	// Releasing the hold lets it go idle and stop.
	if err := hc.Release(context.Background(), "agent-working"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the released session to be stopped", func() bool {
		return c.get(t, "held").GetState() == farstarv1.SessionState_SESSION_STATE_STOPPED
	})

	// Resuming starts it again, and the idle clock starts over with the
	// new agent.
	rs, err := c.sessions.ResumeSession(context.Background(), connect.NewRequest(&farstarv1.ResumeSessionRequest{Id: "idle"}))
	if err != nil || !rs.Msg.Started {
		t.Fatalf("resume: %+v %v", rs, err)
	}
	if s := c.get(t, "idle"); s.GetState() != farstarv1.SessionState_SESSION_STATE_RUNNING {
		t.Errorf("after resume: %s", s.GetState())
	}
	eventually(t, "the resumed session to stop again when idle", func() bool {
		return c.get(t, "idle").GetState() == farstarv1.SessionState_SESSION_STATE_STOPPED
	})
	_ = idle
}

func TestEnvironments(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	c := tn.sessionClients()
	ctx := context.Background()

	snap := func() *farstarv1.Snapshot {
		sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "img"})
		res, err := tn.sandboxes.CreateSnapshot(ctx, connect.NewRequest(&farstarv1.CreateSnapshotRequest{SandboxId: sb.Sandbox.GetId(), Name: "env-" + randomText(4)}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Snapshot
	}
	first := snap()
	put, err := c.envs.PutEnvironment(ctx, connect.NewRequest(&farstarv1.PutEnvironmentRequest{
		Name: "app", Repo: "github.com/acme/app", SnapshotId: first.GetId(), Recipe: "image = \"img\"\n", RecipePath: ".farstar/environment.toml",
		RecipeHash: "h1", Image: "img", Tools: map[string]string{"opencode": "2.4.1"}, Ports: []int32{4096},
		AutoStopAfter: durationpb.New(10 * time.Minute), Directory: "/w/app", BuildDuration: durationpb.New(42 * time.Second),
	}))
	if err != nil {
		t.Fatal(err)
	}
	env := put.Msg.Environment
	if env.GetConnectionId() == "" || env.GetProvider() != fakeProvider || env.GetBuildDuration().AsDuration() != 42*time.Second || env.GetTools()["opencode"] != "2.4.1" {
		t.Errorf("put: %+v", env)
	}
	// A snapshot that belongs to an environment cannot be deleted on its own.
	_, err = tn.sandboxes.DeleteSnapshot(ctx, connect.NewRequest(&farstarv1.DeleteSnapshotRequest{Id: first.GetId()}))
	wantCode(t, err, connect.CodeFailedPrecondition)

	// Rebuilding replaces the snapshot and deletes the old one.
	second := snap()
	put, err = c.envs.PutEnvironment(ctx, connect.NewRequest(&farstarv1.PutEnvironmentRequest{Name: "app", Repo: "github.com/acme/app", SnapshotId: second.GetId(), RecipeHash: "h2"}))
	if err != nil {
		t.Fatal(err)
	}
	if put.Msg.Environment.GetId() != env.GetId() || put.Msg.Environment.GetSnapshotId() != second.GetId() {
		t.Errorf("rebuild: %+v", put.Msg.Environment)
	}
	b.mu.Lock()
	oldGone := !b.snapshots["snap-"+first.GetSandboxId()+"-"+first.GetName()]
	b.mu.Unlock()
	if !oldGone {
		t.Error("the replaced snapshot was not deleted at the provider")
	}
	if n := e.count(`SELECT count(*) FROM snapshots WHERE id = $1`, first.GetId()); n != 0 {
		t.Error("the replaced snapshot row was kept")
	}

	list, err := c.envs.ListEnvironments(ctx, connect.NewRequest(&farstarv1.ListEnvironmentsRequest{Repo: "github.com/acme/app"}))
	if err != nil || len(list.Msg.Environments) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}
	if list, _ := c.envs.ListEnvironments(ctx, connect.NewRequest(&farstarv1.ListEnvironmentsRequest{Repo: "github.com/other"})); len(list.Msg.Environments) != 0 {
		t.Error("list by another repo is not empty")
	}
	_, err = e.newTenant().sessionClients().envs.GetEnvironment(ctx, connect.NewRequest(&farstarv1.GetEnvironmentRequest{Name: "app"}))
	wantCode(t, err, connect.CodeNotFound)
	_, err = c.envs.PutEnvironment(ctx, connect.NewRequest(&farstarv1.PutEnvironmentRequest{Name: "app2", SnapshotId: "snpmissing"}))
	wantCode(t, err, connect.CodeNotFound)

	// A sandbox restored from the environment's snapshot works as usual.
	from := tn.mustCreate(&farstarv1.CreateSandboxRequest{SnapshotId: second.GetId()})
	if from.Sandbox.GetState() != farstarv1.SandboxState_SANDBOX_STATE_RUNNING {
		t.Errorf("restore: %s", from.Sandbox.GetState())
	}

	if _, err := c.envs.DeleteEnvironment(ctx, connect.NewRequest(&farstarv1.DeleteEnvironmentRequest{Name: "app"})); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM snapshots WHERE id = $1`, second.GetId()); n != 0 {
		t.Error("deleting the environment kept its snapshot")
	}
	_, err = c.envs.GetEnvironment(ctx, connect.NewRequest(&farstarv1.GetEnvironmentRequest{Name: "app"}))
	wantCode(t, err, connect.CodeNotFound)
}

// An environment build with secrets leaves no real secret value in what is
// snapshotted: not in the files, not in the environment the snapshot
// carries, not in anything the provider was handed; and a sandbox restored
// from it without secrets does not inherit the build's proxy settings.
func TestEnvironmentSnapshotHoldsNoSecret(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	c := tn.sessionClients()
	ctx := context.Background()
	const realValue = "npm_real_secret_value_9f8e7d6c5b4a"
	put, err := tn.secrets.PutSecret(ctx, connect.NewRequest(&farstarv1.PutSecretRequest{
		Name: "npm", Value: realValue, Hosts: []string{"registry.npmjs.org"}, Env: "NPM_TOKEN",
	}))
	if err != nil {
		t.Fatal(err)
	}
	placeholder := put.Msg.GetSecret().GetPlaceholder()

	build := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "img", Secrets: []string{"npm"}, Labels: map[string]string{"farstar.app": "env-build"}})
	id := build.Sandbox.GetId()
	// What a setup step does with the secret: write it to a file.
	b.mu.Lock()
	sb := b.sandboxes[build.Sandbox.GetProviderSandboxId()]
	sb.files["/w/app/.npmrc"] = []byte("//registry.npmjs.org/:_authToken=" + sb.spec.Env["NPM_TOKEN"] + "\n")
	b.mu.Unlock()

	snap, err := tn.sandboxes.CreateSnapshot(ctx, connect.NewRequest(&farstarv1.CreateSnapshotRequest{SandboxId: id, Name: "env-app"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.envs.PutEnvironment(ctx, connect.NewRequest(&farstarv1.PutEnvironmentRequest{
		Name: "app", Repo: "github.com/acme/app", SnapshotId: snap.Msg.GetSnapshot().GetId(), Recipe: "secrets = [\"npm\"]\n",
	})); err != nil {
		t.Fatal(err)
	}

	b.mu.Lock()
	ref := "snap-" + build.Sandbox.GetProviderSandboxId() + "-env-app"
	files := b.snapshotFiles[ref]
	env := b.sandboxes[build.Sandbox.GetProviderSandboxId()].spec.Env
	b.mu.Unlock()
	if len(files) == 0 {
		t.Fatal("the snapshot captured nothing")
	}
	for p, raw := range files {
		if strings.Contains(string(raw), realValue) {
			t.Errorf("snapshot file %s holds the real secret value", p)
		}
	}
	if !strings.Contains(string(files["/w/app/.npmrc"]), placeholder) {
		t.Errorf(".npmrc in the snapshot = %q, want the placeholder", files["/w/app/.npmrc"])
	}
	for k, v := range env {
		if strings.Contains(v, realValue) {
			t.Errorf("the sandbox environment, which a docker snapshot carries, has the secret in %s", k)
		}
	}
	if b.sawString(realValue) {
		t.Error("the provider was handed the real secret value")
	}
	if n := e.count(`SELECT count(*) FROM environments WHERE recipe LIKE '%' || $1 || '%'`, realValue); n != 0 {
		t.Error("the environment record holds the secret")
	}

	// Restored without secrets: the build's proxy settings are cleared.
	restored := tn.mustCreate(&farstarv1.CreateSandboxRequest{SnapshotId: snap.Msg.GetSnapshot().GetId()})
	b.mu.Lock()
	renv := b.sandboxes[restored.Sandbox.GetProviderSandboxId()].spec.Env
	b.mu.Unlock()
	if v, ok := renv["HTTPS_PROXY"]; !ok || v != "" {
		t.Errorf("restored sandbox HTTPS_PROXY = %q (set %v), want explicitly empty", v, ok)
	}
	if v := renv["https_proxy"]; v != "" {
		t.Errorf("restored sandbox https_proxy = %q", v)
	}
}
