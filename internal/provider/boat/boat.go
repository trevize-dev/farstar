package boat

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"farstar.sh/farstar/internal/provider"
)

// Name is the registered driver name.
const Name = "boat"

// DefaultAPIURL is the boat API.
const DefaultAPIURL = "https://boat.dev/api/v1"

// RequiredScopes are the boat OAuth scopes the driver uses, in the order a
// consent screen shows them best. A sign-in asks for exactly these, plus
// "account.read" for GET /me. Each one stands alone in boat: none includes
// another.
//
//   - sandbox.create, sandbox.read: Create and Get.
//   - sandbox.stop, sandbox.resume: Stop and Start.
//   - sandbox.delete-own: Delete, limited to the sandboxes this grant
//     created.
//   - exec, file.write: Exec and WriteFile, which install and start the
//     Farstar agent.
//   - snapshot.read, snapshot.write: Snapshot, DeleteSnapshot, and Create
//     from a saved snapshot.
//
// The driver never asks for host, ssh, desktop, agent.prompt, network.write
// or any environment scope.
var RequiredScopes = []string{
	"sandbox.create",
	"sandbox.read",
	"sandbox.stop",
	"sandbox.resume",
	"sandbox.delete-own",
	"exec",
	"file.write",
	"snapshot.read",
	"snapshot.write",
}

// Labels the driver puts on every sandbox.
const (
	labelManagedBy = "managed-by"
	managedByValue = "farstar"
	// labelSandboxID is the label the control plane sets to the Farstar
	// sandbox ID; the driver uses it for the boat display name.
	labelSandboxID = "farstar-sandbox-id"
)

// Default bounds. Tests shorten them on the Driver.
const (
	defaultCallTimeout = 30 * time.Second
	// defaultCreateCallTimeout bounds POST /sandboxes, which can wait for a
	// machine when none is ready.
	defaultCreateCallTimeout = 2 * time.Minute
	defaultCreateTimeout     = 10 * time.Minute
	defaultProbeTimeout      = 2 * time.Minute
	defaultExecTimeout       = 10 * time.Minute
	defaultUploadTimeout     = 10 * time.Minute
	// defaultStateTimeout bounds Stop, Start and Delete. A stop saves the
	// disk first, which can take minutes on a large sandbox.
	defaultStateTimeout    = 10 * time.Minute
	defaultSnapshotTimeout = 20 * time.Minute
	defaultPollInterval    = time.Second
	// defaultMaxRateWait is the longest single wait on a throttling 429.
	// The start limit per minute frees within a minute; the hour and day
	// windows are not worth waiting for.
	defaultMaxRateWait    = 60 * time.Second
	defaultMaxRateRetries = 3
	cleanupTimeout        = 30 * time.Second
)

// boat limits (CreateSandboxRequest in the OpenAPI file).
const (
	// maxTTLSeconds is the longest ttlSeconds boat takes (30 days).
	maxTTLSeconds = 2592000
	// trialTTLSeconds is the longest auto-stop the free trial allows.
	trialTTLSeconds = 7200
	maxLabels       = 20
	maxLabelValue   = 256
	maxEnvVars      = 100
	maxEnvBytes     = 64 << 10
	maxNameLen      = 120
	maxIdemKeyLen   = 255
)

func init() {
	provider.Register(Name, func(creds provider.Credentials) (provider.Driver, error) {
		return New(creds)
	})
	provider.RegisterTokenFactory(Name, func(creds provider.Credentials, tokens provider.TokenSource) (provider.Driver, error) {
		return NewWithTokenSource(creds, tokens)
	})
}

// Driver is the boat provider driver. It is safe for concurrent use.
type Driver struct {
	apiURL string
	org    string
	// tokens returns the bearer token for each request. refreshable is true
	// when it comes from a TokenSource, which can hand out a new token after
	// a 401; an API key cannot.
	tokens      provider.TokenSource
	refreshable bool
	http        *http.Client

	callTimeout       time.Duration
	createCallTimeout time.Duration
	createTimeout     time.Duration
	probeTimeout      time.Duration
	execTimeout       time.Duration
	uploadTimeout     time.Duration
	stateTimeout      time.Duration
	snapshotTimeout   time.Duration
	pollInterval      time.Duration
	maxRateWait       time.Duration
	maxRateRetries    int
	// inlineMax is the largest file WriteFile sends in the JSON body; larger
	// files go through an upload URL.
	inlineMax int
}

