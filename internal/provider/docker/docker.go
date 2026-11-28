package docker

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"farstar.sh/farstar/internal/provider"
)

// Name is the name the driver registers under.
const Name = "docker"

const (
	// LabelManaged marks every container the driver creates. The driver
	// refuses to modify containers without it.
	LabelManaged = "farstar.managed"
	// LabelIdempotencyKey holds Spec.IdempotencyKey; it is empty for
	// sandboxes created without a key.
	LabelIdempotencyKey = "farstar.idempotency-key"
	// SnapshotRepoPrefix prefixes the image repository of every snapshot.
	// DeleteSnapshot and Spec.Snapshot reject references without it.
	SnapshotRepoPrefix = "farstar-snapshot/"

	// hostGateway makes host.docker.internal resolve to the Docker host from
	// inside the container on every platform, so the agent can dial a relay
	// listening on the host.
	hostGateway = "host.docker.internal:host-gateway"
)

// Default deadlines, applied only when the caller's ctx has none.
const (
	shortTimeout    = 30 * time.Second // inspect, ps, start, stop, rm
	createTimeout   = 10 * time.Minute // includes the image pull
	execTimeout     = 10 * time.Minute
	writeTimeout    = 5 * time.Minute
	snapshotTimeout = 10 * time.Minute
	// readyTimeout bounds the wait for a started container to accept Exec.
	readyTimeout = 30 * time.Second
	// conflictWait bounds the wait for a concurrent Create's container.
	conflictWait = 10 * time.Second
	// cleanupTimeout bounds removal of a container after a failed Create.
	cleanupTimeout = 30 * time.Second
	// stopGrace is how long docker stop waits before killing the container.
	stopGrace = 5 * time.Second
	// orphanAge is how old a container left in "created" must be before
	// adopt treats it as abandoned rather than another Create's work.
	orphanAge = createTimeout
)

// defaultPidsLimit caps the processes of one container unless the
// "pids_limit" credential says otherwise, so a fork bomb in a sandbox cannot
// exhaust the host's process table.
const defaultPidsLimit = 4096

// keepAlive is one way to keep a container running regardless of the image's
// own ENTRYPOINT and CMD.
type keepAlive struct {
	entrypoint string
	args       []string
}

// defaultKeepAlives are tried in order. The second covers images whose sleep
// rejects "infinity" (older busybox).
var defaultKeepAlives = []keepAlive{
	{entrypoint: "sleep", args: []string{"infinity"}},
	{entrypoint: "/bin/sh", args: []string{"-c", "while :; do sleep 3600; done"}},
}

// idPattern is what the driver accepts as a container ID. It rules out
// anything docker could read as a flag.
var idPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func init() {
	provider.Register(Name, func(creds provider.Credentials) (provider.Driver, error) {
		return New(creds)
	})
}

// Driver runs sandboxes as containers on one Docker daemon. It is safe for
// concurrent use.
type Driver struct {
	bin        string
	env        []string // environment of the docker CLI
	network    string
	pidsLimit  int // 0 means no limit
	keepAlives []keepAlive
}

var (
	_ provider.Driver      = (*Driver)(nil)
	_ provider.Stopper     = (*Driver)(nil)
	_ provider.Snapshotter = (*Driver)(nil)
)

// New builds a driver from the "host", "network" and "pids_limit"
// credentials, all optional. pids_limit is the most processes one container
// may run (default 4096; 0 means no limit). It does not contact the daemon;
// an unreachable daemon or a missing docker binary surfaces as
// provider.KindUnavailable on the first call.
func New(creds provider.Credentials) (*Driver, error) {
	network := strings.TrimSpace(creds["network"])
	if strings.HasPrefix(network, "-") {
		return nil, provider.Errorf(Name, "new", provider.KindInvalid, "invalid network %q", network)
	}
	pids := defaultPidsLimit
	if v := strings.TrimSpace(creds["pids_limit"]); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return nil, provider.Errorf(Name, "new", provider.KindInvalid, "invalid pids_limit %q: want a whole number, 0 for no limit", v)
		}
		pids = n
	}
	d := &Driver{
		bin:        "docker",
		env:        os.Environ(),
		network:    network,
		pidsLimit:  pids,
		keepAlives: defaultKeepAlives,
	}
	if host := strings.TrimSpace(creds["host"]); host != "" {
		// A later duplicate wins in exec.Cmd.Env, so this overrides any
		// DOCKER_HOST inherited from the process. DOCKER_CONTEXT would
		// otherwise take precedence in the CLI, so it is cleared.
		d.env = append(d.env, "DOCKER_HOST="+host, "DOCKER_CONTEXT=")
	}
	return d, nil
}

