package daytona

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"farstar.sh/farstar/internal/provider"
)

// Name is the registered driver name.
const Name = "daytona"

// DefaultAPIURL is the control API of Daytona cloud.
const DefaultAPIURL = "https://app.daytona.io/api"

const (
	// labelIdempotencyKey carries a hash of Spec.IdempotencyKey so a retried
	// Create finds the first sandbox.
	labelIdempotencyKey = "farstarIdempotencyKey"
	// labelManagedBy marks every sandbox this driver creates, so orphans can
	// be listed even when the caller passed no labels.
	labelManagedBy = "managedBy"
	managedByValue = "farstar"
	// namePrefix starts every sandbox and snapshot name the driver generates.
	namePrefix = "farstar-"
)

// Default bounds. Tests shorten them on the Driver.
const (
	defaultCallTimeout = 30 * time.Second
	// defaultCreateCallTimeout bounds POST /sandbox, which can hold the
	// connection while a warm sandbox is claimed.
	defaultCreateCallTimeout = 2 * time.Minute
	// defaultCreateTimeout bounds a whole Create. Daytona itself only gives
	// up on a stuck create after 30 minutes ("Job timed out - no update
	// received for 30 minutes"), far too long to hold up failover.
	defaultCreateTimeout = 10 * time.Minute
	defaultProbeTimeout  = 90 * time.Second
	// defaultExecTimeout bounds an Exec whose ctx has no deadline. A session
	// command that hangs never returns on its own.
	defaultExecTimeout     = 10 * time.Minute
	defaultUploadTimeout   = 10 * time.Minute
	defaultStateTimeout    = 3 * time.Minute
	defaultSnapshotTimeout = 10 * time.Minute
	defaultPollInterval    = time.Second
	cleanupTimeout         = 20 * time.Second
	// maxToolboxEntries caps the cached toolbox URLs.
	maxToolboxEntries = 4096
	// maxCPU and maxAutoStopMinutes bound what is sent as Daytona's int32
	// fields.
	maxCPU             = 1024
	maxAutoStopMinutes = math.MaxInt32
)

// withDefaultTimeout bounds ctx by d only when the caller set no deadline,
// so a caller that allows longer (a big snapshot) is not cut short.
func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

func init() {
	provider.Register(Name, func(creds provider.Credentials) (provider.Driver, error) {
		return New(creds)
	})
}

// Driver is the Daytona provider driver. It is safe for concurrent use.
type Driver struct {
	apiURL         string
	apiKey         string
	organizationID string
	target         string
	http           *http.Client

	// toolbox caches sandbox ID -> toolbox base URL. It is bounded: an
	// entry for a sandbox deleted elsewhere is dropped eventually, and a
	// dropped entry is fetched again.
	toolbox *provider.Cache[string, string]

	callTimeout       time.Duration
	createCallTimeout time.Duration
	createTimeout     time.Duration
	probeTimeout      time.Duration
	execTimeout       time.Duration
	uploadTimeout     time.Duration
	stateTimeout      time.Duration
	snapshotTimeout   time.Duration
	pollInterval      time.Duration
}

// The driver implements the required contract plus stop/start and snapshots.
// It does not implement provider.Forker: see Capabilities.
var (
	_ provider.Driver      = (*Driver)(nil)
	_ provider.Stopper     = (*Driver)(nil)
	_ provider.Snapshotter = (*Driver)(nil)
)

// New builds a driver for one Daytona account. See the package documentation
// for the credential keys.
func New(creds provider.Credentials) (*Driver, error) {
	const op = "new"
	apiKey := strings.TrimSpace(creds["api_key"])
	if apiKey == "" {
		return nil, errf(op, provider.KindAuth, "credentials: api_key is required")
	}
	apiURL := strings.TrimRight(strings.TrimSpace(creds["api_url"]), "/")
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	u, err := url.Parse(apiURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errf(op, provider.KindInvalid, "credentials: api_url must be an http(s) URL")
	}
	target := strings.TrimSpace(creds["target"])
	if target == "" {
		target = strings.TrimSpace(creds["region"])
	}
	return &Driver{
		apiURL:         apiURL,
		apiKey:         apiKey,
		organizationID: strings.TrimSpace(creds["organization_id"]),
		target:         target,
		// No Client.Timeout: every call carries its own context deadline, and
		// uploads may legitimately run longer than control calls. Redirects
		// to another origin are refused, so the bearer token and the
		// organization header never leave the host they were sent to.
		http:    provider.NewHTTPClient(nil),
		toolbox: provider.NewCache[string, string](maxToolboxEntries),

		callTimeout:       defaultCallTimeout,
		createCallTimeout: defaultCreateCallTimeout,
		createTimeout:     defaultCreateTimeout,
		probeTimeout:      defaultProbeTimeout,
		execTimeout:       defaultExecTimeout,
		uploadTimeout:     defaultUploadTimeout,
		stateTimeout:      defaultStateTimeout,
		snapshotTimeout:   defaultSnapshotTimeout,
		pollInterval:      defaultPollInterval,
	}, nil
}