// The driver implements the required contract plus stop/start and snapshots.
// It does not implement provider.Forker: see Capabilities.
var (
	_ provider.Driver      = (*Driver)(nil)
	_ provider.Stopper     = (*Driver)(nil)
	_ provider.Snapshotter = (*Driver)(nil)
)

// New builds a driver for one boat account from an API key. See the package
// documentation for the credential keys.
func New(creds provider.Credentials) (*Driver, error) {
	key := strings.TrimSpace(creds["api_key"])
	if key == "" {
		return nil, errf("new", provider.KindAuth, "credentials: api_key is required")
	}
	d, err := newDriver(creds)
	if err != nil {
		return nil, err
	}
	d.tokens = func(context.Context, string) (string, error) { return key, nil }
	return d, nil
}

// NewWithTokenSource builds a driver that takes its access token from tokens,
// such as a boat OAuth grant. api_key in creds is ignored.
func NewWithTokenSource(creds provider.Credentials, tokens provider.TokenSource) (*Driver, error) {
	if tokens == nil {
		return nil, errf("new", provider.KindInvalid, "a token source is required")
	}
	d, err := newDriver(creds)
	if err != nil {
		return nil, err
	}
	d.tokens, d.refreshable = tokens, true
	return d, nil
}

func newDriver(creds provider.Credentials) (*Driver, error) {
	apiURL := strings.TrimRight(strings.TrimSpace(creds["api_url"]), "/")
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	u, err := url.Parse(apiURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errf("new", provider.KindInvalid, "credentials: api_url must be an http(s) URL without user info, query or fragment")
	}
	org := strings.TrimSpace(creds["org"])
	if hasControl(org) || len(org) > 200 {
		return nil, errf("new", provider.KindInvalid, "credentials: org is not a valid organization id or name")
	}
	return &Driver{
		apiURL: apiURL,
		org:    org,
		// No Client.Timeout: every call carries its own deadline. Redirects
		// to another origin are refused, so the token never leaves boat.
		http: provider.NewHTTPClient(nil),

		callTimeout:       defaultCallTimeout,
		createCallTimeout: defaultCreateCallTimeout,
		createTimeout:     defaultCreateTimeout,
		probeTimeout:      defaultProbeTimeout,
		execTimeout:       defaultExecTimeout,
		uploadTimeout:     defaultUploadTimeout,
		stateTimeout:      defaultStateTimeout,
		snapshotTimeout:   defaultSnapshotTimeout,
		pollInterval:      defaultPollInterval,
		maxRateWait:       defaultMaxRateWait,
		maxRateRetries:    defaultMaxRateRetries,
		inlineMax:         defaultInlineMax,
	}, nil
}

// Name returns "boat".
func (d *Driver) Name() string { return Name }

// Capabilities reports what this driver supports on boat.
//
// CustomImage is false: a boat sandbox starts from boat's Ubuntu base or from
// a saved snapshot, never from an OCI image. Spec.Image names a saved
// snapshot (or a share code) instead.
//
// Fork is false. boat's fork copies the source's newest background snapshot:
// files written since then can be missing, processes are not copied, and
// /tmp (where the Farstar agent lives) is never in a snapshot. That is not a
// clone of the running sandbox.
//
// MemorySnapshot is false: saved snapshots hold the disk only. GPU is false:
// boat has no GPUs. NativeEgressPolicy is false: boat enforces network
// policies on the host, but Spec carries no rules to hand it. MaxLifetime is
// zero: a sandbox may run without auto-stop. Regions is empty: boat picks.
func (d *Driver) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		CustomImage:        false,
		Stop:               true,
		Snapshot:           true,
		MemorySnapshot:     false,
		Fork:               false,
		NativeEgressPolicy: false,
		GPU:                false,
		MaxLifetime:        0,
	}
}

// sandbox is the subset of boat's Sandbox object the driver reads.
type sandbox struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	State     string            `json:"state"`
	Error     *string           `json:"error"`
	Type      string            `json:"type"`
	Labels    map[string]string `json:"labels"`
	CreatedAt *string           `json:"createdAt"`
	Stop      *stopOperation    `json:"stop"`
}

