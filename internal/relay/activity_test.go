package relay_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/token"
)

// The control plane asks for activity with a token that carries no scope;
// supervised processes and holds are commands and need exec.
func TestActivityAndProcessesThroughTheRelay(t *testing.T) {
	e := start(t)
	ctx := context.Background()

	noScope := e.client()
	a, err := noScope.Activity(ctx)
	if err != nil {
		t.Fatalf("activity with a scope-less token: %v", err)
	}
	if a.Busy {
		t.Errorf("idle sandbox reports busy: %+v", a)
	}
	if _, err := noScope.Processes(ctx); statusCode(err) != http.StatusForbidden {
		t.Errorf("processes without exec: err = %v, want 403", err)
	}
	if err := e.client(token.ScopeFiles).Hold(ctx, "x", time.Minute); statusCode(err) != http.StatusForbidden {
		t.Errorf("hold without exec: err = %v, want 403", err)
	}

	c := e.client(token.ScopeExec, token.ScopePorts)
	st, err := c.StartProcess(ctx, "echo", agentapi.ProcessSpec{Cmd: []string{"sh", "-c", "echo up; exec sleep 30"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.StopProcess(context.Background(), "echo") })
	if st.State != agentapi.ProcessRunning {
		t.Fatalf("status = %+v", st)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		logs, err := c.ProcessLogs(ctx, "echo", 5)
		if err == nil && strings.Contains(string(logs), "up") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("logs: %q %v", logs, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	list, err := c.Processes(ctx)
	if err != nil || len(list) != 1 || list[0].Name != "echo" {
		t.Errorf("list = %+v, %v", list, err)
	}
	// A supervised process without a probe or keep_awake does not keep the
	// sandbox awake: a server waiting for requests is not work.
	if a, _ := noScope.Activity(ctx); a.Busy {
		t.Errorf("an idle supervised process counts as busy: %+v", a)
	}

	// A port forward in flight counts: here a preview request that the
	// service in the sandbox answers slowly.
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { <-release }))
	t.Cleanup(slow.Close)
	port := slow.Listener.Addr().(*net.TCPAddr).Port
	req, _ := http.NewRequest(http.MethodGet, e.relay.URL+"/", nil)
	req.Host = strconv.Itoa(port) + "-" + sandbox + "." + previewDomain
	req.Header.Set("Authorization", "Bearer "+e.token(sandbox, time.Hour, token.ScopePorts))
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	for a, _ := noScope.Activity(ctx); !slices.Contains(a.Reasons, "port-forward"); a, _ = noScope.Activity(ctx) {
		if time.Now().After(deadline.Add(5 * time.Second)) {
			t.Fatalf("a port forward in flight does not count: %+v", a)
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(release)
	<-answered
	if err := c.Hold(ctx, "deploy", time.Minute); err != nil {
		t.Fatal(err)
	}
	if a, _ := noScope.Activity(ctx); !slices.Contains(a.Reasons, "hold:deploy") {
		t.Errorf("hold: %+v", a)
	}
	if err := c.Release(ctx, "deploy"); err != nil {
		t.Fatal(err)
	}
	if err := c.StopProcess(ctx, "echo"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Process(ctx, "echo"); statusCode(err) != http.StatusNotFound {
		t.Errorf("after stop: err = %v, want 404", err)
	}
}
