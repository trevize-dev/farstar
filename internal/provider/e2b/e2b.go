package e2b

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"farstar.sh/farstar/internal/provider"
)

const (
	driverName = "e2b"
	userAgent  = "farstar-e2b-driver"

	defaultDomain   = "e2b.app"
	defaultTemplate = "base"
	defaultUser     = "root"

	// defaultLifetime is the sandbox timeout the driver asks for. One hour is
	// the limit of E2B's Hobby plan, so it works on every plan.
	defaultLifetime = time.Hour
	// maxLifetime is the longest timeout any E2B plan accepts (Pro: 24h).
	maxLifetime = 24 * time.Hour

	// defaultReadyTimeout bounds how long Create and Start wait for envd to
	// run a command after the control API reported the sandbox started.
	defaultReadyTimeout = 90 * time.Second
	// readyProbeTimeout bounds one readiness probe.
	readyProbeTimeout = 15 * time.Second
	// cleanupTimeout bounds deleting a sandbox Create could not hand over.
	cleanupTimeout = 30 * time.Second

	// metaIdempotencyKey is the sandbox metadata key that carries
	// Spec.IdempotencyKey, so a retried Create can find the first sandbox.
	metaIdempotencyKey = "farstar-idempotency-key"
	// metaLifetime is the sandbox metadata key that carries the timeout, in
	// seconds, a sandbox was created with when Spec.Lifetime asked for one.
	// Resuming a paused sandbox gives it a fresh timeout; this is how the
	// driver knows which.
	metaLifetime = "farstar-lifetime-seconds"

	stateRunning = "running"
	statePaused  = "paused"
)

func init() {
	provider.Register(driverName, func(creds provider.Credentials) (provider.Driver, error) {
		return New(creds)
	})
}

// Driver is the E2B provider driver. It is safe for concurrent use.
type Driver struct {
	apiKey string
	apiURL string
	domain string
	user   string
	// lifetime is the sandbox timeout used when Spec.Lifetime is zero.
	lifetime time.Duration
	// maxLifetime is the longest timeout the account's plan accepts.
	maxLifetime time.Duration

	http *http.Client
	// envdURL returns the envd base URL of a sandbox. Tests replace it.
	envdURL func(sandboxID, domain string) string
	// sessions caches the envd access token and domain per sandbox ID.
	sessions *provider.Cache[string, session]

	readyTimeout time.Duration
	readyBackoff time.Duration
}

var (
	_ provider.Driver      = (*Driver)(nil)
	_ provider.Stopper     = (*Driver)(nil)
	_ provider.Snapshotter = (*Driver)(nil)
)

// New builds a driver for one E2B account. See the package documentation for
// the credential keys it reads.
func New(creds provider.Credentials) (*Driver, error) {
	const op = "new"
	apiKey := strings.TrimSpace(creds["api_key"])
	if apiKey == "" {
		return nil, errf(op, provider.KindAuth, "credential api_key is required")
	}
	domain := strings.TrimSpace(creds["domain"])
	if domain == "" {
		domain = defaultDomain
	}
	if !provider.ValidHostname(domain) {
		return nil, errf(op, provider.KindInvalid, "credential domain %q must be a bare host name", domain)
	}
	apiURL := strings.TrimRight(strings.TrimSpace(creds["api_url"]), "/")
	if apiURL == "" {
		apiURL = "https://api." + domain
	}
	if u, err := url.Parse(apiURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errf(op, provider.KindInvalid, "credential api_url %q is not an http(s) URL", apiURL)
	}
	lifetime := defaultLifetime
	if raw := strings.TrimSpace(creds["timeout"]); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			return nil, errf(op, provider.KindInvalid, "credential timeout %q is not a duration: %w", raw, err)
		}
		if parsed < time.Minute || parsed > maxLifetime {
			return nil, errf(op, provider.KindInvalid, "credential timeout %s must be between 1m and %s", parsed, maxLifetime)
		}
		lifetime = parsed.Truncate(time.Second)
	}
	// E2B has no API that tells what the plan allows, so the operator says:
	// max_timeout is the plan's limit. Without it the driver stays with what
	// it knows works, the default timeout.
	longest := lifetime
	if raw := strings.TrimSpace(creds["max_timeout"]); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			return nil, errf(op, provider.KindInvalid, "credential max_timeout %q is not a duration: %w", raw, err)
		}
		if parsed < lifetime || parsed > maxLifetime {
			return nil, errf(op, provider.KindInvalid, "credential max_timeout %s must be between the timeout (%s) and %s", parsed, lifetime, maxLifetime)
		}
		longest = parsed.Truncate(time.Second)
	}
	user := strings.TrimSpace(creds["user"])
	if user == "" {
		user = defaultUser
	}
	if strings.ContainsAny(user, ": \t\r\n") {
		return nil, errf(op, provider.KindInvalid, "credential user %q is not a valid user name", user)
	}

	return &Driver{
		apiKey:      apiKey,
		apiURL:      apiURL,
		domain:      domain,
		user:        user,
		lifetime:    lifetime,
		maxLifetime: longest,
		// No client-wide timeout: command streams are long lived. Every
		// call carries its own deadline through its context instead. The
		// client refuses redirects to another origin, so the API key and
		// envd tokens never leave the host they were meant for.
		http:         provider.NewHTTPClient(nil),
		sessions:     provider.NewCache[string, session](maxSessions),
		envdURL:      defaultEnvdURL,
		readyTimeout: defaultReadyTimeout,
		readyBackoff: 200 * time.Millisecond,
	}, nil
}

