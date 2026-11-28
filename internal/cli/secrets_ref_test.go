package cli

import "testing"

func TestParseRef(t *testing.T) {
	r, err := parseRef("vault:ci/github#token@3")
	if err != nil || r.Store != "vault" || r.Path != "ci/github" || r.Key != "token" || r.Version != 3 {
		t.Fatalf("%v %v", r, err)
	}
	if r, err := parseRef("v:a#k"); err != nil || r.Version != 0 {
		t.Fatalf("%v %v", r, err)
	}
	for _, bad := range []string{"", "vault", "vault:path", ":p#k", "v:#k", "v:p#", "v:p#k@0", "v:p#k@x"} {
		if _, err := parseRef(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