// Name returns "docker".
func (d *Driver) Name() string { return Name }

// Capabilities reports custom images, stop/start and disk-only snapshots.
func (d *Driver) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		CustomImage: true,
		Stop:        true,
		Snapshot:    true,
	}
}

// Create starts a container for spec and returns once it accepts Exec. With
// an IdempotencyKey, a second call returns the container of the first.
func (d *Driver) Create(ctx context.Context, spec provider.Spec) (provider.Sandbox, error) {
	const op = "create"
	ctx, cancel := withDefaultTimeout(ctx, createTimeout)
	defer cancel()

	if spec.GPU != "" {
		return provider.Sandbox{}, provider.Errorf(Name, op, provider.KindUnsupported, "GPU %q requested: the docker driver has no GPU support", spec.GPU)
	}
	if spec.CPU < 0 || math.IsNaN(spec.CPU) || math.IsInf(spec.CPU, 0) || spec.MemoryMB < 0 {
		return provider.Sandbox{}, provider.Errorf(Name, op, provider.KindInvalid, "invalid CPU or memory limit")
	}
	if err := validatePairs(op, "env", spec.Env); err != nil {
		return provider.Sandbox{}, err
	}
	if err := validatePairs(op, "label", spec.Labels); err != nil {
		return provider.Sandbox{}, err
	}

	image, pull := spec.Image, "missing"
	if spec.Snapshot != "" {
		if !strings.HasPrefix(spec.Snapshot, SnapshotRepoPrefix) {
			return provider.Sandbox{}, provider.Errorf(Name, op, provider.KindInvalid, "snapshot %q was not taken by the docker driver", spec.Snapshot)
		}
		// Snapshots only exist locally; never try to pull one.
		image, pull = spec.Snapshot, "never"
	}
	if image == "" || strings.HasPrefix(image, "-") {
		return provider.Sandbox{}, provider.Errorf(Name, op, provider.KindInvalid, "invalid image %q", image)
	}

	if spec.IdempotencyKey != "" {
		if sb, found, err := d.adopt(ctx, op, spec.IdempotencyKey); err != nil || found {
			return sb, err
		}
	}
	if spec.Snapshot != "" {
		res, err := d.docker(ctx, nil, "image", "inspect", "--format", "{{.Id}}", image)
		if err != nil {
			return provider.Sandbox{}, runErr(op, err)
		}
		if res.exit != 0 {
			return provider.Sandbox{}, cliErr(op, res)
		}
	}

	var lastErr error
	for _, ka := range d.keepAlives {
		sb, retry, err := d.createWith(ctx, op, spec, image, pull, ka)
		if err == nil {
			return sb, nil
		}
		if !retry {
			return provider.Sandbox{}, err
		}
		lastErr = err
	}
	return provider.Sandbox{}, provider.Errorf(Name, op, provider.KindInvalid,
		"image %q cannot be kept running (it needs sleep or /bin/sh): %w", image, lastErr)
}