// Name returns "e2b".
func (d *Driver) Name() string { return driverName }

// Capabilities reports what this driver supports on E2B.
func (d *Driver) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		// E2B starts sandboxes from its own templates, not OCI images.
		CustomImage: false,
		// Pause and resume.
		Stop: true,
		// E2B snapshots capture the filesystem and the memory.
		Snapshot:       true,
		MemorySnapshot: true,
		// E2B can fork a sandbox, but this driver does not implement it.
		Fork: false,
		// E2B can restrict egress, but Spec has no field to ask for it, so
		// the driver never configures it.
		NativeEgressPolicy: false,
		GPU:                false,
		// E2B ends a sandbox when its timeout passes and the driver never
		// extends it, so the longest timeout the plan accepts is the
		// longest a sandbox can live.
		MaxLifetime: d.maxLifetime,
	}
}

var safeKey = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// idempotencyValue is the metadata value stored for an idempotency key. Keys
// that are not plain enough to pass through E2B's metadata query filter
// unescaped are replaced by their SHA-256.
func idempotencyValue(key string) string {
	if safeKey.MatchString(key) {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return "sha256-" + hex.EncodeToString(sum[:])
}

// timeoutFor is the sandbox timeout, in seconds, for a sandbox that must live
// for lifetime: the lifetime rounded up to a whole second, or the configured
// default when lifetime is zero. A lifetime beyond what the plan allows is an
// error the caller cannot fix by retrying.
func (d *Driver) timeoutFor(op string, lifetime time.Duration) (int32, error) {
	switch {
	case lifetime < 0:
		return 0, errf(op, provider.KindInvalid, "lifetime %s is negative", lifetime)
	case lifetime == 0:
		return int32(d.lifetime / time.Second), nil
	case lifetime > d.maxLifetime:
		return 0, errf(op, provider.KindInvalid,
			"a lifetime of %s is more than the %s this E2B account is configured for (credential max_timeout; E2B allows 1h on Hobby and 24h on Pro)",
			lifetime, d.maxLifetime)
	}
	return int32((lifetime + time.Second - 1) / time.Second), nil
}

// resumeTimeout is the timeout a resumed sandbox gets: the one it was created
// with when Spec.Lifetime set it, else the configured default.
func (d *Driver) resumeTimeout(metadata map[string]string) int32 {
	if n, err := strconv.ParseInt(metadata[metaLifetime], 10, 32); err == nil && n > 0 && time.Duration(n)*time.Second <= maxLifetime {
		return int32(n)
	}
	return int32(d.lifetime / time.Second)
}

// Create starts a sandbox from the template named by spec.Image (or from
// spec.Snapshot) and returns once a command runs in it.
//
// When spec.IdempotencyKey is set, the key is stored in the sandbox metadata
// and a sandbox that already carries it is returned instead of a new one; a
// paused one is resumed first. If Create cannot hand over a sandbox it just
// created, it deletes that sandbox before returning the error.
func (d *Driver) Create(ctx context.Context, spec provider.Spec) (provider.Sandbox, error) {
	const op = "create"
	body, err := d.newSandboxBody(op, spec)
	if err != nil {
		return provider.Sandbox{}, err
	}

	keyValue := ""
	if spec.IdempotencyKey != "" {
		keyValue = idempotencyValue(spec.IdempotencyKey)
		body.Metadata[metaIdempotencyKey] = keyValue
		existing, err := d.listByKey(ctx, op, keyValue)
		if err != nil {
			return provider.Sandbox{}, err
		}
		if len(existing) > 0 {
			return d.adopt(ctx, op, oldest(existing))
		}
	}

	var created apiSandbox
	if _, err := d.call(ctx, op, http.MethodPost, "/v2/sandboxes", nil, body, &created); err != nil {
		var pe *provider.Error
		if errors.As(err, &pe) && statusOf(err) == http.StatusNotFound && spec.Snapshot == "" {
			// E2B answers 404 for a template that does not exist. That is a
			// bad request, not a missing sandbox.
			pe.Kind = provider.KindInvalid
		}
		return provider.Sandbox{}, err
	}
	if created.SandboxID == "" {
		return provider.Sandbox{}, errf(op, provider.KindUnavailable, "E2B returned no sandbox ID")
	}
	d.storeSession(created.SandboxID, created.EnvdAccessToken, created.Domain)
	sb := provider.Sandbox{ID: created.SandboxID, State: provider.StateRunning, CreatedAt: time.Now().UTC()}

	if keyValue != "" {
		// Listing and creating is not atomic, so two callers racing on one
		// key can both create. Every racer picks the same winner (the
		// oldest sandbox) and deletes its own if it lost.
		if all, err := d.listByKey(ctx, op, keyValue); err == nil && len(all) > 1 {
			if winner := oldest(all); winner.SandboxID != created.SandboxID {
				d.cleanup(ctx, created.SandboxID)
				return d.adopt(ctx, op, winner)
			}
		}
	}

	if err := d.waitReady(ctx, op, created.SandboxID); err != nil {
		d.cleanup(ctx, created.SandboxID)
		return provider.Sandbox{}, err
	}
	return sb, nil
}

// newSandboxBody validates spec and maps it to the create request.
func (d *Driver) newSandboxBody(op string, spec provider.Spec) (apiNewSandbox, error) {
	if spec.GPU != "" {
		return apiNewSandbox{}, errf(op, provider.KindUnsupported, "E2B has no GPU sandboxes")
	}
	if spec.Region != "" {
		return apiNewSandbox{}, errf(op, provider.KindUnsupported, "E2B does not let the caller choose a region")
	}
	timeout, err := d.timeoutFor(op, spec.Lifetime)
	if err != nil {
		return apiNewSandbox{}, err
	}
	body := apiNewSandbox{
		TemplateID: spec.Image,
		Timeout:    timeout,
		// When the timeout passes the sandbox is killed, not paused, so an
		// orphan cannot outlive it.
		AutoPause: false,
		Metadata:  map[string]string{},
		EnvVars:   spec.Env,
	}
	// A snapshot is itself a template; it replaces the image.
	if spec.Snapshot != "" {
		body.TemplateID = spec.Snapshot
	}
	if body.TemplateID == "" {
		body.TemplateID = defaultTemplate
	}
	if spec.CPU != 0 {
		if spec.CPU < 1 || spec.CPU != math.Trunc(spec.CPU) || spec.CPU > math.MaxInt32 {
			return apiNewSandbox{}, errf(op, provider.KindInvalid, "E2B takes a whole number of vCPUs, at least 1; got %v", spec.CPU)
		}
		body.CPUCount = int32(spec.CPU)
	}
	if spec.MemoryMB != 0 {
		if spec.MemoryMB < 128 || spec.MemoryMB > math.MaxInt32 {
			return apiNewSandbox{}, errf(op, provider.KindInvalid, "E2B takes at least 128 MiB of memory; got %d", spec.MemoryMB)
		}
		body.MemoryMB = int32(spec.MemoryMB)
	}
	for k, v := range spec.Labels {
		body.Metadata[k] = v
	}
	if spec.Lifetime > 0 {
		body.Metadata[metaLifetime] = strconv.Itoa(int(timeout))
	}
	return body, nil
}

// oldest picks the sandbox that started first, breaking ties by ID, so that
// every caller looking at the same set picks the same one.
func oldest(items []apiSandboxDetail) apiSandboxDetail {
	sort.Slice(items, func(i, j int) bool {
		if !items[i].StartedAt.Equal(items[j].StartedAt) {
			return items[i].StartedAt.Before(items[j].StartedAt)
		}
		return items[i].SandboxID < items[j].SandboxID
	})
	return items[0]
}

// adopt returns an existing sandbox as the result of Create, resuming it when
// it is paused and waiting until a command runs in it. It never deletes the
// sandbox: it was not created by this call.
func (d *Driver) adopt(ctx context.Context, op string, found apiSandboxDetail) (provider.Sandbox, error) {
	id := found.SandboxID
	if found.State == statePaused {
		if err := d.resume(ctx, op, id, d.resumeTimeout(found.Metadata)); err != nil {
			return provider.Sandbox{}, err
		}
	} else {
		// A listed sandbox carries no envd token; fetch it.
		detail, err := d.getDetail(ctx, op, id)
		if err != nil {
			return provider.Sandbox{}, err
		}
		d.storeSession(id, detail.EnvdAccessToken, detail.Domain)
	}
	if err := d.waitReady(ctx, op, id); err != nil {
		return provider.Sandbox{}, err
	}
	return provider.Sandbox{ID: id, State: provider.StateRunning, CreatedAt: found.StartedAt}, nil
}

// waitReady returns once a command runs in the sandbox.
func (d *Driver) waitReady(ctx context.Context, op, id string) error {
	ctx, cancel := context.WithTimeout(ctx, d.readyTimeout)
	defer cancel()
	backoff := d.readyBackoff
	for {
		probeCtx, probeCancel := context.WithTimeout(ctx, readyProbeTimeout)
		res, err := d.exec(probeCtx, op, id, []string{"true"}, provider.ExecOptions{})
		probeCancel()
		if err == nil && res.ExitCode == 0 {
			return nil
		}
		if err == nil {
			return errf(op, provider.KindUnavailable, "readiness probe exited %d in sandbox %s", res.ExitCode, id)
		}
		// Right after a start the proxy may not route to the sandbox yet
		// and envd may not be listening. Anything else will not get better.
		if k := provider.KindOf(err); k != provider.KindUnavailable && k != provider.KindNotFound {
			return err
		}
		select {
		case <-ctx.Done():
			return &provider.Error{Kind: provider.KindUnavailable, Provider: driverName, Op: op,
				Err: fmt.Errorf("sandbox %s did not become ready: %w", id, err)}
		case <-time.After(backoff):
		}
		if backoff < 2*time.Second {
			backoff *= 2
		}
	}
}

// cleanup deletes a sandbox Create started but could not hand over. It runs
// even when the caller's context is already done.
func (d *Driver) cleanup(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	_ = d.Delete(ctx, id)
}

// Get returns the sandbox. A paused sandbox is reported as stopped.
func (d *Driver) Get(ctx context.Context, id string) (provider.Sandbox, error) {
	const op = "get"
	if id == "" {
		return provider.Sandbox{}, errf(op, provider.KindInvalid, "sandbox id is empty")
	}
	detail, err := d.getDetail(ctx, op, id)
	if err != nil {
		if provider.KindOf(err) == provider.KindNotFound {
			d.sessions.Delete(id)
		}
		return provider.Sandbox{}, err
	}
	sb := provider.Sandbox{ID: detail.SandboxID, CreatedAt: detail.StartedAt}
	switch detail.State {
	case stateRunning:
		sb.State = provider.StateRunning
		d.storeSession(id, detail.EnvdAccessToken, detail.Domain)
	case statePaused:
		sb.State = provider.StateStopped
		d.sessions.Delete(id)
	default:
		sb.State = provider.StateError
	}
	return sb, nil
}

// Delete kills the sandbox, running or paused. Deleting a sandbox that does
// not exist is not an error.
func (d *Driver) Delete(ctx context.Context, id string) error {
	const op = "delete"
	if id == "" {
		return errf(op, provider.KindInvalid, "sandbox id is empty")
	}
	d.sessions.Delete(id)
	_, err := d.call(ctx, op, http.MethodDelete, sandboxPath(id, ""), nil, nil, nil)
	if err != nil && provider.KindOf(err) == provider.KindNotFound {
		return nil
	}
	return err
}

// Stop pauses the sandbox, keeping its disk and memory. Stopping a sandbox
// that is already paused is not an error.
func (d *Driver) Stop(ctx context.Context, id string) error {
	const op = "stop"
	if id == "" {
		return errf(op, provider.KindInvalid, "sandbox id is empty")
	}
	_, err := d.call(ctx, op, http.MethodPost, sandboxPath(id, "/pause"), nil, nil, nil)
	if err != nil && statusOf(err) == http.StatusConflict {
		// E2B answers 409 for a sandbox that is already paused, and also
		// while another lifecycle operation holds it. Only the first is
		// success.
		if detail, getErr := d.getDetail(ctx, op, id); getErr == nil && detail.State == statePaused {
			err = nil
		}
	}
	if err != nil {
		return err
	}
	d.sessions.Delete(id)
	return nil
}

// Start resumes a paused sandbox and returns once a command runs in it. The
// sandbox gets a fresh timeout. Starting a running sandbox is not an error.
func (d *Driver) Start(ctx context.Context, id string) error {
	const op = "start"
	if id == "" {
		return errf(op, provider.KindInvalid, "sandbox id is empty")
	}
	// The fresh timeout is the one the sandbox was created with.
	detail, err := d.getDetail(ctx, op, id)
	if err != nil {
		return err
	}
	if err := d.resume(ctx, op, id, d.resumeTimeout(detail.Metadata)); err != nil {
		return err
	}
	return d.waitReady(ctx, op, id)
}

// resume connects to the sandbox, which resumes it when it is paused and
// gives it a fresh timeout of the given number of seconds.
func (d *Driver) resume(ctx context.Context, op, id string, timeout int32) error {
	var sb apiSandbox
	if _, err := d.call(ctx, op, http.MethodPost, "/v2"+sandboxPath(id, "/connect"), nil, apiConnect{Timeout: timeout}, &sb); err != nil {
		return err
	}
	d.storeSession(id, sb.EnvdAccessToken, sb.Domain)
	return nil
}

// Snapshot takes a snapshot of the sandbox, memory included, and returns the
// E2B snapshot ID. The sandbox keeps running. name is optional; E2B assigns a
// new build to an existing snapshot of the same name.
func (d *Driver) Snapshot(ctx context.Context, id, name string) (string, error) {
	const op = "snapshot"
	if id == "" {
		return "", errf(op, provider.KindInvalid, "sandbox id is empty")
	}
	var info apiSnapshotInfo
	if _, err := d.call(ctx, op, http.MethodPost, sandboxPath(id, "/snapshots"), nil, apiSnapshotRequest{Name: name, Memory: true}, &info); err != nil {
		return "", err
	}
	if info.SnapshotID == "" {
		return "", errf(op, provider.KindUnavailable, "E2B returned no snapshot ID")
	}
	return info.SnapshotID, nil
}

// DeleteSnapshot deletes a snapshot taken by Snapshot. A snapshot is an E2B
// template, so this deletes that template. Deleting a snapshot that does not
// exist is not an error.
func (d *Driver) DeleteSnapshot(ctx context.Context, ref string) error {
	const op = "delete_snapshot"
	if ref == "" {
		return errf(op, provider.KindInvalid, "snapshot reference is empty")
	}
	_, err := d.call(ctx, op, http.MethodDelete, "/templates/"+url.PathEscape(ref), nil, nil, nil)
	if err != nil && provider.KindOf(err) == provider.KindNotFound {
		return nil
	}
	return err
}
