package cli

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Directories are copied as a tar stream through the files API, and packed
// or unpacked in the sandbox with its own tar through exec. That works on
// every provider, because it only needs the agent and a tar in the image.
// The local side never runs tar: it packs and unpacks in Go, so an archive
// from the sandbox cannot write outside the destination.

// errRemoteDir reports that a sandbox path is a directory.
var errRemoteDir = errors.New("is a directory")

// remoteTarPath returns a fresh path for a temporary archive in the sandbox.
func remoteTarPath() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "/tmp/.farstar-cp-" + hex.EncodeToString(b) + ".tar"
}

// unpackScript unpacks $1 into a directory and removes $1. $2 is the
// destination: with a trailing slash, or when it is an existing directory,
// the copy goes inside it as $3; otherwise $2 becomes the copy.
const unpackScript = `
set -eu
t=$1
d=$2
trap 'rm -f "$t"' EXIT
case "$d" in
  */) d="$d$3" ;;
  *) if [ -d "$d" ]; then d="$d/$3"; fi ;;
esac
mkdir -p "$d"
tar -xf "$t" -C "$d"
echo "dest=$d"
`

// packScript packs the directory $1 into the archive $2.
const packScript = `
set -eu
[ -d "$1" ] || { echo "$1 is not a directory" >&2; exit 3; }
mkdir -p "$(dirname "$2")"
umask 077
tar -cf "$2" -C "$1" .
`

// uploadDir copies the local directory dir to dst in the sandbox.
func (a *app) uploadDir(ctx context.Context, dir string, dst remotePath) (cpResult, error) {
	name := filepath.Base(filepath.Clean(dir))
	if name == "." || name == ".." || name == string(filepath.Separator) {
		name = "copy"
	}
	sess, err := a.openSession(ctx, dst.id, scopeFiles, scopeExec)
	if err != nil {
		return cpResult{}, err
	}
	client, err := sess.client(ctx)
	if err != nil {
		return cpResult{}, err
	}
	tmp := remoteTarPath()
	pr, pw := io.Pipe()
	var total int64
	packed := make(chan error, 1)
	go func() {
		n, err := packDir(dir, pw)
		total = n
		pw.CloseWithError(err)
		packed <- err
	}()
	err = client.WriteFile(ctx, tmp, pr, 0o600)
	pr.CloseWithError(io.ErrClosedPipe)
	packErr := <-packed
	if err != nil {
		_ = client.DeleteFile(context.WithoutCancel(ctx), tmp)
		return cpResult{}, fmt.Errorf("uploading %s: %w", dir, err)
	}
	if packErr != nil {
		_ = client.DeleteFile(context.WithoutCancel(ctx), tmp)
		return cpResult{}, packErr
	}
	out, err := sess.sandboxScript(ctx, unpackScript, nil, tmp, dst.path, name)
	if err != nil {
		return cpResult{}, scriptFailure(sess, "unpacking the directory", err)
	}
	dest := keyValueLines(out)["dest"]
	if dest == "" {
		dest = dst.path
	}
	return cpResult{Source: dir, Destination: dst.id + ":" + dest, Bytes: total}, nil
}

// downloadDir copies the sandbox directory src to local.
func (a *app) downloadDir(ctx context.Context, src remotePath, local string) (cpResult, error) {
	sess, err := a.openSession(ctx, src.id, scopeFiles, scopeExec)
	if err != nil {
		return cpResult{}, err
	}
	tmp := remoteTarPath()
	if _, err := sess.sandboxScript(ctx, packScript, nil, src.path, tmp); err != nil {
		return cpResult{}, scriptFailure(sess, "packing the directory", err)
	}
	defer func() {
		if client, err := sess.client(context.WithoutCancel(ctx)); err == nil {
			_ = client.DeleteFile(context.WithoutCancel(ctx), tmp)
		}
	}()
	resp, err := sess.getFile(ctx, tmp)
	if err != nil {
		return cpResult{}, err
	}
	defer resp.Body.Close()

	dest := local
	if st, err := os.Stat(local); err == nil && st.IsDir() {
		if name := path.Base(path.Clean(src.path)); name != "/" && name != "." && name != ".." {
			dest = filepath.Join(local, name)
		}
	}
	n, err := extractTar(resp.Body, dest)
	if err != nil {
		return cpResult{}, err
	}
	return cpResult{Source: src.id + ":" + src.path, Destination: dest, Bytes: n}, nil
}