// createWith creates and starts one container using ka. retry is true when
// the failure was the keep-alive command itself, so the next one should be
// tried; the failed container has been removed in every error case.
func (d *Driver) createWith(ctx context.Context, op string, spec provider.Spec, image, pull string, ka keepAlive) (sb provider.Sandbox, retry bool, err error) {
	args := []string{
		"create",
		"--init",
		"--pull", pull,
		"--entrypoint", ka.entrypoint,
		"--add-host", hostGateway,
	}
	if spec.IdempotencyKey != "" {
		// The name makes concurrent Creates with one key collide in the
		// daemon instead of both succeeding.
		args = append(args, "--name", containerName(spec.IdempotencyKey))
	}
	if d.network != "" {
		args = append(args, "--network", d.network)
	}
	if spec.CPU > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(spec.CPU, 'f', -1, 64))
	}
	if spec.MemoryMB > 0 {
		// The same value for memory-swap means no swap on top of the limit,
		// so the limit is what the sandbox really gets.
		mem := strconv.Itoa(spec.MemoryMB) + "m"
		args = append(args, "--memory", mem, "--memory-swap", mem)
	}
	if d.pidsLimit > 0 {
		args = append(args, "--pids-limit", strconv.Itoa(d.pidsLimit))
	}
	for _, kv := range sortedPairs(spec.Env) {
		args = append(args, "--env", kv)
	}
	labels := make(map[string]string, len(spec.Labels)+2)
	for k, v := range spec.Labels {
		labels[k] = v
	}
	// Always set both, even when empty: a snapshot image carries the labels
	// of the sandbox it was taken from, and those must not leak through.
	labels[LabelManaged] = "true"
	labels[LabelIdempotencyKey] = spec.IdempotencyKey
	for _, kv := range sortedPairs(labels) {
		args = append(args, "--label", kv)
	}
	args = append(args, image)
	args = append(args, ka.args...)

	res, runErrv := d.docker(ctx, nil, args...)
	if runErrv != nil {
		return provider.Sandbox{}, false, runErr(op, runErrv)
	}
	if res.exit != 0 {
		if spec.IdempotencyKey != "" && strings.Contains(string(res.stderr), "is already in use") {
			// Lost a race with another Create using the same key. The daemon
			// reserves the name before the winner's container is listed, so
			// give it a moment to appear.
			wait, stop := context.WithTimeout(ctx, conflictWait)
			defer stop()
			for {
				sb, found, err := d.adopt(wait, op, spec.IdempotencyKey)
				if err != nil && wait.Err() != nil && ctx.Err() == nil {
					return provider.Sandbox{}, false, provider.Errorf(Name, op, provider.KindUnavailable,
						"another create holds idempotency key %q and its container is not ready yet", spec.IdempotencyKey)
				}
				if err != nil {
					return provider.Sandbox{}, false, err
				}
				if found {
					return sb, false, nil
				}
				select {
				case <-wait.Done():
					// The winner never showed up (it probably failed and
					// was removed): a retry can succeed.
					return provider.Sandbox{}, false, provider.Errorf(Name, op, provider.KindUnavailable,
						"another create holds idempotency key %q but its container did not appear", spec.IdempotencyKey)
				case <-time.After(100 * time.Millisecond):
				}
			}
		}
		return provider.Sandbox{}, false, cliErr(op, res)
	}
	id := lastLine(res.stdout)
	if !idPattern.MatchString(id) {
		return provider.Sandbox{}, false, provider.Errorf(Name, op, provider.KindUnavailable, "docker create printed no container ID: %q", res.stdout)
	}
	defer func() {
		if err != nil {
			d.forceRemove(ctx, id)
		}
	}()

	res, runErrv = d.docker(ctx, nil, "start", id)
	if runErrv != nil {
		return provider.Sandbox{}, false, runErr(op, runErrv)
	}
	if res.exit != 0 {
		e := cliErr(op, res)
		l := strings.ToLower(string(res.stderr))
		missing := strings.Contains(l, "executable file not found") || strings.Contains(l, "no such file or directory")
		return provider.Sandbox{}, missing, e
	}
	sb, exited, err := d.waitReady(ctx, op, id)
	if err != nil {
		return provider.Sandbox{}, exited, err
	}
	return sb, false, nil
}