// Name returns "daytona".
func (d *Driver) Name() string { return Name }

// Capabilities reports what this driver supports on Daytona.
//
// Fork and MemorySnapshot are false: Daytona's fork and pause endpoints
// answer 422 "not supported for this sandbox" on the container sandbox class,
// which is what images and the default snapshots produce. GPU is false
// because Daytona takes a GPU count and type list that Spec.GPU does not
// carry. NativeEgressPolicy is false because Spec has no egress rules for the
// driver to hand to Daytona's runner-enforced network settings.
func (d *Driver) Capabilities() provider.Capabilities {
	// Daytona's shared regions. Dedicated and custom regions are per
	// organization and only known when configured as the target.
	regions := []string{"us", "eu"}
	if d.target != "" && d.target != "us" && d.target != "eu" {
		regions = append(regions, d.target)
	}
	return provider.Capabilities{
		CustomImage:        true,
		Stop:               true,
		Snapshot:           true,
		MemorySnapshot:     false,
		Fork:               false,
		NativeEgressPolicy: false,
		GPU:                false,
		MaxLifetime:        0,
		Regions:            regions,
	}
}

// sandbox is the subset of Daytona's Sandbox DTO the driver reads.
type sandbox struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	State           string            `json:"state"`
	Target          string            `json:"target"`
	Labels          map[string]string `json:"labels"`
	ErrorReason     string            `json:"errorReason"`
	Recoverable     bool              `json:"recoverable"`
	RunnerID        string            `json:"runnerId"`
	CreatedAt       string            `json:"createdAt"`
	ToolboxProxyURL string            `json:"toolboxProxyUrl"`
	QueueTimedOutAt string            `json:"queueTimedOutAt"`
	SpotEvictedAt   string            `json:"spotEvictedAt"`
}

// Daytona sandbox states (SandboxState in the OpenAPI spec).
const (
	stateStarted      = "started"
	stateStopped      = "stopped"
	stateStopping     = "stopping"
	stateArchived     = "archived"
	stateArchiving    = "archiving"
	stateDestroyed    = "destroyed"
	stateDestroying   = "destroying"
	stateError        = "error"
	stateBuildFailed  = "build_failed"
	statePendingBuild = "pending_build"
	statePulling      = "pulling_snapshot"
	stateCreating     = "creating"
	statePaused       = "paused"
	statePausing      = "pausing"
	stateUnknown      = "unknown"
)

// gone reports whether the sandbox is deleted or on its way there. Daytona
// keeps some destroyed sandboxes retrievable by ID for 24 hours.
func (s *sandbox) gone() bool {
	return s.State == stateDestroyed || s.State == stateDestroying
}

// providerState maps a Daytona state to the contract's four states.
func providerState(state string) provider.State {
	switch state {
	case stateStarted:
		return provider.StateRunning
	case stateStopped, stateStopping, stateArchived, stateArchiving,
		statePaused, statePausing, stateDestroying, stateDestroyed:
		return provider.StateStopped
	case stateError, stateBuildFailed, stateUnknown:
		return provider.StateError
	}
	// creating, restoring, starting, pending_build, building_snapshot,
	// pulling_snapshot, resuming, resizing, snapshotting, forking: the
	// sandbox is between states and cannot run commands yet.
	return provider.StateCreating
}