// stopOperation is boat's StopOperation.
type stopOperation struct {
	ID     string  `json:"id"`
	Status string  `json:"status"`
	Error  *string `json:"error"`
}

func (s *sandbox) errorText() string {
	if s.Error != nil && *s.Error != "" {
		return *s.Error
	}
	return "no reason given"
}

// boat sandbox states (Sandbox.state in the OpenAPI file).
const (
	stateInit         = "init"
	stateProvisioning = "provisioning"
	stateProvisioned  = "provisioned"
	stateCloning      = "cloning"
	stateReady        = "ready"
	stateIdle         = "idle"
	stateRunning      = "running"
	stateArchiving    = "archiving"
	stateArchived     = "archived"
	stateError        = "error"
	stateCancelled    = "cancelled"
)

// up reports whether the sandbox accepts commands.
func up(state string) bool {
	return state == stateReady || state == stateIdle || state == stateRunning
}

// providerState maps a boat state to the contract's four states. "idle" and
// "running" only say whether boat's own integrated agent is working; both
// accept commands. "archived" is boat's word for stopped.
func providerState(state string) provider.State {
	switch state {
	case stateReady, stateIdle, stateRunning:
		return provider.StateRunning
	case stateArchiving, stateArchived:
		return provider.StateStopped
	case stateError:
		return provider.StateError
	}
	return provider.StateCreating
}

func toSandbox(sb *sandbox) provider.Sandbox {
	out := provider.Sandbox{ID: sb.ID, State: providerState(sb.State)}
	if sb.CreatedAt != nil {
		if t, err := time.Parse(time.RFC3339Nano, *sb.CreatedAt); err == nil {
			out.CreatedAt = t
		}
	}
	return out
}

// sandboxEnvelope is the answer of create, get, stop and resume.
type sandboxEnvelope struct {
	Sandbox *sandbox `json:"sandbox"`
	ID      string   `json:"id"`
	Status  string   `json:"status"`
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// machine is one boat sandbox size.
type machine struct {
	name     string
	cpu      float64
	memoryMB int
	diskGB   int
}

// machines are boat's sizes, smallest first. boat states memory in GB; it is
// read here as GiB, so a request for 4096 MB fits "small".
var machines = []machine{
	{"small", 2, 4 << 10, 51},
	{"default", 4, 8 << 10, 51},
	{"large", 8, 16 << 10, 111},
	{"xlarge", 16, 32 << 10, 251},
}

// machineFor returns the smallest boat size that has at least the requested
// resources, or "" when none are requested.
func machineFor(cpu float64, memoryMB, diskGB int) (string, error) {
	if cpu < 0 || memoryMB < 0 || diskGB < 0 || math.IsNaN(cpu) || math.IsInf(cpu, 0) {
		return "", errors.New("resources must not be negative")
	}
	if cpu == 0 && memoryMB == 0 && diskGB == 0 {
		return "", nil
	}
	for _, m := range machines {
		if cpu <= m.cpu && memoryMB <= m.memoryMB && diskGB <= m.diskGB {
			return m.name, nil
		}
	}
	return "", fmt.Errorf("the largest boat sandbox (xlarge) has 16 vCPU, 32 GB RAM and 251 GB disk; asked for %g vCPU, %d MB RAM, %d GB disk", cpu, memoryMB, diskGB)
}

var (
	savedSnapshotName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	shareCode         = regexp.MustCompile(`^bsh_[A-Za-z0-9_-]{1,200}$`)
	labelKey          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,62}$`)
	envName           = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

// reservedEnv are names boat refuses in env with invalid_env.
var reservedEnv = map[string]bool{
	"ASCII_TOKEN": true, "ASCII_API_URL": true, "AGENT_ID": true, "PRODUCT_MODE": true,
	"ENVIRONMENT_ID": true, "BOAT_ID": true, "SERVICE_PREVIEW_TOKEN": true, "BOAT_CLI_TOKEN": true,
}

// createRequest is boat's CreateSandboxRequest, as far as the driver sets it.
type createRequest struct {
	Type string `json:"type,omitempty"`
	// TTLSeconds is always sent: null turns auto-stop off, and leaving it
	// out would mean boat's one hour default.
	TTLSeconds *int64            `json:"ttlSeconds"`
	Labels     map[string]string `json:"labels,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	// NoEnv keeps the account's environment (repositories, secrets, AI
	// logins, the in-sandbox boat API key) out of the sandbox.
	NoEnv bool   `json:"noEnv"`
	From  string `json:"from,omitempty"`
	Name  string `json:"name,omitempty"`
}

