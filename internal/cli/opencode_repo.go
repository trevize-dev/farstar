package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// This file moves a git working tree into a sandbox and the work done there
// back out, without the repository being pushed anywhere. Both directions
// are a git bundle sent over the sandbox files API.
//
// Going in, the bundle holds the commit HEAD points at and, unless only
// committed state was asked for, one extra commit that records the working
// tree: everything "git add -A" would stage, so tracked changes and untracked
// files, and never an ignored file. That commit is built with a private index
// file, so the user's index, working tree and branches are not touched. The
// sandbox checks out HEAD and lays the extra commit's files on top as
// uncommitted changes.
//
// Coming back, the sandbox bundles the commits it has that the upload did not
// contain, and they are fetched into a new local branch.

// Refs the sandbox checkout keeps so that a later run can tell what is new.
const (
	// sandboxRefBase is the commit that was uploaded.
	sandboxRefBase = "refs/farstar/base"
	// sandboxRefWIP is the commit holding the uploaded uncommitted changes.
	sandboxRefWIP = "refs/farstar/wip"
	// sandboxRefOut is the commit most recently brought back.
	sandboxRefOut = "refs/farstar/out"
)

// localRepo is the git repository a command was started in.
type localRepo struct {
	// root is the top of the working tree, absolute with symlinks resolved.
	root string
	// cwd is the directory the command was started in, inside root.
	cwd string
	// head is the full ID of the commit HEAD points at.
	head string
	// branch is the checked-out branch, empty when HEAD is detached.
	branch string
	// name and email identify the committer. They are never empty.
	name  string
	email string
}

// git runs git in the repository and returns its trimmed standard output.
func (r *localRepo) git(ctx context.Context, env []string, args ...string) (string, error) {
	return runGit(ctx, r.root, env, args...)
}

func runGit(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", args[0], msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// openLocalRepo describes the git repository that contains dir.
func openLocalRepo(ctx context.Context, dir string) (*localRepo, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return nil, failf("failed_precondition", "git is not installed on this machine")
	}
	cwd, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	root, err := runGit(ctx, cwd, nil, "rev-parse", "--show-toplevel")
	if err != nil || root == "" {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &cliError{
			code: "failed_precondition",
			msg:  "this command must be run inside a git repository",
			hint: "change to your project directory, or run 'git init' and commit first",
			exit: exitError,
		}
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	r := &localRepo{root: root, cwd: cwd, name: "Farstar", email: "farstar@localhost"}
	if r.head, err = r.git(ctx, nil, "rev-parse", "-q", "--verify", "HEAD^{commit}"); err != nil || r.head == "" {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &cliError{
			code: "failed_precondition",
			msg:  "the repository has no commits yet, so there is nothing to send",
			hint: "make a first commit, then run the command again",
			exit: exitError,
		}
	}
	// Exits 1 without output when HEAD is detached.
	r.branch, _ = r.git(ctx, nil, "symbolic-ref", "-q", "--short", "HEAD")
	if v, _ := r.git(ctx, nil, "config", "user.name"); v != "" {
		r.name = v
	}
	if v, _ := r.git(ctx, nil, "config", "user.email"); v != "" {
		r.email = v
	}
	return r, nil
}

// branchLabel names the checked-out branch, or the commit when HEAD is
// detached.
func (r *localRepo) branchLabel() string {
	if r.branch != "" {
		return r.branch
	}
	return "detached-" + r.head[:7]
}

// identityEnv makes git commands that create commits work on a machine with
// no configured identity.
func (r *localRepo) identityEnv() []string {
	return []string{
		"GIT_AUTHOR_NAME=" + r.name, "GIT_AUTHOR_EMAIL=" + r.email,
		"GIT_COMMITTER_NAME=" + r.name, "GIT_COMMITTER_EMAIL=" + r.email,
	}
}

// repoSnapshot is the state of a repository prepared for upload.
type repoSnapshot struct {
	// base is the commit HEAD points at.
	base string
	// wip is a commit on top of base holding the uncommitted and untracked
	// changes, empty when there are none or only committed state is sent.
	wip string
	// changes lists the files in wip as "git diff --name-status" lines.
	changes []string
	// refs are the temporary refs that name base and wip for the bundle.
	refs []string
	// refPrefix is the namespace of refs, with a trailing slash.
	refPrefix string
}

// snapshot records what to send and returns a function that removes the
// temporary refs again. With clean set, uncommitted changes are left out.
//
// The user's index and working tree are only read. The snapshot adds objects
// and, until release is called, two refs under refs/farstar/tmp/.
func (r *localRepo) snapshot(ctx context.Context, clean bool) (snap *repoSnapshot, release func(), err error) {
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, nil, err
	}
	snap = &repoSnapshot{base: r.head, refPrefix: "refs/farstar/tmp/" + hex.EncodeToString(nonce[:]) + "/"}
	release = func() {
		// The caller's context may already be cancelled; the refs go anyway.
		for _, ref := range snap.refs {
			_, _ = r.git(context.WithoutCancel(ctx), nil, "update-ref", "-d", ref)
		}
	}
	defer func() {
		if err != nil {
			release()
		}
	}()

	if !clean {
		if snap.wip, snap.changes, err = r.workingTreeCommit(ctx); err != nil {
			return nil, nil, err
		}
	}
	for name, commit := range map[string]string{"base": snap.base, "wip": snap.wip} {
		if commit == "" {
			continue
		}
		ref := snap.refPrefix + name
		if _, err = r.git(ctx, nil, "update-ref", ref, commit); err != nil {
			return nil, nil, err
		}
		snap.refs = append(snap.refs, ref)
	}
	return snap, release, nil
}