func (s *sandbox) toProvider() provider.Sandbox {
	out := provider.Sandbox{ID: s.ID, State: providerState(s.State), Region: s.Target}
	if t, err := time.Parse(time.RFC3339Nano, s.CreatedAt); err == nil {
		out.CreatedAt = t
	}
	return out
}

// createRequest is the body of POST /sandbox (CreateSandbox).
type createRequest struct {
	Name             string            `json:"name"`
	Snapshot         string            `json:"snapshot,omitempty"`
	BuildInfo        *buildInfo        `json:"buildInfo,omitempty"`
	Env              map[string]string `json:"env,omitempty"`
	Labels           map[string]string `json:"labels"`
	Target           string            `json:"target,omitempty"`
	CPU              int               `json:"cpu,omitempty"`
	Memory           int               `json:"memory,omitempty"`
	Disk             int               `json:"disk,omitempty"`
	AutoStopInterval *int              `json:"autoStopInterval,omitempty"`
}

type buildInfo struct {
	DockerfileContent string `json:"dockerfileContent"`
}

// keepAliveEntrypoint is appended to every image build.
//
// Daytona runs only an image's ENTRYPOINT and drops its CMD; its own daemon
// is PID 1 and execs the entrypoint. An entrypoint that exits without CMD
// (the classic `ENTRYPOINT ["tini","--"]` + `CMD ["sleep","infinity"]`) makes
// creates hang in "creating" on some runners until Daytona's 30 minute job
// timeout. Farstar does not need the image's own entrypoint, because the
// agent is started through Exec, so the driver pins one that never exits.
const keepAliveEntrypoint = `ENTRYPOINT ["sleep", "infinity"]`

// dockerfileFor returns the declarative build for an OCI image reference.
func dockerfileFor(image string) string {
	return "FROM " + image + "\n" + keepAliveEntrypoint + "\n"
}

// imageRefPattern is the grammar of an OCI image reference (Docker's
// distribution/reference): an optional registry host with port, slash
// separated lower-case path components, an optional tag and an optional
// digest. Nothing else may reach the Dockerfile: no whitespace, no
// backslash (a line continuation), no leading "-" (a FROM flag).
var imageRefPattern = regexp.MustCompile(
	`^(?:(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?)*(?::[0-9]+)?)/)?` +
		`[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*` +
		`(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?` +
		`(?:@[A-Za-z][A-Za-z0-9]*(?:[-_+.][A-Za-z][A-Za-z0-9]*)*:[0-9a-fA-F]{32,})?$`)

// validateImage rejects references Daytona refuses, before a sandbox exists.
// Daytona requires a tag or digest and does not accept moving tags.
func validateImage(image string) error {
	if len(image) > 512 || !imageRefPattern.MatchString(image) {
		// The reference is written into a Dockerfile, so it must be a plain
		// reference and nothing that could add or change instructions.
		return errors.New("not a valid image reference")
	}
	if strings.Contains(image, "@") {
		return nil
	}
	last := image[strings.LastIndex(image, "/")+1:]
	_, tag, ok := strings.Cut(last, ":")
	if !ok || tag == "" {
		return errors.New("image reference needs a tag or digest (Daytona does not pull untagged images)")
	}
	switch tag {
	case "latest", "lts", "stable":
		return errors.New("Daytona does not support the " + tag + " tag; pin a version or digest")
	}
	return nil
}

// keyHash is the label value and name suffix for an idempotency key. Hashing
// keeps it inside whatever charset and length Daytona allows for both.
func keyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16])
}