// validFrom reports whether ref can be sent as "from".
func validFrom(ref string) bool {
	return savedSnapshotName.MatchString(ref) || shareCode.MatchString(ref)
}

// buildCreate validates spec and turns it into a create request.
func buildCreate(spec provider.Spec) (*createRequest, error) {
	if spec.GPU != "" {
		return nil, errf("create", provider.KindUnsupported, "boat sandboxes have no GPU")
	}
	req := &createRequest{NoEnv: true}
	switch {
	case spec.Snapshot != "":
		if !validFrom(spec.Snapshot) {
			return nil, errf("create", provider.KindInvalid, "snapshot %q is not a boat saved snapshot name", spec.Snapshot)
		}
		req.From = spec.Snapshot
	case spec.Image != "":
		if !validFrom(spec.Image) {
			return nil, errf("create", provider.KindInvalid,
				"boat cannot start an OCI image; image %q must be the name of a saved snapshot (lower-case letters, digits and dashes) or a share code (bsh_...)", spec.Image)
		}
		req.From = spec.Image
	}
	typ, err := machineFor(spec.CPU, spec.MemoryMB, spec.DiskGB)
	if err != nil {
		return nil, errf("create", provider.KindInvalid, "%v", err)
	}
	req.Type = typ

	if spec.Lifetime < 0 {
		return nil, errf("create", provider.KindInvalid, "lifetime must not be negative")
	}
	if spec.Lifetime > 0 {
		secs := int64(math.Ceil(spec.Lifetime.Seconds()))
		if secs <= maxTTLSeconds {
			req.TTLSeconds = &secs
		}
		// Longer than boat's longest auto-stop: no auto-stop at all, which
		// lets the sandbox live as long as asked.
	}

	labels := map[string]string{}
	for k, v := range spec.Labels {
		if !labelKey.MatchString(k) {
			return nil, errf("create", provider.KindInvalid, "label key %q is not valid on boat ([A-Za-z0-9][A-Za-z0-9._/-]{0,62})", k)
		}
		if len(v) > maxLabelValue {
			return nil, errf("create", provider.KindInvalid, "label %q is longer than %d bytes", k, maxLabelValue)
		}
		labels[k] = v
	}
	if _, ok := labels[labelManagedBy]; !ok {
		labels[labelManagedBy] = managedByValue
	}
	if len(labels) > maxLabels {
		return nil, errf("create", provider.KindInvalid, "boat takes at most %d labels, got %d", maxLabels, len(labels))
	}
	req.Labels = labels
	if id := labels[labelSandboxID]; id != "" {
		req.Name = truncate("farstar "+id, maxNameLen)
	}

	if len(spec.Env) > maxEnvVars {
		return nil, errf("create", provider.KindInvalid, "boat takes at most %d environment variables, got %d", maxEnvVars, len(spec.Env))
	}
	size := 0
	for k, v := range spec.Env {
		if !envName.MatchString(k) {
			return nil, errf("create", provider.KindInvalid, "environment variable name %q is not valid on boat", k)
		}
		if reservedEnv[k] {
			return nil, errf("create", provider.KindInvalid, "environment variable %s is reserved by boat", k)
		}
		size += len(k) + len(v)
	}
	if size > maxEnvBytes {
		return nil, errf("create", provider.KindInvalid, "environment is %d bytes; boat takes at most %d", size, maxEnvBytes)
	}
	if len(spec.Env) > 0 {
		req.Env = withPlatformNoProxy(spec.Env)
	}
	return req, nil
}

// platformNoProxy are host suffixes boat's own services in a sandbox must
// reach directly: its snapshot uploads go to object storage under this
// suffix. boat applies a sandbox's environment machine-wide, so with an HTTPS
// proxy in it those services would send their uploads to the proxy, which
// refuses hosts that are not on the sandbox's grant; the sandbox then has no
// snapshot and its disk may not survive a stop.
const platformNoProxy = ".io.cloud.ovh.net"