// adopt returns the existing container for an idempotency key, if any,
// making sure it accepts Exec unless it was deliberately stopped.
func (d *Driver) adopt(ctx context.Context, op, key string) (provider.Sandbox, bool, error) {
	res, err := d.docker(ctx, nil, "ps", "--all", "--no-trunc",
		"--filter", "label="+LabelManaged+"=true",
		"--filter", "label="+LabelIdempotencyKey+"="+key,
		"--format", "{{.ID}}")
	if err != nil {
		return provider.Sandbox{}, false, runErr(op, err)
	}
	if res.exit != 0 {
		return provider.Sandbox{}, false, cliErr(op, res)
	}
	id := lastLine(res.stdout) // docker lists newest first: take the oldest
	if id == "" {
		return provider.Sandbox{}, false, nil
	}
	info, perr := d.inspect(ctx, op, id)
	if perr != nil {
		if perr.Kind == provider.KindNotFound {
			return provider.Sandbox{}, false, nil // deleted in between
		}
		return provider.Sandbox{}, false, perr
	}
	switch info.State.Status {
	case "created":
		// An earlier Create died between create and start, or a concurrent
		// one is in that window. Starting twice is harmless.
		res, err := d.docker(ctx, nil, "start", info.ID)
		if err != nil {
			return provider.Sandbox{}, false, runErr(op, err)
		}
		if res.exit != 0 {
			// A container this old was abandoned by a Create that died:
			// remove it so the next retry starts from scratch. A younger
			// one may still belong to a Create in progress, which removes it
			// itself if it fails, so leave it alone: report it as not there
			// yet, and the caller's own create collides on the name and
			// waits for it.
			if created, perr := time.Parse(time.RFC3339Nano, info.Created); perr == nil && time.Since(created) > orphanAge {
				d.forceRemove(ctx, info.ID)
				return provider.Sandbox{}, false, cliErr(op, res)
			}
			return provider.Sandbox{}, false, nil
		}
		fallthrough
	case "running", "restarting":
		sb, _, err := d.waitReady(ctx, op, info.ID)
		if err != nil {
			return provider.Sandbox{}, false, err
		}
		return sb, true, nil
	}
	// Stopped or failed: report it as it is rather than restarting it.
	return info.sandbox(), true, nil
}

