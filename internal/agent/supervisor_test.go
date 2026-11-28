package agent

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"farstar.sh/farstar/internal/agentapi"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func init() {
	// Keep restart tests fast.
	restartMin, restartMax, adoptPoll = 20*time.Millisecond, 100*time.Millisecond, 20*time.Millisecond
}

func newTestSupervisor(t *testing.T, dir string) *supervisor {
	t.Helper()
	s, err := newSupervisor(dir, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// waitFor polls cond for up to five seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func alive(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

func TestSupervisorLifecycle(t *testing.T) {
	s := newTestSupervisor(t, t.TempDir())
	t.Cleanup(func() {
		for _, p := range s.list() {
			s.remove(p.Name)
		}
	})
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, err := s.start("web", agentapi.ProcessSpec{
		Cmd: []string{"sh", "-c", `echo "started in $PWD with $GREETING"; exec sleep 60`},
		Cwd: dir, Env: map[string]string{"GREETING": "hello"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if st.State != agentapi.ProcessRunning || st.PID == 0 || st.Restart != agentapi.RestartAlways {
		t.Fatalf("status = %+v", st)
	}
	if !slices.Equal(st.EnvKeys, []string{"GREETING"}) {
		t.Errorf("env keys = %v; values must not be returned", st.EnvKeys)
	}
	waitFor(t, "log output", func() bool {
		out, _ := tailFile(st.Log, 10)
		return strings.Contains(string(out), "started in "+dir+" with hello")
	})

	// The same spec again is a no-op: same process.
	again, err := s.start("web", agentapi.ProcessSpec{
		Cmd: []string{"sh", "-c", `echo "started in $PWD with $GREETING"; exec sleep 60`},
		Cwd: dir, Env: map[string]string{"GREETING": "hello"},
	})
	if err != nil || again.PID != st.PID {
		t.Fatalf("start with the same spec: pid %d, want %d (err %v)", again.PID, st.PID, err)
	}

	// Restart gives a new process; the old one is gone.
	re, found, err := s.restart("web")
	if err != nil || !found || re.PID == st.PID || re.State != agentapi.ProcessRunning {
		t.Fatalf("restart: %+v found=%v err=%v", re, found, err)
	}
	waitFor(t, "old process to exit", func() bool { return !alive(st.PID) })

	// A crash is restarted.
	_ = syscall.Kill(re.PID, syscall.SIGKILL)
	waitFor(t, "restart after crash", func() bool {
		cur, _ := s.get("web")
		return cur.State == agentapi.ProcessRunning && cur.PID != re.PID && cur.Restarts == 1
	})

	cur, _ := s.get("web")
	if !s.remove("web") {
		t.Fatal("remove: not found")
	}
	if alive(cur.PID) {
		t.Error("the process survived remove")
	}
	if _, ok := s.get("web"); ok {
		t.Error("the process is still listed after remove")
	}
}

func TestSupervisorRestartPolicies(t *testing.T) {
	s := newTestSupervisor(t, t.TempDir())
	t.Cleanup(func() {
		for _, p := range s.list() {
			s.remove(p.Name)
		}
	})
	if _, err := s.start("once", agentapi.ProcessSpec{Cmd: []string{"sh", "-c", "exit 3"}, Restart: agentapi.RestartNever}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "never: exited", func() bool {
		st, _ := s.get("once")
		return st.State == agentapi.ProcessExited && st.ExitCode != nil && *st.ExitCode == 3 && st.Restarts == 0
	})

	if _, err := s.start("ok", agentapi.ProcessSpec{Cmd: []string{"true"}, Restart: agentapi.RestartOnFailure}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "on-failure: a clean exit stays exited", func() bool {
		st, _ := s.get("ok")
		return st.State == agentapi.ProcessExited && st.Restarts == 0
	})

	if _, err := s.start("flaky", agentapi.ProcessSpec{Cmd: []string{"sh", "-c", "exit 1"}, Restart: agentapi.RestartOnFailure}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "on-failure: restarted", func() bool {
		st, _ := s.get("flaky")
		return st.Restarts >= 2
	})

	st, err := s.start("missing", agentapi.ProcessSpec{Cmd: []string{"/does/not/exist"}})
	if err != nil {
		t.Fatal(err)
	}
	if st.State != agentapi.ProcessFailed || st.Error == "" {
		t.Errorf("a program that does not exist: %+v", st)
	}
}

// An agent that is replaced (token renewal by restart) or started again after
// the sandbox was stopped takes over: it adopts what still runs and starts
// what does not.
func TestSupervisorSurvivesAgentRestart(t *testing.T) {
	state := t.TempDir()
	first := newTestSupervisor(t, state)
	st, err := first.start("server", agentapi.ProcessSpec{Cmd: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	stopped, err := first.start("oneshot", agentapi.ProcessSpec{Cmd: []string{"true"}, Restart: agentapi.RestartNever})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "oneshot to exit", func() bool {
		cur, _ := first.get("oneshot")
		return cur.State == agentapi.ProcessExited
	})
	_ = stopped
	// The agent exits: a persisted process keeps running.
	first.shutdown()
	if !alive(st.PID) {
		t.Fatal("the process ended with the agent")
	}

	second := newTestSupervisor(t, state)
	second.load()
	t.Cleanup(func() {
		for _, p := range second.list() {
			second.remove(p.Name)
		}
	})
	got, ok := second.get("server")
	if !ok || got.PID != st.PID || got.State != agentapi.ProcessRunning {
		t.Fatalf("after load: %+v ok=%v, want the running pid %d adopted", got, ok, st.PID)
	}
	if one, _ := second.get("oneshot"); one.State != agentapi.ProcessExited {
		t.Errorf("a process that ended for good was started again: %+v", one)
	}
	// The adopted process dies: it is restarted under the new agent.
	_ = syscall.Kill(st.PID, syscall.SIGKILL)
	waitFor(t, "adopted process to be restarted", func() bool {
		cur, _ := second.get("server")
		return cur.State == agentapi.ProcessRunning && cur.PID != st.PID && cur.PID != 0
	})

	// After a sandbox stop nothing runs any more; the record remains.
	cur, _ := second.get("server")
	rec := processRecord{Spec: agentapi.ProcessSpec{Cmd: []string{"sleep", "60"}, Restart: agentapi.RestartAlways}, PID: 999999}
	raw, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(state, "processes", "after-stop.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	third := newTestSupervisor(t, state)
	third.load()
	t.Cleanup(func() { third.remove("after-stop") })
	waitFor(t, "a dead process to be started again", func() bool {
		st, ok := third.get("after-stop")
		return ok && st.State == agentapi.ProcessRunning && st.PID != 999999 && alive(st.PID)
	})
	// "server" runs under second; third adopted it as well. Only one of
	// them may own it in real life; stop it through second.
	_ = cur
	third.mu.Lock()
	delete(third.procs, "server")
	third.mu.Unlock()
}

func TestSupervisorValidation(t *testing.T) {
	for _, spec := range []agentapi.ProcessSpec{
		{},
		{Cmd: []string{"x"}, Restart: "sometimes"},
		{Cmd: []string{"x"}, Cwd: "relative"},
		{Cmd: []string{"x"}, Env: map[string]string{"A=B": "c"}},
		{Cmd: []string{"x"}, Activity: &agentapi.ProcessActivity{Kind: "guess", URL: "http://x"}},
		{Cmd: []string{"x"}, Activity: &agentapi.ProcessActivity{Kind: agentapi.ProbeHTTP, URL: "ftp://x"}},
	} {
		if validateSpec(&spec) == nil {
			t.Errorf("spec %+v was accepted", spec)
		}
	}
}

func TestActivity(t *testing.T) {
	holds := t.TempDir()
	act := newActivity(holds)
	clock := time.Now()
	act.now = func() time.Time { return clock }
	act.lastActive = clock

	if a := act.snapshot(); a.Busy || len(a.Reasons) != 0 {
		t.Fatalf("a fresh agent is busy: %+v", a)
	}
	clock = clock.Add(90 * time.Second)
	if a := act.snapshot(); a.IdleSeconds != 90 {
		t.Errorf("idle seconds = %d, want 90", a.IdleSeconds)
	}

	act.begin("exec")
	act.begin("port-forward")
	if a := act.snapshot(); !a.Busy || !slices.Equal(a.Reasons, []string{"exec", "port-forward"}) || a.IdleSeconds != 0 {
		t.Errorf("in flight: %+v", a)
	}
	act.end("exec")
	act.end("port-forward")
	clock = clock.Add(10 * time.Second)
	if a := act.snapshot(); a.Busy || a.IdleSeconds != 10 {
		t.Errorf("after the requests ended: %+v, want idle for 10s", a)
	}

	act.hold("build", time.Minute)
	if a := act.snapshot(); !slices.Equal(a.Reasons, []string{"hold:build"}) {
		t.Errorf("hold: %+v", a)
	}
	clock = clock.Add(2 * time.Minute)
	if a := act.snapshot(); a.Busy {
		t.Errorf("an expired hold still holds: %+v", a)
	}

	// A workload inside the sandbox writes a hold file with an expiry.
	until := clock.Add(time.Minute).Unix()
	if err := os.WriteFile(filepath.Join(holds, "tests"), []byte(strconv.FormatInt(until, 10)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if a := act.snapshot(); !slices.Equal(a.Reasons, []string{"hold:tests"}) {
		t.Errorf("hold file: %+v", a)
	}
	clock = clock.Add(2 * time.Minute)
	if a := act.snapshot(); a.Busy {
		t.Errorf("an expired hold file still holds: %+v", a)
	}
	if _, err := os.Stat(filepath.Join(holds, "tests")); !os.IsNotExist(err) {
		t.Error("the expired hold file was not removed")
	}
}

// probeServer answers like opencode's GET /api/session/active, or like a
// generic {"busy": ...} probe.
func probeServer(t *testing.T, busy *bool, fail *bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if *fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if u, p, _ := r.BasicAuth(); u != "opencode" || p != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/session/active":
			if *busy {
				_, _ = w.Write([]byte(`{"data":{"ses_1":{"type":"running"}}}`))
			} else {
				_, _ = w.Write([]byte(`{"data":{}}`))
			}
		default:
			_ = json.NewEncoder(w).Encode(map[string]bool{"busy": *busy})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestProcessActivityProbes(t *testing.T) {
	busy, fail := false, false
	srv := probeServer(t, &busy, &fail)
	s := newTestSupervisor(t, t.TempDir())
	t.Cleanup(func() {
		for _, p := range s.list() {
			s.remove(p.Name)
		}
	})
	start := func(name string, spec agentapi.ProcessSpec) {
		t.Helper()
		if _, err := s.start(name, spec); err != nil {
			t.Fatal(err)
		}
	}
	start("oc", agentapi.ProcessSpec{Cmd: []string{"sleep", "60"}, Activity: &agentapi.ProcessActivity{Kind: agentapi.ProbeOpencode, URL: srv.URL, Username: "opencode", Password: "secret"}})
	start("plain", agentapi.ProcessSpec{Cmd: []string{"sleep", "60"}})
	if got := s.busy(); len(got) != 0 {
		t.Errorf("idle opencode: busy = %v", got)
	}
	busy = true
	s.mu.Lock()
	s.procs["oc"].probedAt = time.Time{} // drop the cache
	s.mu.Unlock()
	if got := s.busy(); !slices.Equal(got, []string{"oc"}) {
		t.Errorf("running opencode session: busy = %v, want [oc]", got)
	}

	// A probe that fails falls back to CPU time; where that cannot be read
	// (no /proc) or on the first sample, the process counts as busy.
	busy, fail = false, true
	s.mu.Lock()
	s.procs["oc"].probedAt = time.Time{}
	s.procs["oc"].cpuSample = false
	s.mu.Unlock()
	if got := s.busy(); !slices.Equal(got, []string{"oc"}) {
		t.Errorf("failing probe, first CPU sample: busy = %v, want [oc]", got)
	}
	if _, err := os.Stat("/proc/self/stat"); err == nil {
		// sleep uses no CPU: the second sample is idle.
		time.Sleep(200 * time.Millisecond)
		s.mu.Lock()
		s.procs["oc"].probedAt = time.Time{}
		s.mu.Unlock()
		if got := s.busy(); len(got) != 0 {
			t.Errorf("failing probe, idle CPU: busy = %v", got)
		}
	}

	start("awake", agentapi.ProcessSpec{Cmd: []string{"sleep", "60"}, KeepAwake: true})
	if got := s.busy(); !slices.Contains(got, "awake") {
		t.Errorf("keep_awake: busy = %v", got)
	}
}

func TestActivityThroughHandler(t *testing.T) {
	h := NewHandler("test")
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	get := func() agentapi.Activity {
		resp, err := http.Get(srv.URL + "/v1/activity")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var a agentapi.Activity
		if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	if a := get(); a.Busy {
		t.Fatalf("idle agent reports busy: %+v", a)
	}

	// A command in flight makes the sandbox busy.
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := http.Post(srv.URL+"/v1/exec", "application/json", strings.NewReader(`{"cmd":["sleep","1"]}`))
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	waitFor(t, "exec to count", func() bool { return slices.Contains(get().Reasons, "exec") })
	<-done
	if a := get(); a.Busy {
		t.Errorf("after the command: %+v", a)
	}

	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/v1/activity/holds/deploy", strings.NewReader(`{"ttl_seconds":60}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("hold: %v %v", resp, err)
	}
	if a := get(); !slices.Equal(a.Reasons, []string{"hold:deploy"}) {
		t.Errorf("hold: %+v", a)
	}
	req, _ = http.NewRequest(http.MethodDelete, srv.URL+"/v1/activity/holds/deploy", nil)
	if resp, err = http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("release: %v %v", resp, err)
	}
	if a := get(); a.Busy {
		t.Errorf("after release: %+v", a)
	}
}