func randomHex(n int) string {
	b := make([]byte, n)
	// crypto/rand.Read never fails on supported platforms (Go 1.24+).
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// buildCreate validates spec and turns it into a create request.
func (d *Driver) buildCreate(spec provider.Spec) (*createRequest, error) {
	const op = "create"
	if spec.GPU != "" {
		return nil, errf(op, provider.KindUnsupported, "GPU sandboxes are not supported by this driver")
	}
	if spec.CPU < 0 || spec.MemoryMB < 0 || spec.DiskGB < 0 || spec.AutoStopAfter < 0 {
		return nil, errf(op, provider.KindInvalid, "resources and AutoStopAfter must not be negative")
	}
	if math.IsNaN(spec.CPU) || spec.CPU > maxCPU {
		return nil, errf(op, provider.KindInvalid, "CPU must be a number up to %d", maxCPU)
	}
	if spec.MemoryMB > math.MaxInt32 || spec.DiskGB > math.MaxInt32 {
		return nil, errf(op, provider.KindInvalid, "memory or disk is too large")
	}
	req := &createRequest{Env: spec.Env, Target: spec.Region}
	if req.Target == "" {
		req.Target = d.target
	}

	// The name is deterministic per idempotency key. Daytona sandbox names
	// are unique per organization, which makes a duplicate create fail even
	// when the label listing (documented as eventually consistent) has not
	// caught up with the first one yet.
	if spec.IdempotencyKey != "" {
		req.Name = namePrefix + keyHash(spec.IdempotencyKey)
	} else {
		req.Name = namePrefix + randomHex(12)
	}

	req.Labels = make(map[string]string, len(spec.Labels)+2)
	for k, v := range spec.Labels {
		req.Labels[k] = v
	}
	if _, ok := req.Labels[labelManagedBy]; !ok {
		req.Labels[labelManagedBy] = managedByValue
	}
	if spec.IdempotencyKey != "" {
		req.Labels[labelIdempotencyKey] = keyHash(spec.IdempotencyKey)
	}

	switch {
	case spec.Snapshot != "":
		req.Snapshot = spec.Snapshot
	case spec.Image != "":
		if err := validateImage(spec.Image); err != nil {
			return nil, errf(op, provider.KindInvalid, "image %q: %v", spec.Image, err)
		}
		req.BuildInfo = &buildInfo{DockerfileContent: dockerfileFor(spec.Image)}
		// Resources are only accepted together with an image build; a
		// snapshot carries its own. Daytona takes whole cores and GiB.
		req.CPU = int(math.Ceil(spec.CPU))
		req.Memory = (spec.MemoryMB + 1023) / 1024
		req.Disk = spec.DiskGB
	}

	if spec.AutoStopAfter > 0 {
		// Round up without the overflow of adding a minute first.
		m := spec.AutoStopAfter / time.Minute
		if spec.AutoStopAfter%time.Minute != 0 {
			m++
		}
		minutes := int(min(m, maxAutoStopMinutes))
		req.AutoStopInterval = &minutes
	}
	return req, nil
}

// Create creates a sandbox and returns once a command has run in it.
//
// When it returns an error, a sandbox this call created has been deleted
// again (best effort), so a failed Create leaves nothing to clean up. A
// sandbox found through the idempotency key is never deleted here.
func (d *Driver) Create(ctx context.Context, spec provider.Spec) (provider.Sandbox, error) {
	const op = "create"
	req, err := d.buildCreate(spec)
	if err != nil {
		return provider.Sandbox{}, err
	}
	ctx, cancel := withDefaultTimeout(ctx, d.createTimeout)
	defer cancel()

	var sb *sandbox
	created := false
	if spec.IdempotencyKey != "" {
		if sb, err = d.findByKey(ctx, req); err != nil {
			return provider.Sandbox{}, wrap(op, err)
		}
	}
	if sb == nil {
		sb, err = d.postCreate(ctx, req)
		switch {
		case err == nil:
			created = true
		case spec.IdempotencyKey != "" && isNameConflict(err):
			// Another Create with this key got there first and the lookup
			// above did not see it yet.
			existing, gerr := d.getRaw(ctx, req.Name)
			if gerr != nil {
				return provider.Sandbox{}, wrap(op, err)
			}
			if existing.Labels[labelIdempotencyKey] != req.Labels[labelIdempotencyKey] {
				return provider.Sandbox{}, errf(op, provider.KindInvalid,
					"sandbox name %q is taken by a sandbox this driver did not create", req.Name)
			}
			if existing.gone() {
				return provider.Sandbox{}, errf(op, provider.KindUnavailable,
					"the previous sandbox for this idempotency key is still being destroyed")
			}
			sb = existing
		default:
			if spec.IdempotencyKey == "" && statusOf(err) == 0 {
				// The request may have reached Daytona before the connection
				// failed. The name is random, so whatever carries it is ours.
				d.cleanup(req.Name)
			}
			return provider.Sandbox{}, wrap(op, err)
		}
	}

	ready, err := d.awaitReady(ctx, op, sb)
	if err != nil {
		if created {
			d.cleanup(sb.ID)
		}
		return provider.Sandbox{}, err
	}
	return ready.toProvider(), nil
}

// postCreate sends POST /sandbox.
func (d *Driver) postCreate(ctx context.Context, req *createRequest) (*sandbox, error) {
	var sb sandbox
	err := d.do(ctx, request{
		method:  http.MethodPost,
		url:     d.apiURL + "/sandbox",
		json:    req,
		out:     &sb,
		timeout: d.createCallTimeout,
	})
	if err != nil {
		return nil, err
	}
	if sb.ID == "" {
		return nil, errors.New("create response has no sandbox id")
	}
	d.rememberToolbox(&sb)
	return &sb, nil
}

// isNameConflict reports whether a create failed because the name is taken.
func isNameConflict(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	if ae.Status == http.StatusConflict {
		return true
	}
	return ae.Status == http.StatusBadRequest && strings.Contains(strings.ToLower(ae.Message), "already exists")
}

// listResponse is ListSandboxesResponse.
type listResponse struct {
	Items []sandbox `json:"items"`
}

// findByKey looks for the sandbox an earlier Create with the same idempotency
// key made: first by label, then by the deterministic name. It returns nil
// when there is none.
func (d *Driver) findByKey(ctx context.Context, req *createRequest) (*sandbox, error) {
	hash := req.Labels[labelIdempotencyKey]
	filter, err := json.Marshal(map[string]string{labelIdempotencyKey: hash})
	if err != nil {
		return nil, err
	}
	var list listResponse
	err = d.do(ctx, request{
		method: http.MethodGet,
		url:    d.apiURL + "/sandbox",
		query:  url.Values{"labels": {string(filter)}, "limit": {"100"}},
		out:    &list,
	})
	if err != nil {
		return nil, err
	}
	var found *sandbox
	for i := range list.Items {
		it := &list.Items[i]
		// Do not trust the server-side filter alone, and skip deleted ones.
		if it.Labels[labelIdempotencyKey] != hash || it.gone() || it.ID == "" {
			continue
		}
		// Oldest wins, so concurrent retries agree on one sandbox.
		if found == nil || olderThan(it, found) {
			found = it
		}
	}
	if found != nil {
		d.rememberToolbox(found)
		return found, nil
	}

	// The listing is eventually consistent; the name lookup is not.
	byName, err := d.getRaw(ctx, req.Name)
	if err != nil {
		if statusOf(err) == http.StatusNotFound {
			return nil, nil
		}
		return nil, err
	}
	if byName.gone() || byName.Labels[labelIdempotencyKey] != hash {
		return nil, nil
	}
	return byName, nil
}

// olderThan reports whether a was created before b. The timestamps are
// compared as times (their text need not have the same precision or zone);
// the ID breaks ties and stands in for an unparsable time.
func olderThan(a, b *sandbox) bool {
	ta, errA := time.Parse(time.RFC3339Nano, a.CreatedAt)
	tb, errB := time.Parse(time.RFC3339Nano, b.CreatedAt)
	switch {
	case errA == nil && errB == nil && !ta.Equal(tb):
		return ta.Before(tb)
	case errA == nil && errB != nil:
		return true
	case errA != nil && errB == nil:
		return false
	}
	return a.ID < b.ID
}

// getRaw fetches a sandbox by ID or name.
func (d *Driver) getRaw(ctx context.Context, idOrName string) (*sandbox, error) {
	if idOrName == "" {
		return nil, &apiError{Status: http.StatusNotFound, Message: "empty sandbox id"}
	}
	var sb sandbox
	err := d.do(ctx, request{
		method: http.MethodGet,
		url:    d.apiURL + "/sandbox/" + url.PathEscape(idOrName),
		out:    &sb,
	})
	if err != nil {
		return nil, err
	}
	if sb.ID == "" {
		sb.ID = idOrName
	}
	d.rememberToolbox(&sb)
	return &sb, nil
}

// awaitReady drives sb to "started" and then proves that Exec works.
func (d *Driver) awaitReady(ctx context.Context, op string, sb *sandbox) (*sandbox, error) {
	started, recovered := false, false
	for {
		switch sb.State {
		case stateStarted:
			if err := d.probe(ctx, op, sb.ID); err != nil {
				return nil, err
			}
			return sb, nil

		case stateStopped, stateArchived, statePaused:
			// An idempotent retry can find the first sandbox auto-stopped.
			// Daytona's start also resumes a paused sandbox.
			if !started {
				started = true
				if err := d.lifecycle(ctx, sb.ID, "start"); err != nil && statusOf(err) != http.StatusConflict {
					return nil, wrap(op, err)
				}
			}

		case stateError:
			if !sb.Recoverable || recovered {
				return nil, d.failedState(op, sb, provider.KindUnavailable)
			}
			recovered = true
			if err := d.lifecycle(ctx, sb.ID, "recover"); err != nil && statusOf(err) != http.StatusConflict {
				return nil, wrap(op, err)
			}

		case stateBuildFailed:
			// A build that fails will fail the same way again.
			return nil, d.failedState(op, sb, provider.KindInvalid)

		case stateDestroyed, stateDestroying:
			return nil, d.failedState(op, sb, provider.KindUnavailable)
		}

		if err := sleep(ctx, d.pollInterval); err != nil {
			return nil, d.notReady(op, sb, err)
		}
		next, err := d.getRaw(ctx, sb.ID)
		switch {
		case err == nil:
			sb = next
		case ctx.Err() != nil:
			return nil, d.notReady(op, sb, ctx.Err())
		case statusOf(err) == http.StatusNotFound:
			return nil, errf(op, provider.KindUnavailable, "sandbox %s disappeared while starting", sb.ID)
		default:
			if k := provider.KindOf(wrap(op, err)); k != provider.KindUnavailable && k != provider.KindRateLimited {
				return nil, wrap(op, err)
			}
			// A failed poll is not a failed sandbox: keep waiting.
		}
	}
}

// failedState describes a sandbox that ended in a state it will not leave.
// Quota and capacity failures surface here too, because Daytona accepts a
// create and only then fails to place it.
func (d *Driver) failedState(op string, sb *sandbox, kind provider.Kind) error {
	reason := sb.ErrorReason
	if reason == "" {
		reason = "no reason given"
	}
	switch {
	case sb.QueueTimedOutAt != "":
		kind, reason = provider.KindCapacity, "no runner took the sandbox before the queue timeout"
	case sb.SpotEvictedAt != "":
		kind, reason = provider.KindCapacity, "evicted to free capacity"
	case looksLikeCapacity(sb.ErrorReason):
		kind = provider.KindCapacity
	}
	return errf(op, kind, "sandbox %s is %s: %s", sb.ID, sb.State, reason)
}

// notReady describes a sandbox that did not start before the deadline.
func (d *Driver) notReady(op string, sb *sandbox, cause error) error {
	kind := provider.KindUnavailable
	hint := ""
	switch sb.State {
	case statePendingBuild, statePulling:
		if sb.RunnerID == "" {
			// Still waiting for a runner: Daytona has nowhere to put it.
			kind = provider.KindCapacity
			hint = " (no runner assigned)"
		}
	case stateCreating:
		hint = " (if this repeats for one image, check that its ENTRYPOINT keeps running without CMD)"
	}
	return &provider.Error{
		Kind:     kind,
		Provider: Name,
		Op:       op,
		Err:      &notReadyError{id: sb.ID, state: sb.State, hint: hint, cause: cause},
	}
}

type notReadyError struct {
	id, state, hint string
	cause           error
}

func (e *notReadyError) Error() string {
	return "sandbox " + e.id + " still " + e.state + e.hint + ": " + e.cause.Error()
}

func (e *notReadyError) Unwrap() error { return e.cause }

// probe runs a trivial command until it succeeds. "started" only says the
// container is up; the toolbox proxy can lag behind it by a moment.
func (d *Driver) probe(ctx context.Context, op, id string) error {
	ctx, cancel := context.WithTimeout(ctx, d.probeTimeout)
	defer cancel()
	for {
		res, err := d.Exec(ctx, id, []string{"true"}, provider.ExecOptions{})
		if err == nil {
			if res.ExitCode == 0 {
				return nil
			}
			return errf(op, provider.KindInvalid,
				"sandbox %s cannot run commands (exit %d: %s); the image needs a POSIX sh",
				id, res.ExitCode, strings.TrimSpace(string(res.Stderr)+string(res.Stdout)))
		}
		if provider.KindOf(err) == provider.KindAuth {
			return wrap(op, err)
		}
		if serr := sleep(ctx, d.pollInterval); serr != nil {
			return &provider.Error{Kind: provider.KindUnavailable, Provider: Name, Op: op,
				Err: errors.Join(errors.New("sandbox "+id+" started but never accepted a command"), err)}
		}
	}
}

// lifecycle posts one of the body-less lifecycle actions (start, stop,
// recover).
func (d *Driver) lifecycle(ctx context.Context, id, action string) error {
	return d.do(ctx, request{
		method: http.MethodPost,
		url:    d.apiURL + "/sandbox/" + url.PathEscape(id) + "/" + action,
	})
}

// cleanup deletes a sandbox after a failed Create. It runs on its own short
// deadline because the caller's context is usually already done.
func (d *Driver) cleanup(idOrName string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	_ = d.Delete(ctx, idOrName)
}

// Get returns the sandbox. A sandbox Daytona still lists as destroyed is
// reported as not found.
func (d *Driver) Get(ctx context.Context, id string) (provider.Sandbox, error) {
	const op = "get"
	sb, err := d.getRaw(ctx, id)
	if err != nil {
		return provider.Sandbox{}, wrap(op, err)
	}
	if sb.State == stateDestroyed {
		return provider.Sandbox{}, errf(op, provider.KindNotFound, "sandbox %s is destroyed", id)
	}
	return sb.toProvider(), nil
}

// Delete deletes the sandbox. Deleting a missing sandbox is not an error.
// Daytona's delete is asynchronous: Delete returns once it is accepted.
func (d *Driver) Delete(ctx context.Context, id string) error {
	const op = "delete"
	if id == "" {
		return errf(op, provider.KindInvalid, "sandbox id is empty")
	}
	ctx, cancel := withDefaultTimeout(ctx, d.stateTimeout)
	defer cancel()
	for {
		err := d.do(ctx, request{
			method: http.MethodDelete,
			url:    d.apiURL + "/sandbox/" + url.PathEscape(id),
		})
		switch {
		case err == nil, statusOf(err) == http.StatusNotFound:
			d.toolbox.Delete(id)
			return nil
		case statusOf(err) == http.StatusConflict:
			// "State change in progress": Daytona refuses a delete while the
			// sandbox is starting or stopping. It may also already be on its
			// way out, which counts as deleted.
			if sb, gerr := d.getRaw(ctx, id); gerr == nil && sb.gone() || statusOf(gerr) == http.StatusNotFound {
				d.toolbox.Delete(id)
				return nil
			}
			if serr := sleep(ctx, d.pollInterval); serr != nil {
				return wrap(op, err)
			}
		default:
			return wrap(op, err)
		}
	}
}

// Stop stops the sandbox and keeps its disk. Stopping a stopped sandbox is
// not an error.
func (d *Driver) Stop(ctx context.Context, id string) error {
	const op = "stop"
	ctx, cancel := withDefaultTimeout(ctx, d.stateTimeout)
	defer cancel()
	sb, err := d.getRaw(ctx, id)
	if err != nil {
		return wrap(op, err)
	}
	posted := false
	for {
		switch sb.State {
		case stateStopped, stateArchived, stateArchiving:
			return nil
		case stateDestroyed, stateDestroying:
			return errf(op, provider.KindNotFound, "sandbox %s is %s", id, sb.State)
		case stateStopping:
			// Already on its way.
		default:
			if !posted {
				err := d.lifecycle(ctx, sb.ID, "stop")
				// A lost response or a concurrent state change is settled by
				// the state the next poll reads, not by this error.
				if err != nil && statusOf(err) != http.StatusConflict && statusOf(err) != 0 {
					return wrap(op, err)
				}
				posted = err == nil
			}
		}
		if err := sleep(ctx, d.pollInterval); err != nil {
			return d.notReady(op, sb, err)
		}
		next, err := d.getRaw(ctx, sb.ID)
		if err != nil {
			if ctx.Err() != nil {
				return d.notReady(op, sb, ctx.Err())
			}
			if k := provider.KindOf(wrap(op, err)); k != provider.KindUnavailable && k != provider.KindRateLimited {
				return wrap(op, err)
			}
			continue
		}
		sb = next
	}
}

// Start starts a stopped sandbox and returns once it runs commands again.
func (d *Driver) Start(ctx context.Context, id string) error {
	const op = "start"
	ctx, cancel := withDefaultTimeout(ctx, d.createTimeout)
	defer cancel()
	sb, err := d.getRaw(ctx, id)
	if err != nil {
		return wrap(op, err)
	}
	if sb.gone() {
		return errf(op, provider.KindNotFound, "sandbox %s is %s", id, sb.State)
	}
	_, err = d.awaitReady(ctx, op, sb)
	return err
}

// snapshot is the subset of Daytona's SnapshotDto the driver reads.
type snapshot struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	State       string `json:"state"`
	ErrorReason string `json:"errorReason"`
}