// waitReady polls until the container is running and accepts Exec. exited is
// true when the container stopped on its own, which means the keep-alive
// command does not work for this image.
func (d *Driver) waitReady(ctx context.Context, op, id string) (sb provider.Sandbox, exited bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	for {
		info, perr := d.inspect(ctx, op, id)
		if perr != nil {
			return provider.Sandbox{}, false, perr
		}
		switch info.State.Status {
		case "exited", "dead":
			return provider.Sandbox{}, true, provider.Errorf(Name, op, provider.KindInvalid,
				"container exited with status %d right after start %s", info.State.ExitCode, info.State.Error)
		case "running":
			if d.probe(ctx, id) {
				// The probe can win a race against a keep-alive that is
				// about to exit; look once more.
				again, perr := d.inspect(ctx, op, id)
				if perr != nil {
					return provider.Sandbox{}, false, perr
				}
				if again.State.Status == "running" {
					return again.sandbox(), false, nil
				}
				continue
			}
		}
		select {
		case <-ctx.Done():
			return provider.Sandbox{}, false, provider.Errorf(Name, op, provider.KindUnavailable,
				"container %s did not accept exec: %w", shortID(id), ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// probe reports whether a trivial command can be executed in the container.
func (d *Driver) probe(ctx context.Context, id string) bool {
	for _, cmd := range [][]string{{"sleep", "0"}, {"/bin/sh", "-c", ":"}} {
		res, err := d.docker(ctx, nil, append([]string{"exec", id}, cmd...)...)
		if err == nil && res.exit == 0 {
			return true
		}
	}
	return false
}

// forceRemove removes a container the driver just created, even when ctx is
// already done.
func (d *Driver) forceRemove(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	// Best effort: the caller is already returning the error that matters.
	_, _ = d.docker(ctx, nil, "rm", "--force", "--volumes", id)
}

// Get returns the sandbox for a container ID. Containers the driver did not
// create are reported as provider.KindNotFound.
func (d *Driver) Get(ctx context.Context, id string) (provider.Sandbox, error) {
	ctx, cancel := withDefaultTimeout(ctx, shortTimeout)
	defer cancel()
	info, err := d.inspect(ctx, "get", id)
	if err != nil {
		return provider.Sandbox{}, err
	}
	return info.sandbox(), nil
}

// Delete force-removes the container and its anonymous volumes. Deleting a
// missing container is not an error. A container the driver did not create is
// left alone and reported as provider.KindInvalid.
func (d *Driver) Delete(ctx context.Context, id string) error {
	const op = "delete"
	ctx, cancel := withDefaultTimeout(ctx, shortTimeout)
	defer cancel()
	if !idPattern.MatchString(id) {
		return nil // cannot name a container, so there is nothing to delete
	}
	info, perr := d.inspectAny(ctx, op, id)
	if perr != nil {
		if perr.Kind == provider.KindNotFound {
			return nil
		}
		return perr
	}
	if !info.managed() {
		return provider.Errorf(Name, op, provider.KindInvalid, "container %s is not managed by farstar; refusing to delete it", shortID(id))
	}
	// Use the full ID from inspect so a name or prefix cannot resolve to a
	// different container between the check and the removal.
	res, err := d.docker(ctx, nil, "rm", "--force", "--volumes", info.ID)
	if err != nil {
		return runErr(op, err)
	}
	if res.exit != 0 {
		l := strings.ToLower(string(res.stderr))
		if strings.Contains(l, "no such container") || strings.Contains(l, "already in progress") {
			return nil
		}
		return cliErr(op, res)
	}
	return nil
}

// Exec runs cmd in the container and returns its output and exit code. A
// command that runs and fails is not an error: it is reported in
// ExecResult.ExitCode. With opts.Detach the command is started in the
// background and the result is empty. Each output stream is capped at 8 MiB.
func (d *Driver) Exec(ctx context.Context, id string, cmd []string, opts provider.ExecOptions) (provider.ExecResult, error) {
	const op = "exec"
	ctx, cancel := withDefaultTimeout(ctx, execTimeout)
	defer cancel()
	// inspect also refuses containers Farstar did not create.
	info, perr := d.inspect(ctx, op, id)
	if perr != nil {
		return provider.ExecResult{}, perr
	}
	id = info.ID
	if len(cmd) == 0 || cmd[0] == "" {
		return provider.ExecResult{}, provider.Errorf(Name, op, provider.KindInvalid, "empty command")
	}
	if err := validatePairs(op, "env", opts.Env); err != nil {
		return provider.ExecResult{}, err
	}
	args := []string{"exec"}
	if opts.Detach {
		args = append(args, "--detach")
	}
	for _, kv := range sortedPairs(opts.Env) {
		args = append(args, "--env", kv)
	}
	args = append(args, id)
	args = append(args, cmd...)

	res, err := d.docker(ctx, nil, args...)
	if err != nil {
		return provider.ExecResult{}, runErr(op, err)
	}
	if res.exit != 0 && isDaemonError(res.stderr) {
		return provider.ExecResult{}, cliErr(op, res)
	}
	if opts.Detach {
		if res.exit != 0 {
			// Nothing ran, so this exit status is docker's, not the command's.
			return provider.ExecResult{}, cliErr(op, res)
		}
		return provider.ExecResult{}, nil
	}
	return provider.ExecResult{ExitCode: res.exit, Stdout: res.stdout, Stderr: res.stderr}, nil
}

// WriteFile writes data to the absolute path p inside the container, creating
// missing parent directories. The file is owned by root. A mode without
// permission bits is written as 0644. It works on stopped containers too.
func (d *Driver) WriteFile(ctx context.Context, id, p string, data io.Reader, mode fs.FileMode) error {
	const op = "write_file"
	ctx, cancel := withDefaultTimeout(ctx, writeTimeout)
	defer cancel()
	// inspect also refuses containers Farstar did not create.
	info, perr := d.inspect(ctx, op, id)
	if perr != nil {
		return perr
	}
	id = info.ID
	if data == nil {
		data = strings.NewReader("") // no data is an empty file
	}
	clean := path.Clean(p)
	if !path.IsAbs(p) || clean == "/" || strings.HasSuffix(p, "/") || strings.ContainsRune(p, 0) {
		return provider.Errorf(Name, op, provider.KindInvalid, "path %q is not an absolute file path", p)
	}

	// A tar entry needs its size up front and data has no length, so spool
	// it to a private temp file rather than holding it in memory.
	spool, err := os.CreateTemp("", "farstar-docker-write-*")
	if err != nil {
		return provider.Errorf(Name, op, provider.KindUnavailable, "create spool file: %w", err)
	}
	defer func() {
		spool.Close()
		os.Remove(spool.Name())
	}()
	size, err := io.Copy(spool, data)
	if err != nil {
		return provider.Errorf(Name, op, provider.KindUnavailable, "read data: %w", err)
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return provider.Errorf(Name, op, provider.KindUnavailable, "rewind spool file: %w", err)
	}

	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		// No directory entries: docker creates missing parents itself, and
		// listing them would reset the mode of existing ones such as /tmp.
		Name:    strings.TrimPrefix(clean, "/"),
		Size:    size,
		Mode:    tarMode(mode),
		ModTime: time.Now(),
	}
	pr, pw := io.Pipe()
	tarDone := make(chan error, 1)
	go func() {
		tw := tar.NewWriter(pw)
		err := tw.WriteHeader(hdr)
		if err == nil {
			_, err = io.Copy(tw, spool)
		}
		if err == nil {
			err = tw.Close()
		}
		pw.CloseWithError(err)
		tarDone <- err
	}()

	res, runErrv := d.docker(ctx, pr, "cp", "-", id+":/")
	// Unblock the tar goroutine if docker stopped reading early, and wait for
	// it before the spool file is closed.
	pr.CloseWithError(io.ErrClosedPipe)
	tarErr := <-tarDone

	if runErrv != nil {
		return runErr(op, runErrv)
	}
	if res.exit != 0 {
		// docker cp reports a missing container as a confusing "destination
		// must be a directory", so ask the daemon what is actually wrong.
		if _, perr := d.inspectAny(ctx, op, id); perr != nil {
			return perr
		}
		return cliErr(op, res)
	}
	if tarErr != nil {
		return provider.Errorf(Name, op, provider.KindUnavailable, "stream file to docker: %w", tarErr)
	}
	return nil
}

// Stop stops the container and keeps its disk. Stopping a stopped container
// is not an error.
func (d *Driver) Stop(ctx context.Context, id string) error {
	const op = "stop"
	ctx, cancel := withDefaultTimeout(ctx, shortTimeout)
	defer cancel()
	info, perr := d.inspect(ctx, op, id)
	if perr != nil {
		return perr
	}
	res, err := d.docker(ctx, nil, "stop", "--time", strconv.Itoa(int(stopGrace/time.Second)), info.ID)
	if err != nil {
		return runErr(op, err)
	}
	if res.exit != 0 {
		return cliErr(op, res)
	}
	return nil
}

// Start restarts a stopped container and returns once it accepts Exec.
// Processes started with Exec before the stop are gone; only the disk is
// kept. Starting a running container is not an error.
func (d *Driver) Start(ctx context.Context, id string) error {
	const op = "start"
	ctx, cancel := withDefaultTimeout(ctx, shortTimeout+readyTimeout)
	defer cancel()
	info, perr := d.inspect(ctx, op, id)
	if perr != nil {
		return perr
	}
	res, err := d.docker(ctx, nil, "start", info.ID)
	if err != nil {
		return runErr(op, err)
	}
	if res.exit != 0 {
		return cliErr(op, res)
	}
	if _, _, err := d.waitReady(ctx, op, info.ID); err != nil {
		return err
	}
	return nil
}

// Snapshot commits the container's disk to a local image and returns its
// reference, "farstar-snapshot/<name>:<random>". The container is paused
// while the commit runs. Memory and running processes are not captured; the
// container's labels and environment are, except the variables Farstar
// injected for this one sandbox (see strippedEnv), which are emptied.
func (d *Driver) Snapshot(ctx context.Context, id, name string) (string, error) {
	const op = "snapshot"
	ctx, cancel := withDefaultTimeout(ctx, snapshotTimeout)
	defer cancel()
	info, perr := d.inspect(ctx, op, id)
	if perr != nil {
		return "", perr
	}
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		return "", provider.Errorf(Name, op, provider.KindUnavailable, "generate snapshot tag: %w", err)
	}
	ref := SnapshotRepoPrefix + snapshotName(name) + ":" + hex.EncodeToString(suffix)
	args := []string{"commit"}
	for _, k := range strippedEnv(info.Config.Env) {
		args = append(args, "--change", "ENV "+k+"=")
	}
	args = append(args, info.ID, ref)
	res, err := d.docker(ctx, nil, args...)
	if err != nil {
		return "", runErr(op, err)
	}
	if res.exit != 0 {
		return "", cliErr(op, res)
	}
	return ref, nil
}

// DeleteSnapshot removes a snapshot image. Deleting a missing snapshot is not
// an error. A snapshot still used by a container cannot be deleted and is
// reported as provider.KindInvalid; references that are not snapshots of this
// driver are rejected the same way and never removed.
func (d *Driver) DeleteSnapshot(ctx context.Context, ref string) error {
	const op = "delete_snapshot"
	ctx, cancel := withDefaultTimeout(ctx, shortTimeout)
	defer cancel()
	if !strings.HasPrefix(ref, SnapshotRepoPrefix) {
		return provider.Errorf(Name, op, provider.KindInvalid, "%q is not a docker driver snapshot; refusing to delete it", ref)
	}
	res, err := d.docker(ctx, nil, "image", "rm", ref)
	if err != nil {
		return runErr(op, err)
	}
	if res.exit != 0 {
		if strings.Contains(strings.ToLower(string(res.stderr)), "no such image") {
			return nil
		}
		return cliErr(op, res)
	}
	return nil
}

// sandboxEnv are variables the control plane sets for one sandbox only: the
// egress proxy (whose URL carries the sandbox's egress token) and the agent's
// connection. A snapshot must not carry their values into a new sandbox.
var sandboxEnv = map[string]bool{
	"HTTPS_PROXY": true, "https_proxy": true, "HTTP_PROXY": true, "http_proxy": true,
	"ALL_PROXY": true, "all_proxy": true, "NO_PROXY": true, "no_proxy": true,
	"NODE_USE_ENV_PROXY": true,
}

var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// placeholderPrefix starts every secret placeholder the control plane hands
// a sandbox in place of a secret's value.
const placeholderPrefix = "fst_ph_"

// strippedEnv returns, sorted, the keys of env (KEY=VALUE pairs from docker
// inspect) that Snapshot empties: the proxy variables, FARSTAR_* variables
// and any variable holding a secret placeholder. Docker cannot remove a
// variable from an image, so they are set to the empty string, which every
// common client treats like an unset proxy. The CA bundle variables are kept:
// they name files that are part of the snapshot.
func strippedEnv(env []string) []string {
	var out []string
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if v == "" || !envKeyPattern.MatchString(k) {
			// A key that is not a plain name cannot be written safely into
			// a Dockerfile ENV instruction; Farstar never sets one.
			continue
		}
		if sandboxEnv[k] || strings.HasPrefix(k, "FARSTAR_") || strings.HasPrefix(v, placeholderPrefix) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// containerInfo is the part of docker inspect the driver reads.
type containerInfo struct {
	ID      string `json:"Id"`
	Created string `json:"Created"`
	State   struct {
		Status    string `json:"Status"`
		OOMKilled bool   `json:"OOMKilled"`
		ExitCode  int    `json:"ExitCode"`
		Error     string `json:"Error"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
		Env    []string          `json:"Env"`
	} `json:"Config"`
}

func (c containerInfo) managed() bool { return c.Config.Labels[LabelManaged] == "true" }

func (c containerInfo) sandbox() provider.Sandbox {
	sb := provider.Sandbox{ID: c.ID, State: c.state()}
	if t, err := time.Parse(time.RFC3339Nano, c.Created); err == nil {
		sb.CreatedAt = t
	}
	return sb
}

// state maps a Docker container status to a provider state. Docker's
// statuses are created, running, paused, restarting, removing, exited, dead.
func (c containerInfo) state() provider.State {
	switch c.State.Status {
	case "running":
		return provider.StateRunning
	case "created":
		if c.State.Error != "" {
			return provider.StateError // it failed to start
		}
		return provider.StateCreating
	case "restarting":
		return provider.StateCreating
	case "paused":
		return provider.StateStopped
	case "exited":
		if c.State.OOMKilled || c.State.Error != "" {
			return provider.StateError
		}
		return provider.StateStopped
	}
	return provider.StateError // removing, dead, or unknown
}

// inspect returns a managed container, or KindNotFound when it is missing or
// was not created by the driver.
func (d *Driver) inspect(ctx context.Context, op, id string) (containerInfo, *provider.Error) {
	info, err := d.inspectAny(ctx, op, id)
	if err != nil {
		return containerInfo{}, err
	}
	if !info.managed() {
		return containerInfo{}, provider.Errorf(Name, op, provider.KindNotFound, "container %s is not managed by farstar", shortID(id))
	}
	return info, nil
}

// inspectAny returns a container whether or not the driver created it.
func (d *Driver) inspectAny(ctx context.Context, op, id string) (containerInfo, *provider.Error) {
	if err := checkID(op, id); err != nil {
		return containerInfo{}, err
	}
	res, err := d.docker(ctx, nil, "container", "inspect", "--format", "{{json .}}", id)
	if err != nil {
		return containerInfo{}, runErr(op, err)
	}
	if res.exit != 0 {
		return containerInfo{}, cliErr(op, res)
	}
	var info containerInfo
	if err := json.Unmarshal(res.stdout, &info); err != nil {
		return containerInfo{}, provider.Errorf(Name, op, provider.KindUnavailable, "parse docker inspect output: %w", err)
	}
	return info, nil
}

// checkID rejects IDs that cannot name a container. They are reported as not
// found: no such sandbox can exist.
func checkID(op, id string) *provider.Error {
	if !idPattern.MatchString(id) {
		return provider.Errorf(Name, op, provider.KindNotFound, "no such container: %q", id)
	}
	return nil
}

// withDefaultTimeout applies d only when the caller set no deadline, so a
// caller that wants a longer or shorter bound always gets its own.
func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

// validatePairs rejects env or label keys docker cannot represent.
func validatePairs(op, what string, m map[string]string) *provider.Error {
	for k, v := range m {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
			return provider.Errorf(Name, op, provider.KindInvalid, "invalid %s key %q", what, k)
		}
	}
	return nil
}

// sortedPairs renders m as KEY=VALUE in key order, for stable command lines.
func sortedPairs(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

// containerName derives a valid, fixed-length container name from an
// idempotency key of any shape.
func containerName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "farstar-" + hex.EncodeToString(sum[:16])
}

var nonRepoChars = regexp.MustCompile(`[^a-z0-9]+`)

// snapshotName turns a caller-chosen snapshot name into a valid image
// repository path component.
func snapshotName(name string) string {
	s := strings.Trim(nonRepoChars.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(s) > 64 {
		s = strings.Trim(s[:64], "-")
	}
	if s == "" {
		return "snapshot"
	}
	return s
}

// tarMode converts a Go file mode to tar/Unix mode bits.
func tarMode(mode fs.FileMode) int64 {
	perm := mode.Perm()
	if perm == 0 {
		perm = 0o644
	}
	m := int64(perm)
	if mode&fs.ModeSetuid != 0 {
		m |= 0o4000
	}
	if mode&fs.ModeSetgid != 0 {
		m |= 0o2000
	}
	if mode&fs.ModeSticky != 0 {
		m |= 0o1000
	}
	return m
}

func lastLine(b []byte) string {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
