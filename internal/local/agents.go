package local

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// agentArches are the agent builds the control plane can upload.
var agentArches = []string{"amd64", "arm64"}

func agentName(arch string) string { return "farstar-agent-linux-" + arch }

// hasAgents reports whether dir holds at least one agent binary.
func hasAgents(dir string) bool {
	for _, a := range agentArches {
		if fileExists(filepath.Join(dir, agentName(a))) || fileExists(filepath.Join(dir, agentName(a)+".gz")) {
			return true
		}
	}
	return false
}

// AgentLookup says where to look for agent binaries. Its fields default to
// the running process: the executable, the working directory and the Go
// toolchain on PATH.
type AgentLookup struct {
	// Env is $FARSTAR_AGENT_DIR.
	Env string
	// Executable is the path of the running farstar binary.
	Executable string
	// Cwd is the working directory.
	Cwd string
	// StateDir is <state dir>/agents, where builds from source are written.
	StateDir string
	// Build builds the agents of a source checkout into dir. Nil uses the
	// Go toolchain.
	Build func(ctx context.Context, repo, dir string) error
}

// FindAgents returns a directory with farstar-agent-linux-amd64 and/or
// -arm64 (plain or .gz), looking in this order:
//
//  1. $FARSTAR_AGENT_DIR
//  2. next to the farstar executable, then ../share/farstar/agents (the
//     release tarball layout, see docs/releasing.md)
//  3. a source checkout of farstar.sh/farstar above the executable or the
//     working directory: the agents are built with the Go toolchain into
//     the state directory, so a fresh "go run ./cmd/farstar" works
//  4. the state directory, from an earlier build or a manual copy
//
// how describes the choice for logs.
func FindAgents(ctx context.Context, l AgentLookup) (dir, how string, err error) {
	if l.Env != "" {
		if hasAgents(l.Env) {
			return l.Env, "FARSTAR_AGENT_DIR", nil
		}
		return "", "", fmt.Errorf("FARSTAR_AGENT_DIR=%s holds no farstar-agent-linux-amd64 or -arm64", l.Env)
	}
	var looked []string
	if l.Executable != "" {
		exeDir := filepath.Dir(l.Executable)
		for _, d := range []string{exeDir, filepath.Join(exeDir, "..", "share", "farstar", "agents")} {
			d = filepath.Clean(d)
			looked = append(looked, d)
			if hasAgents(d) {
				return d, "next to the executable", nil
			}
		}
	}
	for _, start := range []string{filepath.Dir(l.Executable), l.Cwd} {
		if start == "" || start == "." {
			continue
		}
		repo := findRepo(start)
		if repo == "" {
			continue
		}
		build := l.Build
		if build == nil {
			build = goBuildAgents
		}
		if err := build(ctx, repo, l.StateDir); err != nil {
			return "", "", fmt.Errorf("build the agents from the source checkout %s: %w", repo, err)
		}
		return l.StateDir, "built from " + repo, nil
	}
	looked = append(looked, l.StateDir)
	if hasAgents(l.StateDir) {
		return l.StateDir, "state directory", nil
	}
	return "", "", fmt.Errorf("no farstar-agent binaries found (looked in %s). "+
		"Install a release with 'curl -fsSL https://farstar.sh/install | sh', "+
		"copy farstar-agent-linux-amd64 and farstar-agent-linux-arm64 next to the farstar binary or into %s, "+
		"set FARSTAR_AGENT_DIR, or run from a source checkout with Go installed",
		strings.Join(looked, ", "), l.StateDir)
}

// findRepo walks up from dir to a go.mod declaring farstar.sh/farstar.
func findRepo(dir string) string {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	for {
		if f, err := os.Open(filepath.Join(dir, "go.mod")); err == nil {
			sc := bufio.NewScanner(f)
			module := ""
			for sc.Scan() {
				if m, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "module "); ok {
					module = strings.TrimSpace(m)
					break
				}
			}
			f.Close()
			if module == "farstar.sh/farstar" && fileExists(filepath.Join(dir, "cmd", "farstar-agent")) {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// goBuildAgents cross-compiles the agent for every architecture. A binary is
// only replaced (and re-compressed) when its content changed, so repeated
// starts cost a cached go build and no more.
func goBuildAgents(ctx context.Context, repo, dir string) error {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return errors.New("the Go toolchain is not on PATH")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, arch := range agentArches {
		dst := filepath.Join(dir, agentName(arch))
		tmp := dst + ".build"
		cmd := exec.CommandContext(ctx, goBin, "build", "-trimpath", "-ldflags=-s -w", "-o", tmp, "./cmd/farstar-agent")
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			os.Remove(tmp)
			return fmt.Errorf("go build linux/%s: %v: %s", arch, err, strings.TrimSpace(stderr.String()))
		}
		same, err := sameContent(tmp, dst)
		if err != nil {
			return err
		}
		if same && fileExists(dst+".gz") {
			os.Remove(tmp)
			continue
		}
		if err := os.Rename(tmp, dst); err != nil {
			return err
		}
		if err := gzipFile(dst, dst+".gz"); err != nil {
			return err
		}
	}
	return nil
}

func sameContent(a, b string) (bool, error) {
	ha, err := fileSHA(a)
	if err != nil {
		return false, err
	}
	hb, err := fileSHA(b)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil && bytes.Equal(ha, hb), err
}

func fileSHA(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

func gzipFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	zw, err := gzip.NewWriterLevel(out, gzip.BestCompression)
	if err != nil {
		out.Close()
		return err
	}
	_, err = io.Copy(zw, in)
	if err := errors.Join(err, zw.Close(), out.Close()); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}