// Snapshot captures the sandbox's filesystem as a Daytona snapshot called
// name and returns that name as the reference. It works on a running or a
// stopped sandbox. Process memory is not captured, and neither are the
// sandbox's env vars or entrypoint: pass Spec.Env again when creating from
// the snapshot.
func (d *Driver) Snapshot(ctx context.Context, id, name string) (string, error) {
	const op = "snapshot"
	if id == "" {
		return "", errf(op, provider.KindInvalid, "sandbox id is empty")
	}
	if name == "" {
		name = namePrefix + "snap-" + randomHex(8)
	}
	ctx, cancel := withDefaultTimeout(ctx, d.snapshotTimeout)
	defer cancel()
	err := d.do(ctx, request{
		method: http.MethodPost,
		url:    d.apiURL + "/sandbox/" + url.PathEscape(id) + "/snapshot",
		json:   map[string]any{"name": name, "includeMemory": false},
	})
	if err != nil {
		return "", wrap(op, err)
	}
	// The call only starts the snapshot. It is usable once "active".
	for {
		snap, err := d.getSnapshot(ctx, name)
		switch {
		case err == nil && snap.State == "active":
			return name, nil
		case err == nil && (snap.State == "error" || snap.State == "build_failed"):
			kind := provider.KindUnavailable
			if looksLikeCapacity(snap.ErrorReason) {
				kind = provider.KindCapacity
			}
			return "", errf(op, kind, "snapshot %s is %s: %s", name, snap.State, snap.ErrorReason)
		case err != nil && ctx.Err() == nil && statusOf(err) != http.StatusNotFound:
			// Not found is expected until Daytona has registered it.
			if k := provider.KindOf(wrap(op, err)); k != provider.KindUnavailable && k != provider.KindRateLimited {
				return "", wrap(op, err)
			}
		}
		if serr := sleep(ctx, d.pollInterval); serr != nil {
			return "", &provider.Error{Kind: provider.KindUnavailable, Provider: Name, Op: op,
				Err: errors.Join(errors.New("snapshot "+name+" did not become active"), serr)}
		}
	}
}

func (d *Driver) getSnapshot(ctx context.Context, ref string) (*snapshot, error) {
	var snap snapshot
	err := d.do(ctx, request{
		method: http.MethodGet,
		url:    d.apiURL + "/snapshots/" + url.PathEscape(ref),
		out:    &snap,
	})
	if err != nil {
		return nil, err
	}
	return &snap, nil
}

// DeleteSnapshot deletes a snapshot taken by Snapshot. Deleting a missing
// snapshot is not an error.
func (d *Driver) DeleteSnapshot(ctx context.Context, ref string) error {
	const op = "delete_snapshot"
	if ref == "" {
		return errf(op, provider.KindInvalid, "empty snapshot reference")
	}
	// Snapshots are fetched by name but deleted by ID.
	snap, err := d.getSnapshot(ctx, ref)
	if err != nil {
		if statusOf(err) == http.StatusNotFound {
			return nil
		}
		return wrap(op, err)
	}
	id := snap.ID
	if id == "" {
		id = ref
	}
	err = d.do(ctx, request{
		method: http.MethodDelete,
		url:    d.apiURL + "/snapshots/" + url.PathEscape(id),
	})
	if err != nil && statusOf(err) != http.StatusNotFound {
		return wrap(op, err)
	}
	return nil
}
