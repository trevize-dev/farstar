package relay

import (
	"net/http/httptest"
	"testing"
)

func TestSameSandboxOrigin(t *testing.T) {
	cases := []struct {
		origin string
		want   bool
	}{
		{"http://3000-sbxabc123.preview.example.com", true},
		{"http://3000-sbxabc123.preview.example.com/", true},
		{"https://3000-sbxabc123.preview.example.com", false}, // other scheme
		{"http://3000-sbxother1.preview.example.com", false},  // other sandbox
		{"http://3000-sbxabc123.evil.example.com", false},     // other domain
		{"http://sbxabc123.preview.example.com", false},
		{"http://03000-sbxabc123.preview.example.com", false},
		{"http://0-sbxabc123.preview.example.com", false},
		{"http://3000-sbxabc123.preview.example.com:8443", false},
		{"null", false},
		{"", false},
	}
	for _, c := range cases {
		req := httptest.NewRequest("POST", "http://8080-sbxabc123.preview.example.com/api", nil)
		if c.origin != "" {
			req.Header.Set("Origin", c.origin)
		}
		if got := sameSandboxOrigin(req, "sbxabc123"); got != c.want {
			t.Errorf("origin %q: got %v, want %v", c.origin, got, c.want)
		}
	}
}