// workingTreeCommit builds a commit of the working tree as "git add -A" sees
// it, using a private index. It returns an empty ID when the working tree
// matches HEAD.
func (r *localRepo) workingTreeCommit(ctx context.Context) (commit string, changes []string, err error) {
	tmp, err := os.MkdirTemp("", "farstar-index-*")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(tmp)
	index := filepath.Join(tmp, "index")
	env := append([]string{"GIT_INDEX_FILE=" + index}, r.identityEnv()...)

	// Starting from a copy of the real index keeps its file-stat cache, so
	// only files that changed are read again.
	seeded := false
	if p, err := r.git(ctx, nil, "rev-parse", "--git-path", "index"); err == nil && p != "" {
		if !filepath.IsAbs(p) {
			p = filepath.Join(r.root, p)
		}
		if raw, err := os.ReadFile(p); err == nil {
			seeded = os.WriteFile(index, raw, 0o600) == nil
		}
	}
	if !seeded {
		if _, err := r.git(ctx, env, "read-tree", r.head); err != nil {
			return "", nil, err
		}
	}
	if _, err := r.git(ctx, env, "add", "-A"); err != nil {
		return "", nil, err
	}
	tree, err := r.git(ctx, env, "write-tree")
	if err != nil {
		return "", nil, err
	}
	headTree, err := r.git(ctx, nil, "rev-parse", r.head+"^{tree}")
	if err != nil {
		return "", nil, err
	}
	if tree == headTree {
		return "", nil, nil
	}
	commit, err = r.git(ctx, env, "commit-tree", tree, "-p", r.head, "-m", "farstar: uncommitted changes")
	if err != nil {
		return "", nil, err
	}
	out, err := r.git(ctx, nil, "diff", "--name-status", "--no-renames", r.head, commit)
	if err != nil {
		return "", nil, err
	}
	if out != "" {
		changes = strings.Split(out, "\n")
	}
	return commit, changes, nil
}

// writeBundle streams a bundle of the snapshot to w.
func (r *localRepo) writeBundle(ctx context.Context, snap *repoSnapshot, w io.Writer) error {
	return r.writeBundleSince(ctx, snap, w, "")
}

// writeBundleSince is writeBundle without the history of since, which the
// receiving repository already has. since may be empty.
func (r *localRepo) writeBundleSince(ctx context.Context, snap *repoSnapshot, w io.Writer, since string) error {
	args := append([]string{"bundle", "create", "-"}, snap.refs...)
	if since != "" {
		args = append(args, "^"+since)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = r.root
	var stderr bytes.Buffer
	cmd.Stdout = w
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("git bundle: %s", lastLines(stderr.String(), 3))
	}
	return nil
}