// scriptFailure turns a failed sandbox script into an error that keeps its
// output.
func scriptFailure(sess *session, what string, err error) error {
	var se *scriptError
	if errors.As(err, &se) {
		msg := strings.TrimSpace(se.stderr)
		if msg == "" {
			msg = fmt.Sprintf("exit %d", se.code)
		}
		if se.code == 3 {
			return failf("not_found", "%s", msg)
		}
		return failf("error", "%s in sandbox %s failed: %s (the image needs tar)", what, sess.id(), lastLines(msg, 3))
	}
	return err
}

// packDir writes dir as a tar stream to w and returns the bytes of file
// content in it. Entries are relative ("./a/b") and owned by uid 0, so the
// sandbox side does not try to restore this machine's users. Regular files,
// directories and symbolic links are packed; anything else is skipped.
func packDir(dir string, w io.Writer) (int64, error) {
	tw := tar.NewWriter(w)
	var total int64
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		link := ""
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			if link, err = os.Readlink(p); err != nil {
				return err
			}
		case info.IsDir(), info.Mode().IsRegular():
		default:
			return nil
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		hdr.Name = "./" + filepath.ToSlash(rel)
		if info.IsDir() {
			hdr.Name += "/"
		}
		hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		n, err := io.Copy(tw, f)
		f.Close()
		total += n
		return err
	})
	if err != nil {
		return total, err
	}
	return total, tw.Close()
}

// extractTar unpacks a tar stream from the sandbox into dest, creating it.
// It refuses any entry that would land outside dest: absolute names, ".."
// components, and paths through a symbolic link. Links in the archive are
// created last, so no entry is ever written through one. Only regular
// files, directories and symbolic links are unpacked; set-id bits are
// dropped. It returns the bytes of file content written.
func extractTar(r io.Reader, dest string) (int64, error) {
	dest, err := filepath.Abs(dest)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return 0, err
	}
	type link struct{ target, to string }
	var links []link
	var total int64
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return total, fmt.Errorf("reading the archive from the sandbox: %w", err)
		}
		target, ok, err := safeTarget(dest, hdr.Name)
		if err != nil {
			return total, err
		}
		if !ok {
			continue // the top directory itself
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return total, err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return total, err
			}
			// Never write through whatever is at target already.
			if fi, err := os.Lstat(target); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
				if err := os.Remove(target); err != nil {
					return total, err
				}
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, hdr.FileInfo().Mode().Perm()|0o200)
			if err != nil {
				return total, err
			}
			n, err := io.Copy(f, tr)
			total += n
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return total, err
			}
			if err := os.Chmod(target, hdr.FileInfo().Mode().Perm()); err != nil {
				return total, err
			}
		case tar.TypeSymlink:
			links = append(links, link{target: target, to: hdr.Linkname})
		}
	}
	for _, l := range links {
		if err := noSymlinkParents(dest, l.target); err != nil {
			return total, err
		}
		if err := os.MkdirAll(filepath.Dir(l.target), 0o755); err != nil {
			return total, err
		}
		_ = os.Remove(l.target)
		if err := os.Symlink(l.to, l.target); err != nil {
			return total, err
		}
	}
	return total, nil
}

// safeTarget maps an archive entry name to its path under dest. ok is false
// for the archive's top directory.
func safeTarget(dest, name string) (target string, ok bool, err error) {
	if strings.ContainsRune(name, 0) || strings.Contains(name, `\`) && filepath.Separator == '\\' {
		return "", false, fmt.Errorf("refusing archive entry %q", name)
	}
	if path.IsAbs(name) {
		return "", false, fmt.Errorf("refusing archive entry %q: absolute path", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return "", false, fmt.Errorf("refusing archive entry %q: it leaves the destination", name)
		}
	}
	clean := path.Clean(name)
	if clean == "." {
		return "", false, nil
	}
	target = filepath.Join(dest, filepath.FromSlash(clean))
	if rel, err := filepath.Rel(dest, target); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false, fmt.Errorf("refusing archive entry %q: it leaves the destination", name)
	}
	if err := noSymlinkParents(dest, target); err != nil {
		return "", false, err
	}
	return target, true, nil
}

// noSymlinkParents fails when a directory between dest and target is a
// symbolic link, which would send a write elsewhere.
func noSymlinkParents(dest, target string) error {
	rel, err := filepath.Rel(dest, filepath.Dir(target))
	if err != nil || rel == "." {
		return err
	}
	cur := dest
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write through the symbolic link %s", cur)
		}
	}
	return nil
}
