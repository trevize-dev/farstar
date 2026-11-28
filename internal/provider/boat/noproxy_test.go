package boat

import "testing"

func TestWithPlatformNoProxy(t *testing.T) {
	plain := map[string]string{"A": "1"}
	if got := withPlatformNoProxy(plain); got["NO_PROXY"] != "" || got["no_proxy"] != "" {
		t.Fatalf("no proxy in env, but NO_PROXY was set: %v", got)
	}

	env := map[string]string{"HTTPS_PROXY": "https://proxy.example", "NO_PROXY": "localhost,relay.example"}
	got := withPlatformNoProxy(env)
	if want := "localhost,relay.example,.io.cloud.ovh.net"; got["NO_PROXY"] != want {
		t.Errorf("NO_PROXY = %q, want %q", got["NO_PROXY"], want)
	}
	if want := ".io.cloud.ovh.net"; got["no_proxy"] != want {
		t.Errorf("no_proxy = %q, want %q", got["no_proxy"], want)
	}
	if env["NO_PROXY"] != "localhost,relay.example" {
		t.Errorf("the caller's map was changed: %v", env)
	}
	if again := withPlatformNoProxy(got); again["NO_PROXY"] != got["NO_PROXY"] {
		t.Errorf("added twice: %q", again["NO_PROXY"])
	}
}
