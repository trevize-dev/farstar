package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidObjectID(t *testing.T) {
	sha1 := strings.Repeat("a1", 20)
	sha256 := strings.Repeat("b2", 32)
	for _, ok := range []string{sha1, sha256} {
		if !validObjectID(ok) {
			t.Errorf("validObjectID(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "HEAD", "--upload-pack=x", sha1 + "^{tree}", strings.ToUpper(sha1), sha1[:39], sha1 + "0", "main"} {
		if validObjectID(bad) {
			t.Errorf("validObjectID(%q) = true", bad)
		}
	}
}

func TestCleanAbsPath(t *testing.T) {
	for _, ok := range []string{"/", "/root", "/home/u/.local/share"} {
		if !cleanAbsPath(ok) {
			t.Errorf("cleanAbsPath(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "relative", "/a/../etc", "/a/./b", "//a", "/a/", "/a\nb", "/a\x1b[31m"} {
		if cleanAbsPath(bad) {
			t.Errorf("cleanAbsPath(%q) = true", bad)
		}
	}
}

func TestOpencodePasswordPattern(t *testing.T) {
	if !opencodePasswordPattern.MatchString(strings.Repeat("0f", 24)) {
		t.Error("a generated password was refused")
	}
	for _, bad := range []string{"x; rm -rf ~", strings.Repeat("0f", 24) + "\x1b[2J", "$(id)"} {
		if opencodePasswordPattern.MatchString(bad) {
			t.Errorf("password %q accepted", bad)
		}
	}
}

// TestFetchBundleChecksCommit fetches a bundle whose ref is not the commit
// the sandbox claimed: the branch must not be left pointing at it.
func TestFetchBundleChecksCommit(t *testing.T) {
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q", "-b", "main")
	mustGit(t, dir, "config", "user.name", "T")
	mustGit(t, dir, "config", "user.email", "t@example.com")
	mustGit(t, dir, "config", "commit.gpgsign", "false")
	writeFile(t, filepath.Join(dir, "a"), "1")
	mustGit(t, dir, "add", "a")
	mustGit(t, dir, "commit", "-q", "-m", "one")
	first := mustGit(t, dir, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(dir, "a"), "2")
	mustGit(t, dir, "commit", "-q", "-am", "two")
	second := mustGit(t, dir, "rev-parse", "HEAD")
	mustGit(t, dir, "update-ref", sandboxRefOut, second)
	bundle := filepath.Join(t.TempDir(), "out.bundle")
	mustGit(t, dir, "bundle", "create", "-q", bundle, sandboxRefOut)

	ctx := context.Background()
	repo, err := openLocalRepo(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.fetchBundle(ctx, bundle, "farstar/x", first); err == nil {
		t.Fatal("fetchBundle accepted a bundle with another commit")
	}
	if got := repo.branchCommit(ctx, "farstar/x"); got != "" {
		t.Fatalf("branch left at %s", got)
	}
	if _, err := repo.fetchBundle(ctx, bundle, "farstar/x", "--all"); err == nil {
		t.Fatal("fetchBundle accepted a non-ID")
	}
	name, err := repo.fetchBundle(ctx, bundle, "farstar/x", second)
	if err != nil || name != "farstar/x" {
		t.Fatalf("fetchBundle = %q, %v", name, err)
	}
	if repo.hasCommit(ctx, "HEAD") {
		t.Error("hasCommit accepted a revision expression")
	}
	_ = os.Remove(bundle)
}

// TestCollectScriptWithoutIdentityOrSigning runs collectScript in a checkout
// with no committer identity and commit signing switched on: it must still
// commit the uncommitted work.
func TestCollectScriptWithoutIdentityOrSigning(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	home := t.TempDir()
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "EMAIL=") {
			env = append(env, kv)
		}
	}
	env = append(env, "HOME="+home, "XDG_CONFIG_HOME="+home, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("git", "init", "-q")
	writeFile(t, filepath.Join(dir, "a"), "1")
	run("git", "add", "a")
	run("git", "-c", "user.name=Seed", "-c", "user.email=seed@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "seed")
	run("git", "update-ref", sandboxRefBase, "HEAD")
	run("git", "config", "commit.gpgsign", "true")
	run("git", "config", "gpg.program", "false") // signing would fail
	run("git", "config", "user.useConfigOnly", "true")
	writeFile(t, filepath.Join(dir, "a"), "2")

	out := run("sh", "-c", collectScript, "farstar", dir, "farstar: work", "Farstar Test", "test@example.com")
	kv := keyValueLines(out)
	if kv["committed"] != "1" || kv["count"] != "1" {
		t.Fatalf("collect output:\n%s", out)
	}
	if author := run("git", "log", "-1", "--format=%an <%ae>"); author != "Farstar Test <test@example.com>" {
		t.Errorf("author = %q", author)
	}
}

func TestResourceAndSinceFlagsRejectNaN(t *testing.T) {
	for _, cpu := range []float64{math.NaN(), math.Inf(1)} {
		r := resourceFlags{cpu: cpu}
		if _, err := r.proto(); err == nil {
			t.Errorf("--cpu %v accepted", cpu)
		}
	}
	if _, err := (&resourceFlags{memory: math.MaxInt32 + 1}).proto(); err == nil {
		t.Error("--memory beyond int32 accepted")
	}
	for _, s := range []string{"NaNd", "Infw", "-Infd", "+Infd"} {
		if _, err := parseSince(s); err == nil {
			t.Errorf("--since %q accepted", s)
		}
	}
}

func TestValidateAPIURL(t *testing.T) {
	for _, bad := range []string{"https://user:pw@api.example.com", "https://api.example.com/?k=1", "https://api.example.com/#x", "ftp://x"} {
		if validateAPIURL(bad) == nil {
			t.Errorf("validateAPIURL(%q) accepted it", bad)
		}
	}
	if err := validateAPIURL("http://127.0.0.1:7070"); err != nil {
		t.Errorf("local http refused: %v", err)
	}
	for raw, want := range map[string]bool{
		"http://api.example.com":           true,
		"https://api.example.com":          false,
		"http://127.0.0.1:7070":            false,
		"http://10.0.0.5":                  false,
		"http://localhost:7070":            false,
		"http://devbox":                    false,
		"http://host.docker.internal:7070": false,
	} {
		if got := plainHTTPRemote(raw); got != want {
			t.Errorf("plainHTTPRemote(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestValidPreviewHost(t *testing.T) {
	for _, ok := range []string{"preview.example.com", "localhost:8080", "Preview.Example.com"} {
		if !validPreviewHost(ok) {
			t.Errorf("validPreviewHost(%q) = false", ok)
		}
	}
	for _, bad := range []string{"evil.com/x", "a@evil.com", "evil.com?x", "evil.com#", "a..b", "x:99999", ""} {
		if validPreviewHost(bad) {
			t.Errorf("validPreviewHost(%q) = true", bad)
		}
	}
}

func TestWriteRedirectPage(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	link := `https://3000-abcdef.preview.example.com/?farstar_token=a"b<c>&d`
	page, err := writeRedirectPage(link)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(page)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("page mode = %v", info.Mode().Perm())
	}
	raw, _ := os.ReadFile(page)
	if strings.Contains(string(raw), "<c>") || strings.Contains(string(raw), `a"b`) {
		t.Errorf("link not escaped: %s", raw)
	}
}

func tarOf(t *testing.T, entries ...tar.Header) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range entries {
		h := h
		body := ""
		if h.Typeflag == tar.TypeReg {
			body = "x"
			h.Size = 1
		}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if body != "" {
			tw.Write([]byte(body))
		}
	}
	tw.Close()
	return &buf
}

func TestExtractTarRefusesEscapes(t *testing.T) {
	cases := map[string][]tar.Header{
		"dotdot":   {{Name: "../evil", Typeflag: tar.TypeReg}},
		"nested":   {{Name: "./a/../../evil", Typeflag: tar.TypeReg}},
		"absolute": {{Name: "/tmp/evil", Typeflag: tar.TypeReg}},
		// A link to outside, then a file written through it.
		"through link": {
			{Name: "./out", Typeflag: tar.TypeSymlink, Linkname: ".."},
			{Name: "./out/evil", Typeflag: tar.TypeReg},
		},
	}
	for name, entries := range cases {
		parent := t.TempDir()
		dest := filepath.Join(parent, "dest")
		_, err := extractTar(tarOf(t, entries...), dest)
		if _, serr := os.Stat(filepath.Join(parent, "evil")); serr == nil {
			t.Errorf("%s: a file was written outside the destination", name)
		}
		if name != "through link" && err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestExtractTarWritesTree(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "d")
	n, err := extractTar(tarOf(t,
		tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755},
		tar.Header{Name: "./sub/", Typeflag: tar.TypeDir, Mode: 0o755},
		tar.Header{Name: "./sub/f", Typeflag: tar.TypeReg, Mode: 0o4755},
		tar.Header{Name: "./l", Typeflag: tar.TypeSymlink, Linkname: "sub/f"},
	), dest)
	if err != nil || n != 1 {
		t.Fatalf("extractTar = %d, %v", n, err)
	}
	st, err := os.Stat(filepath.Join(dest, "sub", "f"))
	if err != nil || st.Mode()&os.ModeSetuid != 0 || st.Mode().Perm() != 0o755 {
		t.Fatalf("file mode = %v, %v", st, err)
	}
	if l, _ := os.Readlink(filepath.Join(dest, "l")); l != "sub/f" {
		t.Errorf("link = %q", l)
	}
}

// TestServeForwardEndsWithOpenConnections checks that a listener failure
// ends the forward even while a connection is open, and closes it.
func TestServeForwardEndsWithOpenConnections(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	remoteEnds := make(chan net.Conn, 1)
	done := make(chan error, 1)
	go func() {
		done <- serveForward(context.Background(), ln, func(context.Context) (io.ReadWriteCloser, error) {
			a, b := net.Pipe()
			remoteEnds <- b
			return a, nil
		}, nil)
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	remote := <-remoteEnds
	defer remote.Close()
	ln.Close() // a permanent accept error
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("serveForward hung on an open connection after the listener failed")
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Error("the forwarded connection was left open")
	}
}
