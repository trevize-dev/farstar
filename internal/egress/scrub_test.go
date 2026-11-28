package egress

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// chunkReader returns its data in reads of the given sizes, then the rest.
type chunkReader struct {
	data  []byte
	sizes []int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}
	n := len(c.data)
	if len(c.sizes) > 0 {
		n = min(c.sizes[0], n)
		c.sizes = c.sizes[1:]
	}
	n = copy(p, c.data[:n])
	c.data = c.data[n:]
	return n, nil
}

func scrubAll(t *testing.T, r io.Reader, secrets []Secret) string {
	t.Helper()
	got, err := io.ReadAll(newScrubber(r, secrets))
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

// HIGH-SEC-4: one secret's value is a prefix or substring of another's.
// Neither order in the grant nor where a read ends may leak any part of the
// longer value.
func TestScrubPrefixAndSubstringSecrets(t *testing.T) {
	const (
		short   = "tok-abcdef12"                 // prefix of long
		long    = "tok-abcdef12-and-much-more-9" // starts with short
		inner   = "INNER-value-77"               // substring of outer
		outer   = "xx-INNER-value-77-yy-outer"   // contains inner
		phShort = "fst_ph_shortshortshortshortsh"
		phLong  = "fst_ph_longlonglonglonglonglo"
		phIn    = "fst_ph_innerinnerinnerinnerin"
		phOut   = "fst_ph_outeroouteroouterooute"
	)
	orders := map[string][]Secret{
		"short first": {{Placeholder: phShort, Value: short}, {Placeholder: phLong, Value: long}, {Placeholder: phIn, Value: inner}, {Placeholder: phOut, Value: outer}},
		"long first":  {{Placeholder: phOut, Value: outer}, {Placeholder: phLong, Value: long}, {Placeholder: phIn, Value: inner}, {Placeholder: phShort, Value: short}},
	}
	in := "a " + long + " b " + short + " c " + outer + " d " + inner + " e " + short + long
	for name, secrets := range orders {
		// Headers.
		got := scrubString(in, secrets)
		for _, leak := range []string{"and-much-more", "-yy-", "xx-", "tok-", "INNER-"} {
			if strings.Contains(got, leak) {
				t.Errorf("%s: header scrub leaked %q: %q", name, leak, got)
			}
		}
		want := "a " + phLong + " b " + phShort + " c " + phOut + " d " + phIn + " e " + phShort + phLong
		if got != want {
			t.Errorf("%s: header scrub\n got %q\nwant %q", name, got, want)
		}
		// Header names are matched without case.
		if n := scrubName("X-"+strings.ToUpper(long), secrets); strings.Contains(strings.ToLower(n), "much-more") {
			t.Errorf("%s: header name leaked: %q", name, n)
		}

		// Bodies, with a read boundary at every position.
		for split := 0; split <= len(in); split++ {
			got := scrubAll(t, &chunkReader{data: []byte(in), sizes: []int{split}}, secrets)
			if got != want {
				t.Fatalf("%s: split at %d\n got %q\nwant %q", name, split, got, want)
			}
		}
		for _, size := range []int{1, 2, 3, 7, 13} {
			sizes := make([]int, len(in))
			for i := range sizes {
				sizes[i] = size
			}
			if got := scrubAll(t, &chunkReader{data: []byte(in), sizes: sizes}, secrets); got != want {
				t.Fatalf("%s: reads of %d\n got %q\nwant %q", name, size, got, want)
			}
		}
	}
}

// The concrete failure of HIGH-SEC-4's second half: the shorter value is
// complete at the end of a read, the longer one continues in the next.
func TestScrubHoldsCompleteShortMatchAtChunkEnd(t *testing.T) {
	secrets := []Secret{{Placeholder: phSecret, Value: "key-12345678"}, {Placeholder: phRuled, Value: "key-12345678-tail-secret"}}
	r := &chunkReader{data: []byte("x key-12345678-tail-secret y"), sizes: []int{len("x key-12345678")}}
	got := scrubAll(t, r, secrets)
	if got != "x "+phRuled+" y" {
		t.Fatalf("got %q", got)
	}
}

// Overlapping values (one ends where the other begins) are replaced as one
// span, so neither value's remainder is left.
func TestScrubOverlappingValues(t *testing.T) {
	secrets := []Secret{{Placeholder: phSecret, Value: "AAAA-BBBB"}, {Placeholder: phRuled, Value: "BBBB-CCCC"}}
	got := scrubString("<AAAA-BBBB-CCCC>", secrets)
	if got != "<"+phSecret+phRuled+">" {
		t.Fatalf("got %q", got)
	}
	for split := 0; split <= 16; split++ {
		r := &chunkReader{data: []byte("<AAAA-BBBB-CCCC>"), sizes: []int{split}}
		if got := scrubAll(t, r, secrets); got != "<"+phSecret+phRuled+">" {
			t.Fatalf("split %d: %q", split, got)
		}
	}
}

func TestScrubRetiredValues(t *testing.T) {
	secrets := []Secret{{Placeholder: phSecret, Value: "new-value-123456", Retired: []string{"old-value-654321", "tiny"}}}
	in := "now new-value-123456 then old-value-654321 tiny"
	want := "now " + phSecret + " then " + phSecret + " tiny"
	if got := scrubString(in, secrets); got != want {
		t.Errorf("headers: %q", got)
	}
	if got := scrubAll(t, &chunkReader{data: []byte(in), sizes: []int{30}}, secrets); got != want {
		t.Errorf("body: %q", got)
	}
}

// A retired value is scrubbed but never sent: the placeholder is replaced
// with the current value only.
func TestRetiredValueIsNeverSwappedIn(t *testing.T) {
	g := &Grant{ID: "g", Secrets: []Secret{{Name: "K", Placeholder: phSecret, Value: "current-123456", Retired: []string{"previous-12345"}, Hosts: []string{hostAPI}, Version: "7"}}}
	h := http.Header{"Authorization": {"Bearer " + phSecret}}
	res := swapHeaders(h, hostAPI, g)
	if h.Get("Authorization") != "Bearer current-123456" {
		t.Fatalf("swapped %q", h.Get("Authorization"))
	}
	if len(res.Versions) != 1 || res.Versions[0] != "7" {
		t.Fatalf("versions = %v", res.Versions)
	}
}

func TestUnavailableSecretIsRefusedOthersWork(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	g := testGrant(t)
	g.CA = h.ca
	g.Secrets[0].Value = ""
	g.Secrets[0].Unavailable = "secret store vault-main could not be reached"
	g.Secrets[0].Retired = []string{"FAKE-older-value-555555"}
	if err := g.Validate(); err != nil {
		t.Fatal(err)
	}
	h.resolver.Set(sandboxID, g)
	c := h.client(h.egressToken())

	before := len(h.requests())
	resp, body := h.get(c, "https://"+hostAPI+"/x", http.Header{"Authorization": {"Bearer " + phSecret}})
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(ErrorHeader) != CodeSecretUnavailable {
		t.Fatalf("status %d code %q body %q", resp.StatusCode, resp.Header.Get(ErrorHeader), body)
	}
	if !strings.Contains(body, "vault-main could not be reached") || !strings.Contains(body, secretName) {
		t.Errorf("reason = %q", body)
	}
	if len(h.requests()) != before {
		t.Fatal("a request with an unavailable secret reached the upstream")
	}
	// The ruled secret on the same grant still works.
	resp, body = h.get(c, "https://"+hostAPI+"/x", http.Header{ruledHeader: {phRuled}})
	if resp.StatusCode != http.StatusOK || h.lastRequest().Header.Get(ruledHeader) != ruledValue {
		t.Fatalf("other secret: %d %q", resp.StatusCode, body)
	}

	for name, mutate := range map[string]func(s *Secret){
		"unavailable with value": func(s *Secret) { s.Value = "x" },
		"multi-line reason":      func(s *Secret) { s.Unavailable = "a\nb" },
		"too many retired":       func(s *Secret) { s.Retired = make([]string, MaxRetired+1) },
	} {
		bad := testGrant(t)
		bad.Secrets[0].Value, bad.Secrets[0].Unavailable = "", "down"
		mutate(&bad.Secrets[0])
		if bad.Validate() == nil {
			t.Errorf("%s: validated", name)
		}
	}
}
