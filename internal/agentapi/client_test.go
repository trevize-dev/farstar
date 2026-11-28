package agentapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestExecStreamKeepsTheReason(t *testing.T) {
	events := map[string][]ExecEvent{
		"/v1/sandboxes/sb/agent/v1/exec": {
			{Type: EventStdout, Data: []byte("partial")},
			{Type: EventError, Message: "command timed out", Reason: ReasonTimeout},
		},
	}
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		enc := json.NewEncoder(w)
		for _, ev := range events[r.URL.Path] {
			_ = enc.Encode(ev)
		}
	}))
	defer srv.Close()

	// A relay URL with a trailing slash works like one without.
	for _, base := range []string{srv.URL, srv.URL + "/"} {
		c := &Client{RelayURL: base, Sandbox: "sb", Token: "t"}
		res, err := c.Exec(context.Background(), ExecRequest{Cmd: []string{"sleep", "9"}})
		var ee *ExecError
		if !errors.As(err, &ee) || ee.Reason != ReasonTimeout || !ee.TimedOut() {
			t.Fatalf("Exec error = %#v", err)
		}
		if string(res.Stdout) != "partial" {
			t.Errorf("stdout = %q", res.Stdout)
		}
	}
	for _, p := range paths {
		if p != "/v1/sandboxes/sb/agent/v1/exec" {
			t.Errorf("request went to %q", p)
		}
	}
}

func TestExecErrorTimedOut(t *testing.T) {
	for _, tc := range []struct {
		e    ExecError
		want bool
	}{
		{ExecError{Reason: ReasonTimeout}, true},
		{ExecError{Reason: ReasonStartFailed, Message: "command timed out"}, false},
		{ExecError{Message: "command timed out"}, true}, // an agent without reasons
		{ExecError{Message: "exec: no such file"}, false},
	} {
		if got := tc.e.TimedOut(); got != tc.want {
			t.Errorf("%+v.TimedOut() = %v", tc.e, got)
		}
	}
}

func TestURLsWithTrailingSlash(t *testing.T) {
	c := &Client{RelayURL: "https://relay.example.com/", Sandbox: "sb"}
	if got, want := c.DesktopStreamURL(), "https://relay.example.com/v1/sandboxes/sb/agent/v1/desktop/stream/"; got != want {
		t.Errorf("DesktopStreamURL() = %q, want %q", got, want)
	}
	if got, want := DesktopViewerLink("https://relay.example.com//", "sb", "a b"), "https://relay.example.com/v1/sandboxes/sb/agent/v1/desktop/stream/?token=a+b"; got != want {
		t.Errorf("DesktopViewerLink() = %q, want %q", got, want)
	}
}