// objectIDPattern is a full SHA-1 or SHA-256 object name. Commit IDs read
// from the sandbox are untrusted: anything else could be an option or a
// revision expression to the local git.
var objectIDPattern = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// validObjectID reports whether id is a full object name.
func validObjectID(id string) bool { return objectIDPattern.MatchString(id) }

// hasCommit reports whether the repository holds a commit.
func (r *localRepo) hasCommit(ctx context.Context, id string) bool {
	if !validObjectID(id) {
		return false
	}
	_, err := r.git(ctx, nil, "cat-file", "-e", id+"^{commit}")
	return err == nil
}

// branchCommit returns the commit a local branch points at, or "".
func (r *localRepo) branchCommit(ctx context.Context, branch string) string {
	id, _ := r.git(ctx, nil, "rev-parse", "-q", "--verify", "refs/heads/"+branch+"^{commit}")
	return id
}

// onFarstarBranch reports whether a commit is already on one of the local
// branches that hold sandbox work.
func (r *localRepo) onFarstarBranch(ctx context.Context, id string) bool {
	if !r.hasCommit(ctx, id) { // also checks that id is an object name
		return false
	}
	out, err := r.git(ctx, nil, "branch", "--list", "farstar/*", "--contains", id)
	return err == nil && out != ""
}

// maxBranchSuffix bounds the search for a free branch name.
const maxBranchSuffix = 50

// fetchBundle brings the commit named by sandboxRefOut in a bundle file into
// a local branch and returns the branch's name.
//
// It never forces: the branch is created, or fast-forwarded when it exists
// and the commit descends from it. Otherwise, and when the branch is checked
// out, the next free name with a numeric suffix is used. The working tree,
// the index and the current branch are left alone.
//
// The bundle comes from the sandbox, so what it brings is checked: the
// branch must end up at want, or it is put back as it was and the fetch
// fails.
func (r *localRepo) fetchBundle(ctx context.Context, bundle, branch, want string) (string, error) {
	if !validObjectID(want) {
		return "", fmt.Errorf("the sandbox reported %q as its commit, which is not a commit ID", want)
	}
	var lastErr error
	for i := 1; i <= maxBranchSuffix; i++ {
		name := branch
		if i > 1 {
			name = branch + "-" + strconv.Itoa(i)
		}
		before := r.branchCommit(ctx, name)
		if before == want {
			return name, nil // already there from an earlier run
		}
		_, err := r.git(ctx, nil, "fetch", "--quiet", "--no-tags", bundle, sandboxRefOut+":refs/heads/"+name)
		if err == nil {
			if got := r.branchCommit(ctx, name); got != want {
				r.restoreBranch(ctx, name, before)
				return "", fmt.Errorf("the bundle from the sandbox holds commit %.12s, not the reported %.12s; branch %s was left as it was", got, want, name)
			}
			return name, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		lastErr = err
		if r.branchCommit(ctx, name) == "" && name != r.branch {
			// The name is free, so the failure is not a name clash.
			break
		}
	}
	return "", lastErr
}

// restoreBranch puts a branch back at commit old, or deletes it when it did
// not exist before. Best effort: it only undoes a fetch that brought the
// wrong commit.
func (r *localRepo) restoreBranch(ctx context.Context, name, old string) {
	ref := "refs/heads/" + name
	if old == "" {
		_, _ = r.git(ctx, nil, "update-ref", "-d", ref)
		return
	}
	_, _ = r.git(ctx, nil, "update-ref", ref, old)
}

// lastLines returns the last n non-empty lines of s, joined with "; ".
func lastLines(s string, n int) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "; ")
}

// keyValueLines parses "key=value" lines, as printed by the sandbox scripts.
func keyValueLines(s string) map[string]string {
	out := map[string]string{}
	for _, l := range strings.Split(s, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok {
			out[k] = v
		}
	}
	return out
}

// truncate shortens s to at most n bytes for an error message.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