// withPlatformNoProxy returns env with platformNoProxy added to NO_PROXY and
// no_proxy when env sends HTTPS through a proxy. env itself is not changed.
func withPlatformNoProxy(env map[string]string) map[string]string {
	if env["HTTPS_PROXY"] == "" && env["https_proxy"] == "" {
		return env
	}
	out := make(map[string]string, len(env)+2)
	for k, v := range env {
		out[k] = v
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		if out[name] == "" {
			out[name] = platformNoProxy
		} else if !strings.Contains(","+out[name]+",", ","+platformNoProxy+",") {
			out[name] += "," + platformNoProxy
		}
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// idempotencyKey turns Spec.IdempotencyKey into an Idempotency-Key value:
// the key itself when it is short and printable, else a hash.
func idempotencyKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= maxIdemKeyLen-len("farstar-") && !hasControl(key) && isASCII(key) {
		return "farstar-" + key
	}
	sum := sha256.Sum256([]byte(key))
	return "farstar-" + hex.EncodeToString(sum[:])
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// Create creates a sandbox and returns once a command runs in it.
//
// With Spec.IdempotencyKey the create sends an Idempotency-Key, so a retry
// with the same key and spec returns the first sandbox; boat keeps keys for
// 24 hours. A lost answer or a 5xx is retried here with the same key. When
// Create fails after boat made the sandbox, the sandbox is deleted again
// (best effort), because a failed Create has no way to hand back its ID.
func (d *Driver) Create(ctx context.Context, spec provider.Spec) (provider.Sandbox, error) {
	const op = "create"
	req, err := buildCreate(spec)
	if err != nil {
		return provider.Sandbox{}, err
	}
	ctx, cancel := withDefaultTimeout(ctx, d.createTimeout)
	defer cancel()

	key := idempotencyKey(spec.IdempotencyKey)
	sb, err := d.postCreate(ctx, req, key)
	if codeOf(err) == codeTrialAutoStop && req.TTLSeconds == nil {
		// The free trial refuses sandboxes without auto-stop. A sandbox
		// with no lifetime asked gets the longest the trial allows. The
		// body changes, so the idempotency key must too.
		ttl := int64(trialTTLSeconds)
		req.TTLSeconds = &ttl
		if key != "" {
			key = idempotencyKey(spec.IdempotencyKey + "/trial")
		}
		sb, err = d.postCreate(ctx, req, key)
	}
	if err != nil {
		if codeOf(err) == codeTrialAutoStop {
			return provider.Sandbox{}, errf(op, provider.KindInvalid,
				"the boat free trial stops sandboxes after 2 hours at most; the lifetime asked for is %s: %v", spec.Lifetime, err)
		}
		return provider.Sandbox{}, wrap(op, err)
	}

	ready, err := d.waitUp(ctx, op, sb.ID, true)
	if err == nil {
		err = d.probe(ctx, op, sb.ID)
	}
	if err != nil {
		d.cleanup(ctx, sb.ID)
		return provider.Sandbox{}, err
	}
	return toSandbox(ready), nil
}

// postCreate sends POST /sandboxes until boat answers for good.
func (d *Driver) postCreate(ctx context.Context, req *createRequest, key string) (*sandbox, error) {
	var h http.Header
	if key != "" {
		h = http.Header{"Idempotency-Key": {key}}
	}
	for attempt := 0; ; attempt++ {
		var out sandboxEnvelope
		err := d.do(ctx, request{
			op: "create", method: http.MethodPost, path: "/sandboxes",
			json: req, header: h, out: &out, timeout: d.createCallTimeout,
		})
		if err == nil {
			if out.Sandbox == nil || out.Sandbox.ID == "" {
				return nil, errf("create", provider.KindUnavailable, "boat accepted the create but returned no sandbox")
			}
			return out.Sandbox, nil
		}
		retry := false
		switch {
		case codeOf(err) == codeIdemInProgress:
			// The first request with this key is still minting the
			// sandbox; the same key returns it once it exists.
			retry = true
		case key != "" && attempt < 3 && (statusOf(err) == 0 || (statusOf(err) >= 500 && codeOf(err) != codeNoReadyMachine)):
			// A lost answer or a 5xx: boat returns the same sandbox for
			// the same key, so asking again cannot make a second one.
			retry = ctx.Err() == nil
		}
		if !retry {
			return nil, err
		}
		if serr := sleep(ctx, d.pollInterval); serr != nil {
			return nil, err
		}
	}
}

// cleanup deletes a sandbox this call created and is giving up on.
func (d *Driver) cleanup(ctx context.Context, id string) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	_ = d.Delete(cctx, id)
}

// getRaw fetches the sandbox object.
func (d *Driver) getRaw(ctx context.Context, op, id string) (*sandbox, error) {
	if id == "" {
		return nil, errf(op, provider.KindInvalid, "sandbox id is empty")
	}
	var out sandboxEnvelope
	err := d.do(ctx, request{op: op, method: http.MethodGet, path: "/sandboxes/" + url.PathEscape(id), out: &out})
	if err != nil {
		return nil, err
	}
	if out.Sandbox == nil || out.Sandbox.ID == "" {
		return nil, errf(op, provider.KindUnavailable, "boat returned no sandbox for %s", id)
	}
	return out.Sandbox, nil
}

// Get returns the sandbox's state. A sandbox whose create was cancelled is
// not found: boat reports "cancelled" once and then answers 404.
func (d *Driver) Get(ctx context.Context, id string) (provider.Sandbox, error) {
	const op = "get"
	ctx, cancel := withDefaultTimeout(ctx, d.callTimeout)
	defer cancel()
	sb, err := d.getRaw(ctx, op, id)
	if err != nil {
		return provider.Sandbox{}, wrap(op, err)
	}
	if sb.State == stateCancelled {
		return provider.Sandbox{}, errf(op, provider.KindNotFound, "sandbox %s was cancelled: %s", id, sb.errorText())
	}
	return toSandbox(sb), nil
}

// waitUp polls the sandbox until it accepts commands. creating says the
// sandbox was just created, so a sandbox that vanishes or is cancelled got
// no machine.
func (d *Driver) waitUp(ctx context.Context, op, id string, creating bool) (*sandbox, error) {
	for {
		sb, err := d.getRaw(ctx, op, id)
		switch {
		case err == nil:
		case creating && statusOf(err) == http.StatusNotFound:
			return nil, errf(op, provider.KindCapacity, "sandbox %s disappeared while it was being created; boat removes creates that get no machine", id)
		case statusOf(err) == 0 && ctx.Err() == nil, statusOf(err) >= 500:
			// A blip while polling; try again.
			if serr := sleep(ctx, d.pollInterval); serr != nil {
				return nil, wrap(op, err)
			}
			continue
		default:
			return nil, wrap(op, err)
		}
		switch {
		case up(sb.State):
			return sb, nil
		case sb.State == stateCancelled:
			return nil, errf(op, provider.KindCapacity, "boat cancelled sandbox %s: %s", id, sb.errorText())
		case sb.State == stateError:
			return nil, errf(op, provider.KindUnavailable, "sandbox %s is in error: %s", id, sb.errorText())
		case creating && (sb.State == stateArchiving || sb.State == stateArchived):
			return nil, errf(op, provider.KindUnavailable, "sandbox %s stopped while it was being created: %s", id, sb.errorText())
		}
		if serr := sleep(ctx, d.pollInterval); serr != nil {
			return nil, errf(op, provider.KindUnavailable, "sandbox %s is still %s: %v", id, sb.State, serr)
		}
	}
}

// probe runs `true` until a command works. "ready" means the sandbox takes
// commands, and a command sent while it starts waits up to 60 seconds, but
// the agent inside answers 502 in the first seconds of a resume.
func (d *Driver) probe(ctx context.Context, op, id string) error {
	ctx, cancel := context.WithTimeout(ctx, d.probeTimeout)
	defer cancel()
	for {
		res, err := d.Exec(ctx, id, []string{"true"}, provider.ExecOptions{})
		if err == nil && res.ExitCode == 0 {
			return nil
		}
		if err == nil {
			err = fmt.Errorf("`true` exited with %d", res.ExitCode)
		} else if k := provider.KindOf(err); k != provider.KindUnavailable {
			return err
		}
		if serr := sleep(ctx, d.pollInterval); serr != nil {
			return errf(op, provider.KindUnavailable, "sandbox %s does not run commands yet: %v", id, err)
		}
	}
}

// Delete deletes the sandbox and all its snapshots. Saved snapshots made from
// it stay. Deleting a missing sandbox is not an error. It returns when boat
// has accepted the delete; boat erases the data in the background.
func (d *Driver) Delete(ctx context.Context, id string) error {
	const op = "delete"
	if id == "" {
		return errf(op, provider.KindInvalid, "sandbox id is empty")
	}
	ctx, cancel := withDefaultTimeout(ctx, d.stateTimeout)
	defer cancel()
	for {
		err := d.do(ctx, request{
			op: op, method: http.MethodDelete, path: "/sandboxes/" + url.PathEscape(id),
			header: http.Header{"X-Ascii-Confirm-Delete": {id}},
		})
		switch {
		case err == nil, statusOf(err) == http.StatusNotFound:
			return nil
		case statusOf(err) == http.StatusConflict:
			// A delete already under way, or a state change in progress.
			sb, gerr := d.getRaw(ctx, op, id)
			if statusOf(gerr) == http.StatusNotFound || (gerr == nil && sb.State == stateCancelled) ||
				strings.Contains(strings.ToLower(codeOf(err)), "delet") {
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

// Stop stops the sandbox. boat saves its disk first (everything but /tmp,
// ~/.cache and a few system folders) and then removes the machine; stopping a
// stopped sandbox is not an error. It returns once boat reports "archived".
func (d *Driver) Stop(ctx context.Context, id string) error {
	const op = "stop"
	ctx, cancel := withDefaultTimeout(ctx, d.stateTimeout)
	defer cancel()
	sb, err := d.getRaw(ctx, op, id)
	if err != nil {
		return wrap(op, err)
	}
	if sb.State == stateCancelled {
		return errf(op, provider.KindNotFound, "sandbox %s was cancelled", id)
	}
	if sb.State != stateArchived && sb.State != stateArchiving {
		var out sandboxEnvelope
		err := d.do(ctx, request{op: op, method: http.MethodPost, path: "/sandboxes/" + url.PathEscape(id) + "/stop", json: struct{}{}, out: &out})
		if err != nil && statusOf(err) != http.StatusConflict {
			return wrap(op, err)
		}
	}
	for {
		sb, err := d.getRaw(ctx, op, id)
		if err != nil {
			return wrap(op, err)
		}
		switch {
		case sb.State == stateArchived:
			return nil
		case sb.Stop != nil && sb.Stop.Status == "superseded":
			return errf(op, provider.KindUnavailable, "the stop of sandbox %s was ended by a resume", id)
		}
		if serr := sleep(ctx, d.pollInterval); serr != nil {
			why := sb.State
			if sb.Stop != nil && sb.Stop.Error != nil && *sb.Stop.Error != "" {
				why += ", last stop attempt failed: " + *sb.Stop.Error
			}
			return errf(op, provider.KindUnavailable, "sandbox %s did not stop in time (%s)", id, why)
		}
	}
}

// Start resumes a stopped sandbox and returns once a command runs in it.
// Starting a running sandbox is not an error. A resume restores the disk;
// processes and /tmp do not come back (unless boat still had the machine,
// within about 10 minutes of the stop).
func (d *Driver) Start(ctx context.Context, id string) error {
	const op = "start"
	ctx, cancel := withDefaultTimeout(ctx, d.stateTimeout)
	defer cancel()
	posted := false
	for {
		sb, err := d.getRaw(ctx, op, id)
		if err != nil {
			return wrap(op, err)
		}
		switch {
		case up(sb.State):
			return d.probe(ctx, op, id)
		case sb.State == stateCancelled:
			return errf(op, provider.KindNotFound, "sandbox %s was cancelled", id)
		case (sb.State == stateArchived || sb.State == stateError) && !posted:
			err := d.do(ctx, request{op: op, method: http.MethodPost, path: "/sandboxes/" + url.PathEscape(id) + "/resume", json: struct{}{}})
			var ae *apiError
			switch {
			case err == nil:
				posted = true
			case errors.As(err, &ae) && ae.Code == codeSandboxStopping:
				// A stop still holds the machine; wait as boat asks.
				wait := max(ae.RetryAfter, d.pollInterval)
				if serr := sleep(ctx, wait); serr != nil {
					return wrap(op, err)
				}
				continue
			default:
				return wrap(op, err)
			}
		case sb.State == stateError && posted:
			return errf(op, provider.KindUnavailable, "sandbox %s failed to resume: %s", id, sb.errorText())
		}
		if serr := sleep(ctx, d.pollInterval); serr != nil {
			return errf(op, provider.KindUnavailable, "sandbox %s is still %s", id, sb.State)
		}
	}
}

// savedSnapshot is boat's SavedSnapshot.
type savedSnapshot struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

// snapshotName builds a boat saved snapshot name from the caller's name: it
// is lower-cased, reduced to letters, digits and dashes, and given a random
// suffix, because saving under an existing name replaces that snapshot.
func snapshotName(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 40 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > 40 {
		slug = strings.Trim(slug[:40], "-")
	}
	if slug == "" {
		return "farstar-" + randomHex(6)
	}
	return "farstar-" + slug + "-" + randomHex(4)
}

// Snapshot saves the sandbox's disk as a boat saved snapshot and returns its
// name, which Spec.Snapshot (or Spec.Image) accepts. A saved snapshot holds
// the disk only: no memory, no processes, and not /tmp. It does not expire.
// Each one above the plan's included count costs money every day.
func (d *Driver) Snapshot(ctx context.Context, id, name string) (string, error) {
	const op = "snapshot"
	if id == "" {
		return "", errf(op, provider.KindInvalid, "sandbox id is empty")
	}
	ctx, cancel := withDefaultTimeout(ctx, d.snapshotTimeout)
	defer cancel()
	ref := snapshotName(name)
	err := d.do(ctx, request{op: op, method: http.MethodPost, path: "/saved-snapshots",
		json: map[string]string{"sandboxId": id, "name": ref}})
	if err != nil {
		return "", wrap(op, err)
	}
	for {
		var out struct {
			Snapshot *savedSnapshot `json:"snapshot"`
		}
		err := d.do(ctx, request{op: op, method: http.MethodGet, path: "/saved-snapshots/" + url.PathEscape(ref), out: &out})
		switch {
		case err == nil && out.Snapshot != nil && out.Snapshot.Status == "ready":
			return ref, nil
		case err == nil && out.Snapshot != nil && out.Snapshot.Status == "failed":
			d.dropSnapshot(ctx, ref)
			return "", errf(op, provider.KindUnavailable, "boat could not save sandbox %s: %s", id, out.Snapshot.Error)
		case err != nil && statusOf(err) != 0 && statusOf(err) < 500:
			d.dropSnapshot(ctx, ref)
			return "", wrap(op, err)
		}
		if serr := sleep(ctx, d.pollInterval); serr != nil {
			d.dropSnapshot(ctx, ref)
			return "", errf(op, provider.KindUnavailable, "saving sandbox %s did not finish in time", id)
		}
	}
}

// dropSnapshot removes a saved snapshot this driver gave up on.
func (d *Driver) dropSnapshot(ctx context.Context, ref string) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	_ = d.DeleteSnapshot(cctx, ref)
}

// DeleteSnapshot removes a saved snapshot. Sandboxes made from it are not
// affected. A missing snapshot is not an error.
func (d *Driver) DeleteSnapshot(ctx context.Context, ref string) error {
	const op = "delete_snapshot"
	if !savedSnapshotName.MatchString(ref) {
		return errf(op, provider.KindInvalid, "%q is not a boat saved snapshot name", ref)
	}
	ctx, cancel := withDefaultTimeout(ctx, d.stateTimeout)
	defer cancel()
	for {
		err := d.do(ctx, request{op: op, method: http.MethodDelete, path: "/saved-snapshots/" + url.PathEscape(ref)})
		switch {
		case err == nil, statusOf(err) == http.StatusNotFound:
			return nil
		case codeOf(err) == codeSaveInProgress:
			if serr := sleep(ctx, d.pollInterval); serr != nil {
				return wrap(op, err)
			}
		default:
			return wrap(op, err)
		}
	}
}
