package control

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/egress"
	"farstar.sh/farstar/internal/token"
)

// sandboxAPI implements farstar.v1.SandboxService.
type sandboxAPI struct{ s *Server }

var (
	nameRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	envKeyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// validName reports whether name is usable for a tenant, connection, secret
// or pool.
func validName(name string) bool { return nameRE.MatchString(name) }

const (
	maxLabels        = 64
	maxLabelKey      = 128
	maxLabelValue    = 256
	maxEnvVars       = 256
	maxEnvValue      = 32 << 10
	maxIdempotency   = 255
	defaultPageSize  = 50
	maxPageSize      = 200
	maxSandboxImage  = 512
	maxLifetimeYears = 10
	// maxCreateConnections and maxCreateSecrets bound the lists of one
	// CreateSandbox call: each entry costs a database read.
	maxCreateConnections = 32
	maxCreateSecrets     = 64
	maxRefLength         = 255
	maxShortText         = 128
)

// hasNUL reports whether s holds a NUL byte, which Postgres text and jsonb
// cannot store.
func hasNUL(s string) bool { return strings.IndexByte(s, 0) >= 0 }

var stateProto = map[string]farstarv1.SandboxState{
	statePending:      farstarv1.SandboxState_SANDBOX_STATE_PENDING,
	stateProvisioning: farstarv1.SandboxState_SANDBOX_STATE_PROVISIONING,
	stateRunning:      farstarv1.SandboxState_SANDBOX_STATE_RUNNING,
	stateStopped:      farstarv1.SandboxState_SANDBOX_STATE_STOPPED,
	stateFailed:       farstarv1.SandboxState_SANDBOX_STATE_FAILED,
	stateDeleted:      farstarv1.SandboxState_SANDBOX_STATE_DELETED,
}

func timestampOrNil(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}

func (s *Server) sandboxProto(sb *sandboxRow, attempts []attemptRow) *farstarv1.Sandbox {
	out := &farstarv1.Sandbox{
		Id:                sb.ID,
		State:             stateProto[sb.State],
		ConnectionId:      sb.ConnectionID,
		Provider:          sb.Provider,
		ProviderSandboxId: sb.ProviderSandboxID,
		Image:             sb.Image,
		Region:            sb.Region,
		Resources:         &farstarv1.Resources{Cpu: sb.CPU, MemoryMb: sb.MemoryMB, DiskGb: sb.DiskGB, Gpu: sb.GPU},
		Labels:            sb.Labels,
		CreatedAt:         timestamppb.New(sb.CreatedAt),
		ExpiresAt:         timestampOrNil(sb.ExpiresAt),
		RelayUrl:          s.relayURL.String(),
		PreviewDomain:     s.cfg.PreviewDomain,
		PreviewScheme:     s.relayURL.Scheme,
		AllowedHosts:      sb.AllowedHosts,
		Error:             sb.Error,
		Pool:              sb.PoolName,
	}
	for _, a := range attempts {
		out.Attempts = append(out.Attempts, &farstarv1.PlacementAttempt{
			ConnectionId: a.ConnectionID, Provider: a.Provider, Error: a.Error, ErrorKind: a.ErrorKind,
			Duration: durationpb.New(a.Duration),
		})
	}
	return out
}

// sandboxWithAttempts loads the placement attempts of one sandbox and builds
// the API message.
func (s *Server) sandboxWithAttempts(ctx context.Context, sb *sandboxRow) (*farstarv1.Sandbox, error) {
	attempts, err := s.store.attempts(ctx, sb.TenantID, []string{sb.ID})
	if err != nil {
		return nil, err
	}
	return s.sandboxProto(sb, attempts[sb.ID]), nil
}

// visibleSandbox loads a sandbox for an API call.
func (s *Server) visibleSandbox(ctx context.Context, tenant, id string) (sandboxRow, error) {
	if id == "" {
		return sandboxRow{}, invalidArgument("the sandbox ID is required")
	}
	sb, err := s.store.sandbox(ctx, tenant, id)
	if errors.Is(err, errNotFound) {
		return sb, notFound("sandbox %s not found", id)
	}
	return sb, err
}

func validateDuration(field string, d *durationpb.Duration) (time.Duration, error) {
	if d == nil {
		return 0, nil
	}
	if err := d.CheckValid(); err != nil {
		return 0, invalidArgument("%s is not a valid duration", field)
	}
	v := d.AsDuration()
	if v < 0 {
		return 0, invalidArgument("%s must not be negative", field)
	}
	if v > maxLifetimeYears*365*24*time.Hour {
		return 0, invalidArgument("%s is too long", field)
	}
	// Durations are stored in whole seconds.
	if v > 0 && v < time.Second {
		return 0, invalidArgument("%s must be at least one second", field)
	}
	return v.Truncate(time.Second), nil
}

func validateResources(r *farstarv1.Resources) error {
	if r.GetCpu() < 0 || r.GetMemoryMb() < 0 || r.GetDiskGb() < 0 {
		return invalidArgument("resources must not be negative")
	}
	return nil
}

func validateLabels(labels map[string]string) error {
	if len(labels) > maxLabels {
		return invalidArgument("at most %d labels are allowed", maxLabels)
	}
	for k, v := range labels {
		if k == "" || len(k) > maxLabelKey || len(v) > maxLabelValue || hasNUL(k) || hasNUL(v) {
			return invalidArgument("label %q: keys are 1-%d and values 0-%d characters, without NUL", k, maxLabelKey, maxLabelValue)
		}
		if k == labelSandboxID || k == labelTenantID {
			return invalidArgument("label %q is reserved", k)
		}
	}
	return nil
}

func validateEnv(env map[string]string) error {
	if len(env) > maxEnvVars {
		return invalidArgument("at most %d environment variables are allowed", maxEnvVars)
	}
	for k, v := range env {
		if !envKeyRE.MatchString(k) {
			return invalidArgument("environment variable name %q is not valid", k)
		}
		if len(v) > maxEnvValue || strings.ContainsRune(v, 0) {
			return invalidArgument("environment variable %s: the value is too long or contains NUL", k)
		}
	}
	return nil
}

// createInput is a validated CreateSandboxRequest.
type createInput struct {
	lifetime time.Duration
	autoStop time.Duration
	key      *string
	// allowedHosts is normalized and free of duplicates.
	allowedHosts []string
}

const maxAllowedHosts = 128

// validateHosts checks and normalizes egress host patterns.
func validateHosts(field string, raw []string) ([]string, error) {
	if len(raw) > maxAllowedHosts {
		return nil, invalidArgument("at most %d %s are allowed", maxAllowedHosts, field)
	}
	var hosts []string
	for _, h := range raw {
		h = strings.ToLower(strings.TrimSpace(h))
		if err := egress.ValidateHostPattern(h); err != nil {
			return nil, invalidArgument("%s: %q %v", field, h, err)
		}
		if !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	return hosts, nil
}

func validateCreate(m *farstarv1.CreateSandboxRequest) (createInput, error) {
	var in createInput
	var err error
	if len(m.GetImage()) > maxSandboxImage || hasNUL(m.GetImage()) {
		return in, invalidArgument("image is too long or contains NUL")
	}
	for field, v := range map[string]string{
		"region": m.GetRegion(), "resources.gpu": m.GetResources().GetGpu(),
		"snapshot_id": m.GetSnapshotId(), "pool": m.GetPool(),
	} {
		if len(v) > maxShortText || hasNUL(v) {
			return in, invalidArgument("%s is too long or contains NUL", field)
		}
	}
	if len(m.GetConnections()) > maxCreateConnections {
		return in, invalidArgument("at most %d connections may be named", maxCreateConnections)
	}
	for _, c := range m.GetConnections() {
		if c == "" || len(c) > maxRefLength || hasNUL(c) {
			return in, invalidArgument("connection %q is not a connection ID or name", c)
		}
	}
	if len(m.GetSecrets()) > maxCreateSecrets {
		return in, invalidArgument("at most %d secrets may be named", maxCreateSecrets)
	}
	for _, name := range m.GetSecrets() {
		if name == "" || len(name) > maxRefLength || hasNUL(name) {
			return in, invalidArgument("secret %q is not a secret name", name)
		}
	}
	if in.lifetime, err = validateDuration("lifetime", m.GetLifetime()); err != nil {
		return in, err
	}
	if in.autoStop, err = validateDuration("auto_stop_after", m.GetAutoStopAfter()); err != nil {
		return in, err
	}
	if err := validateResources(m.GetResources()); err != nil {
		return in, err
	}
	if err := validateLabels(m.GetLabels()); err != nil {
		return in, err
	}
	if err := validateEnv(m.GetEnv()); err != nil {
		return in, err
	}
	if in.allowedHosts, err = validateHosts("allowed_hosts", m.GetAllowedHosts()); err != nil {
		return in, err
	}
	if k := m.GetIdempotencyKey(); k != "" {
		if len(k) > maxIdempotency || hasNUL(k) {
			return in, invalidArgument("idempotency_key is longer than %d characters or contains NUL", maxIdempotency)
		}
		in.key = &k
	}
	if m.GetPool() != "" {
		// A pooled sandbox is already running, so nothing that has to be
		// set when the provider creates it can still be applied.
		var why string
		switch {
		case len(m.GetEnv()) > 0:
			why = "env is set when a sandbox boots"
		case len(m.GetSecrets()) > 0:
			why = "secrets need a proxy configuration and a CA that are set when a sandbox boots"
		case len(in.allowedHosts) > 0:
			why = "allowed_hosts need a proxy configuration and a CA that are set when a sandbox boots"
		case m.GetSnapshotId() != "":
			why = "a snapshot is restored when a sandbox is created"
		case in.autoStop > 0:
			why = "auto_stop_after is set when a sandbox is created"
		case len(m.GetConnections()) > 0:
			why = "the pool decides the connection"
		case m.GetImage() != "" || m.GetResources() != nil || m.GetRegion() != "":
			why = "image, resources and region come from the pool"
		}
		if why != "" {
			return in, invalidArgument("this request cannot be served from pool %q: sandboxes in a pool are created ahead of time and %s; drop the field or create without a pool", m.GetPool(), why)
		}
	}
	return in, nil
}

// CreateSandbox implements farstar.v1.SandboxService.
func (a sandboxAPI) CreateSandbox(ctx context.Context, req *connect.Request[farstarv1.CreateSandboxRequest]) (*connect.Response[farstarv1.CreateSandboxResponse], error) {
	s, tenant, m := a.s, tenantFrom(ctx), req.Msg
	in, err := validateCreate(m)
	if err != nil {
		return nil, err
	}

	// A retry of a call that already went through returns its sandbox,
	// before anything else is looked at or claimed.
	if in.key != nil {
		existing, err := s.store.sandboxByKey(ctx, tenant, *in.key)
		if err == nil {
			return a.finishCreate(ctx, existing, nil, m.GetNoWait())
		}
		if !errors.Is(err, errNotFound) {
			return nil, err
		}
	}

	sb := sandboxRow{
		ID:              newID("sbx"),
		TenantID:        tenant,
		Image:           m.GetImage(),
		Region:          m.GetRegion(),
		CPU:             m.GetResources().GetCpu(),
		MemoryMB:        m.GetResources().GetMemoryMb(),
		DiskGB:          m.GetResources().GetDiskGb(),
		GPU:             m.GetResources().GetGpu(),
		Labels:          m.GetLabels(),
		IdempotencyKey:  in.key,
		LifetimeSeconds: int64(in.lifetime / time.Second),
		AutoStopSeconds: int64(in.autoStop / time.Second),
		AllowedHosts:    in.allowedHosts,
	}
	if in.lifetime > 0 {
		exp := time.Now().Add(in.lifetime)
		sb.ExpiresAt = &exp
	}
	plan := createPlan{env: maps.Clone(m.GetEnv())}

	switch {
	case m.GetPool() != "":
		// A claim does not add a running sandbox, but it is a new one for
		// the tenant. Checked here, before the pool is looked at; the
		// pool-shaped create below is checked again with the others.
		if err := s.checkLimit(ctx, s.store.db, tenant, LimitSandboxesPerHour); err != nil {
			return nil, err
		}
		pool, err := s.store.pool(ctx, tenant, m.GetPool())
		if errors.Is(err, errNotFound) {
			return nil, notFound("pool %q not found", m.GetPool())
		}
		if err != nil {
			return nil, err
		}
		claimed, err := s.claimFromPool(ctx, &pool, in, m.GetLabels())
		if err != nil {
			return nil, err
		}
		if claimed != nil {
			return a.finishCreate(ctx, *claimed, nil, m.GetNoWait())
		}
		// The pool is empty: create a sandbox of the pool's shape now.
		conn, err := s.store.connection(ctx, tenant, pool.ConnectionID)
		if err != nil {
			return nil, err
		}
		sb.Image, sb.Region, sb.CPU, sb.MemoryMB, sb.DiskGB, sb.GPU = pool.Image, pool.Region, pool.CPU, pool.MemoryMB, pool.DiskGB, pool.GPU
		sb.PoolID, sb.PoolName = &pool.ID, pool.Name
		plan.candidates = []connectionRow{conn}

	case m.GetSnapshotId() != "":
		snap, err := s.store.snapshot(ctx, tenant, m.GetSnapshotId())
		if errors.Is(err, errNotFound) {
			return nil, notFound("snapshot %s not found", m.GetSnapshotId())
		}
		if err != nil {
			return nil, err
		}
		conn, err := s.store.connection(ctx, tenant, snap.ConnectionID)
		if err != nil {
			return nil, err
		}
		if cs := m.GetConnections(); len(cs) > 0 && !slices.Contains(cs, conn.ID) && !slices.Contains(cs, conn.Name) {
			return nil, failedPrecondition("snapshot %s can only be restored on connection %s (%s), where it was taken", snap.ID, conn.Name, conn.ID)
		}
		sb.Image, sb.SnapshotID = "", snap.ID
		plan.snapshotRef = snap.ProviderRef
		plan.candidates = []connectionRow{conn}

	default:
		if plan.candidates, err = s.placementCandidates(ctx, tenant, m.GetConnections()); err != nil {
			return nil, err
		}
	}

	grant, err := s.prepareGrant(ctx, &sb, &plan, m.GetSecrets())
	if err != nil {
		return nil, err
	}
	if grant == nil && plan.snapshotRef != "" {
		// A snapshot carries the environment of the sandbox it was taken
		// from (docker commit does). When that sandbox used the egress
		// proxy, its proxy settings and egress token would come along and
		// send this sandbox's HTTPS to a grant that is not its own. Clear
		// them; the CA bundle left behind still holds the system roots.
		if plan.env == nil {
			plan.env = map[string]string{}
		}
		for _, name := range []string{"HTTPS_PROXY", "https_proxy"} {
			if _, set := plan.env[name]; !set {
				plan.env[name] = ""
			}
		}
	}

	row, inserted, err := s.store.insertSandbox(ctx, sb, grant, s.sandboxCheck(true))
	if err != nil {
		return nil, err
	}
	if !inserted {
		// Lost a race against a concurrent call with the same key.
		return a.finishCreate(ctx, row, nil, m.GetNoWait())
	}
	plan.sb = row
	return a.finishCreate(ctx, row, s.startProvision(plan), m.GetNoWait())
}

// placementCandidates resolves the connections to try: the named ones in the
// order given, or all of the tenant's by priority.
func (s *Server) placementCandidates(ctx context.Context, tenant string, named []string) ([]connectionRow, error) {
	if len(named) == 0 {
		all, err := s.store.listConnections(ctx, tenant)
		if err != nil {
			return nil, err
		}
		if len(all) == 0 {
			return nil, failedPrecondition("there is no provider connection to place the sandbox on; create one first")
		}
		return all, nil
	}
	var out []connectionRow
	for _, ref := range named {
		c, err := s.store.connection(ctx, tenant, ref)
		if errors.Is(err, errNotFound) {
			return nil, notFound("connection %q not found", ref)
		}
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(out, func(o connectionRow) bool { return o.ID == c.ID }) {
			out = append(out, c)
		}
	}
	return out, nil
}

// prepareGrant builds the egress grant of a sandbox that asked for secrets or
// allowed hosts, and adds what the sandbox needs to use it to the plan: each
// secret's environment variable set to its placeholder, the proxy and trust
// environment, and a CA for the grant that is name-constrained to the
// secrets' hosts plus the allowed hosts. Real secret values are not read here
// and never reach a sandbox.
func (s *Server) prepareGrant(ctx context.Context, sb *sandboxRow, plan *createPlan, names []string) (*grantInsert, error) {
	if len(names) == 0 && len(sb.AllowedHosts) == 0 {
		return nil, nil
	}
	if s.egressURL == nil {
		return nil, failedPrecondition("secrets and allowed_hosts need the egress proxy, and this control plane has none configured (FARSTAR_EGRESS_PUBLIC_URL)")
	}
	for _, name := range egressEnvNames {
		if _, set := plan.env[name]; set {
			return nil, invalidArgument("env must not set %s when secrets are used: it is managed for the egress proxy", name)
		}
	}
	if plan.env == nil {
		plan.env = map[string]string{}
	}

	grant := &grantInsert{}
	hosts := slices.Clone(sb.AllowedHosts)
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		sec, err := s.store.secret(ctx, sb.TenantID, name)
		if errors.Is(err, errNotFound) {
			return nil, notFound("secret %q not found", name)
		}
		if err != nil {
			return nil, err
		}
		grant.SecretIDs = append(grant.SecretIDs, sec.ID)
		hosts = append(hosts, sec.Hosts...)
		if sec.Env == "" {
			continue
		}
		if _, set := plan.env[sec.Env]; set {
			return nil, invalidArgument("secret %q sets the environment variable %s, which is already set by env or by another secret", name, sec.Env)
		}
		plan.env[sec.Env] = sec.Placeholder
	}

	// One egress token for the life of the sandbox: see grantExpiry.
	expiry := s.grantExpiry(sb)
	egressToken, err := s.signToken(sb.TenantID, sb.ID, expiry, token.ScopeEgress)
	if err != nil {
		return nil, err
	}
	maps.Copy(plan.env, s.egressEnv(egressToken))

	// The CA outlives the token by a margin.
	cert, key, err := egress.GenerateCA(hosts, time.Until(expiry)+24*time.Hour)
	if err != nil {
		return nil, fmt.Errorf("generate grant CA: %w", err)
	}
	grant.CACert = string(cert)
	if grant.CAKey, err = s.box.seal(key, grantCABind(sb.ID)); err != nil {
		return nil, err
	}
	plan.caCert = grant.CACert
	return grant, nil
}

// claimFromPool hands out a ready sandbox of the pool, or returns nil when
// none is ready. A pooled sandbox whose agent has gone away is failed and the
// next one is tried.
//
// The sandbox is checked while it is only reserved: it is still unassigned,
// so no other claim takes it and the tenant does not see it, and it does not
// carry the caller's idempotency key yet, so a retry cannot be handed a
// sandbox that is about to fail. A broken one is failed and its delete queued
// in one transaction.
func (s *Server) claimFromPool(ctx context.Context, pool *poolRow, in createInput, labels map[string]string) (*sandboxRow, error) {
	for {
		sb, err := s.store.reservePooled(ctx, pool.TenantID, pool.ID)
		if errors.Is(err, errNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		connected, err := s.agentConnected(ctx, sb.TenantID, sb.ID)
		if err == nil && !connected {
			s.log.Warn("pooled sandbox lost its agent; trying the next one", "sandbox", sb.ID, "pool", pool.Name)
			if _, _, err := s.store.failSandbox(ctx, sb.TenantID, sb.ID, "the agent disconnected while the sandbox was in the pool", kindLost, false, s.tune.cleanupGrace); err != nil {
				return nil, err
			}
			id := sb.ID
			s.spawn(func(ctx context.Context) { _ = s.cleanupSandbox(ctx, pool.TenantID, id) })
			s.wake()
			continue
		}
		// When the relay cannot be asked, trust the sandbox: the reconciler
		// checks it against the provider.
		claimed, err := s.store.claimReserved(ctx, sb.TenantID, sb.ID, in.key, labels, in.lifetime)
		switch {
		case err == nil:
			s.wake()
			return &claimed, nil
		case errors.Is(err, errNotFound):
			// Retired or failed while it was being checked: try the next.
			continue
		case isUniqueViolation(err) && in.key != nil:
			// A concurrent call with the same key got there first. Put this
			// sandbox back and answer with theirs.
			if rerr := s.store.releaseReserved(context.WithoutCancel(ctx), sb.TenantID, sb.ID); rerr != nil {
				s.log.Warn("could not release a reserved pool sandbox; its reservation lapses on its own", "sandbox", sb.ID, "error", rerr)
			}
			existing, err := s.store.sandboxByKey(ctx, pool.TenantID, *in.key)
			if errors.Is(err, errNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			return &existing, nil
		default:
			return nil, err
		}
	}
}

// wake nudges the pool reconciler, waking the control plane if it is
// dormant.
func (s *Server) wake() {
	s.dorm.touch()
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// finishCreate turns an accepted sandbox into the response. Unless noWait is
// set it first waits for creation to settle: on done when this call started
// the work, otherwise by watching the row, which also works when the work
// runs on another replica.
func (a sandboxAPI) finishCreate(ctx context.Context, sb sandboxRow, done <-chan struct{}, noWait bool) (*connect.Response[farstarv1.CreateSandboxResponse], error) {
	s := a.s
	if !noWait && !sb.settled() {
		var err error
		if sb, err = s.awaitSettled(ctx, sb, done); err != nil {
			return nil, err
		}
	}
	if sb.State == stateFailed {
		return nil, connect.NewError(codeForKind(sb.ErrorKind), fmt.Errorf("sandbox %s could not be created: %s", sb.ID, sb.Error))
	}
	msg, err := s.sandboxWithAttempts(ctx, &sb)
	if err != nil {
		return nil, err
	}
	out := &farstarv1.CreateSandboxResponse{Sandbox: msg}
	// A sandbox that is gone or past its expiry (deleted while it was being
	// created, or a retry with the key of one deleted since) is reported as
	// it is, but gets no token.
	if sb.State == stateDeleted {
		return connect.NewResponse(out), nil
	}
	expires, err := s.userTokenExpiry(&sb, s.tune.userTokenTTL)
	if err != nil {
		return connect.NewResponse(out), nil
	}
	tok, err := s.signToken(sb.TenantID, sb.ID, expires, token.ScopeExec, token.ScopeFiles, token.ScopePorts)
	if err != nil {
		return nil, err
	}
	out.Token, out.TokenExpiresAt = tok, timestamppb.New(expires)
	return connect.NewResponse(out), nil
}

// awaitSettled waits until the sandbox is no longer PENDING or PROVISIONING.
func (s *Server) awaitSettled(ctx context.Context, sb sandboxRow, done <-chan struct{}) (sandboxRow, error) {
	t := time.NewTicker(s.tune.idempotencyPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return sb, ctx.Err()
		case <-done:
			// A nil channel never fires; a closed one means this call's
			// own work finished. It normally settled the row; when it could
			// not (the database failed), keep watching the row, which the
			// reconciler settles.
			done = nil
			cur, err := s.store.sandboxAny(ctx, sb.TenantID, sb.ID)
			if err != nil {
				return sb, err
			}
			if cur.settled() {
				return cur, nil
			}
			continue
		case <-t.C:
		}
		cur, err := s.store.sandboxAny(ctx, sb.TenantID, sb.ID)
		if err != nil {
			return sb, err
		}
		if cur.settled() {
			return cur, nil
		}
	}
}

// GetSandbox implements farstar.v1.SandboxService.
func (a sandboxAPI) GetSandbox(ctx context.Context, req *connect.Request[farstarv1.GetSandboxRequest]) (*connect.Response[farstarv1.GetSandboxResponse], error) {
	sb, err := a.s.visibleSandbox(ctx, tenantFrom(ctx), req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	msg, err := a.s.sandboxWithAttempts(ctx, &sb)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.GetSandboxResponse{Sandbox: msg}), nil
}

func encodeCursor(c pageCursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.CreatedAt.UnixMicro(), 10) + ":" + c.ID))
}

func decodeCursor(tok string) (*pageCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return nil, err
	}
	micros, id, ok := strings.Cut(string(raw), ":")
	n, err := strconv.ParseInt(micros, 10, 64)
	if !ok || err != nil {
		return nil, errors.New("malformed")
	}
	return &pageCursor{CreatedAt: time.UnixMicro(n), ID: id}, nil
}

// ListSandboxes implements farstar.v1.SandboxService.
func (a sandboxAPI) ListSandboxes(ctx context.Context, req *connect.Request[farstarv1.ListSandboxesRequest]) (*connect.Response[farstarv1.ListSandboxesResponse], error) {
	s, tenant, m := a.s, tenantFrom(ctx), req.Msg
	if err := validateLabels(m.GetLabels()); err != nil {
		return nil, err
	}
	size := int(m.GetPageSize())
	switch {
	case size < 0:
		return nil, invalidArgument("page_size must not be negative")
	case size == 0:
		size = defaultPageSize
	case size > maxPageSize:
		size = maxPageSize
	}
	var after *pageCursor
	if tok := m.GetPageToken(); tok != "" {
		var err error
		if after, err = decodeCursor(tok); err != nil {
			return nil, invalidArgument("page_token is not valid")
		}
	}
	rows, err := s.store.listSandboxes(ctx, tenant, m.GetLabels(), m.GetIncludeTerminated(), after, size+1)
	if err != nil {
		return nil, err
	}
	out := &farstarv1.ListSandboxesResponse{}
	if len(rows) > size {
		rows = rows[:size]
		last := rows[size-1]
		out.NextPageToken = encodeCursor(pageCursor{CreatedAt: last.CreatedAt, ID: last.ID})
	}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	attempts, err := s.store.attempts(ctx, tenant, ids)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		out.Sandboxes = append(out.Sandboxes, s.sandboxProto(&rows[i], attempts[rows[i].ID]))
	}
	return connect.NewResponse(out), nil
}

// DeleteSandbox implements farstar.v1.SandboxService. The sandbox is marked
// DELETED and its provider delete queued in one transaction, then the delete
// is attempted right away. If the provider refuses, the call fails with
// UNAVAILABLE while the delete stays queued; calling again retries it.
func (a sandboxAPI) DeleteSandbox(ctx context.Context, req *connect.Request[farstarv1.DeleteSandboxRequest]) (*connect.Response[farstarv1.DeleteSandboxResponse], error) {
	s, tenant, id := a.s, tenantFrom(ctx), req.Msg.GetId()
	if id == "" {
		return nil, invalidArgument("the sandbox ID is required")
	}
	if _, err := s.store.deleteSandbox(ctx, tenant, id, true, s.tune.cleanupGrace); err != nil {
		if errors.Is(err, errNotFound) {
			return nil, notFound("sandbox %s not found", id)
		}
		return nil, err
	}
	// Finish the provider delete even when the caller goes away.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.tune.deleteTimeout+10*time.Second)
	defer cancel()
	if err := s.cleanupSandbox(cctx, tenant, id); err != nil {
		return nil, unavailable("sandbox %s is marked deleted, but deleting it at the provider failed and will be retried: %v", id, err)
	}
	return connect.NewResponse(&farstarv1.DeleteSandboxResponse{}), nil
}

// withLease runs fn while holding the sandbox's operation lease. fn gets the
// sandbox as it is once the lease is held, so a state checked before taking
// the lease is checked again.
func (s *Server) withLease(ctx context.Context, sb *sandboxRow, fn func(cur sandboxRow) error) error {
	holder, err := s.store.acquireLease(ctx, sb.TenantID, sb.ID, s.tune.opLease)
	if err != nil {
		return err
	}
	if holder == "" {
		return aborted("another operation on sandbox %s is in progress", sb.ID)
	}
	defer func() {
		if err := s.store.releaseLease(context.WithoutCancel(ctx), sb.TenantID, sb.ID, holder); err != nil {
			s.log.Error("could not release sandbox lease", "sandbox", sb.ID, "error", err)
		}
	}()
	cur, err := s.store.sandboxAny(ctx, sb.TenantID, sb.ID)
	if errors.Is(err, errNotFound) {
		return notFound("sandbox %s not found", sb.ID)
	}
	if err != nil {
		return err
	}
	return fn(cur)
}

// changedMeanwhile is the error of a lifecycle call whose sandbox changed
// state while the provider worked on it, for example because it was deleted.
func changedMeanwhile(sb *sandboxRow) error {
	return aborted("sandbox %s is now %s: it changed while the operation ran", sb.ID, sb.State)
}

// capabilityError maps a missing driver capability to FAILED_PRECONDITION
// and everything else to the code of its provider error kind.
func capabilityError(err error) error {
	if errors.Is(err, errUnsupported) {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return providerError(err)
}

// sandboxConnection opens the connection a sandbox was placed on.
func (s *Server) sandboxConnection(ctx context.Context, sb *sandboxRow) (*connHandle, error) {
	conn, err := s.openConnection(ctx, sb.TenantID, sb.ConnectionID)
	if errors.Is(err, errNotFound) {
		return nil, failedPrecondition("the connection of sandbox %s no longer exists", sb.ID)
	}
	if err != nil {
		return nil, providerError(err)
	}
	return conn, nil
}

// StopSandbox implements farstar.v1.SandboxService.
func (a sandboxAPI) StopSandbox(ctx context.Context, req *connect.Request[farstarv1.StopSandboxRequest]) (*connect.Response[farstarv1.StopSandboxResponse], error) {
	s, tenant := a.s, tenantFrom(ctx)
	sb, err := s.visibleSandbox(ctx, tenant, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	switch sb.State {
	case stateStopped:
	case stateRunning:
		if sb, err = s.stopRunning(ctx, sb, stopByUser); err != nil {
			return nil, err
		}
	default:
		return nil, failedPrecondition("sandbox %s is %s; only a running sandbox can be stopped", sb.ID, sb.State)
	}
	msg, err := s.sandboxWithAttempts(ctx, &sb)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.StopSandboxResponse{Sandbox: msg}), nil
}

// StartSandbox implements farstar.v1.SandboxService. The sandbox stays
// STOPPED until its agent is connected again; a start that fails half-way
// leaves it STOPPED and can be retried.
func (a sandboxAPI) StartSandbox(ctx context.Context, req *connect.Request[farstarv1.StartSandboxRequest]) (*connect.Response[farstarv1.StartSandboxResponse], error) {
	s, tenant := a.s, tenantFrom(ctx)
	sb, err := s.visibleSandbox(ctx, tenant, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	switch sb.State {
	case stateRunning:
	case stateStopped:
		if sb, err = s.startStopped(ctx, sb); err != nil {
			return nil, err
		}
	default:
		return nil, failedPrecondition("sandbox %s is %s; only a stopped sandbox can be started", sb.ID, sb.State)
	}
	msg, err := s.sandboxWithAttempts(ctx, &sb)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.StartSandboxResponse{Sandbox: msg}), nil
}

// Why a sandbox was stopped, as recorded on its sessions.
const (
	stopByUser = "user"
	stopByIdle = "idle"
)

// stopRunning stops a RUNNING sandbox at its provider and marks it STOPPED,
// holding the operation lease. reason is recorded on the sandbox's sessions.
func (s *Server) stopRunning(ctx context.Context, sb sandboxRow, reason string) (sandboxRow, error) {
	conn, err := s.sandboxConnection(ctx, &sb)
	if err != nil {
		return sb, err
	}
	if _, err := conn.stopper("stop"); err != nil {
		return sb, capabilityError(err)
	}
	err = s.withLease(ctx, &sb, func(cur sandboxRow) error {
		sb = cur
		switch sb.State {
		case stateRunning:
		case stateStopped:
			return nil // stopped meanwhile: nothing left to do
		default:
			return failedPrecondition("sandbox %s is %s; only a running sandbox can be stopped", sb.ID, sb.State)
		}
		if err := conn.stop(ctx, sb.ProviderSandboxID); err != nil {
			return capabilityError(err)
		}
		bg := context.WithoutCancel(ctx)
		next, applied, err := s.store.stopSandbox(bg, sb.TenantID, sb.ID)
		if err != nil {
			return err
		}
		sb = next
		if !applied {
			return changedMeanwhile(&sb)
		}
		return s.store.setSessionStopReason(bg, sb.TenantID, sb.ID, reason)
	})
	return sb, err
}

// startStopped starts a STOPPED sandbox at its provider, starts its agent
// again with a fresh token and marks it RUNNING, holding the operation lease.
// A start that fails half-way leaves it STOPPED and can be retried.
func (s *Server) startStopped(ctx context.Context, sb sandboxRow) (sandboxRow, error) {
	tenant := sb.TenantID
	conn, err := s.sandboxConnection(ctx, &sb)
	if err != nil {
		return sb, err
	}
	if _, err := conn.stopper("start"); err != nil {
		return sb, capabilityError(err)
	}
	// Before the provider is asked: a start that went over the limit would
	// have to be stopped again. Concurrent starts can pass together.
	if err := s.checkLimit(ctx, s.store.db, tenant, LimitRunningSandboxes); err != nil {
		return sb, err
	}
	caCert, err := s.store.grantCACert(ctx, tenant, sb.ID)
	if err != nil && !errors.Is(err, errNotFound) {
		return sb, err
	}
	err = s.withLease(ctx, &sb, func(cur sandboxRow) error {
		sb = cur
		switch sb.State {
		case stateStopped:
		case stateRunning:
			return nil // started meanwhile: nothing left to do
		default:
			return failedPrecondition("sandbox %s is %s; only a stopped sandbox can be started", sb.ID, sb.State)
		}
		if err := conn.start(ctx, sb.ProviderSandboxID); err != nil {
			return capabilityError(err)
		}
		// The agent does not survive a stop, and the token it had may
		// have expired meanwhile: start it again with a fresh one.
		tokenExpiry := s.agentTokenExpiry(&sb)
		err := s.bootstrap(ctx, conn, bootstrapInput{
			tenant: tenant, sandboxID: sb.ID, providerSandboxID: sb.ProviderSandboxID,
			tokenExpiry: tokenExpiry, caCert: caCert,
		})
		if err != nil {
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.tune.stopTimeout)
			defer cancel()
			if serr := conn.stop(sctx, sb.ProviderSandboxID); serr != nil {
				s.log.Warn("could not stop a sandbox again after a failed start", "sandbox", sb.ID, "error", serr)
			}
			return unavailable("sandbox %s was started but its agent did not come back, so it was stopped again: %v", sb.ID, err)
		}
		bg := context.WithoutCancel(ctx)
		next, applied, err := s.store.restartSandbox(bg, tenant, sb.ID, tokenExpiry)
		if err != nil {
			return err
		}
		sb = next
		if !applied {
			// Deleted or failed while it was starting; that transition
			// queued the provider delete.
			return changedMeanwhile(&sb)
		}
		return s.store.setSessionStopReason(bg, tenant, sb.ID, "")
	})
	return sb, err
}

// userScopes are the scopes CreateSandboxToken may hand out.
var userScopes = []string{token.ScopeExec, token.ScopeFiles, token.ScopePorts, token.ScopeDesktop, token.ScopeDesktopView}

// userTokenExpiry is when a user token issued now for the sandbox expires:
// after ttl, but never after the sandbox itself. A sandbox that has already
// expired gets no token.
func (s *Server) userTokenExpiry(sb *sandboxRow, ttl time.Duration) (time.Time, error) {
	expires := time.Now().Add(ttl)
	if sb.ExpiresAt != nil {
		if !sb.ExpiresAt.After(time.Now()) {
			return time.Time{}, failedPrecondition("sandbox %s has expired", sb.ID)
		}
		if sb.ExpiresAt.Before(expires) {
			expires = *sb.ExpiresAt
		}
	}
	return expires, nil
}

// CreateSandboxToken implements farstar.v1.SandboxService.
func (a sandboxAPI) CreateSandboxToken(ctx context.Context, req *connect.Request[farstarv1.CreateSandboxTokenRequest]) (*connect.Response[farstarv1.CreateSandboxTokenResponse], error) {
	s, tenant, m := a.s, tenantFrom(ctx), req.Msg
	sb, err := s.visibleSandbox(ctx, tenant, m.GetSandboxId())
	if err != nil {
		return nil, err
	}
	if sb.State == stateDeleted || sb.State == stateFailed {
		return nil, failedPrecondition("sandbox %s is %s", sb.ID, sb.State)
	}
	var scopes []string
	for _, sc := range m.GetScopes() {
		if !slices.Contains(userScopes, sc) {
			return nil, invalidArgument("scope %q is not one of %s", sc, strings.Join(userScopes, ", "))
		}
		if !slices.Contains(scopes, sc) {
			scopes = append(scopes, sc)
		}
	}
	if len(scopes) == 0 {
		return nil, invalidArgument("at least one scope is required: one of %s", strings.Join(userScopes, ", "))
	}
	ttl, err := validateDuration("ttl", m.GetTtl())
	if err != nil {
		return nil, err
	}
	if ttl == 0 {
		ttl = s.tune.userTokenTTL
	}
	ttl = min(ttl, s.tune.maxTokenTTL)
	expires, err := s.userTokenExpiry(&sb, ttl)
	if err != nil {
		return nil, err
	}
	tok, err := s.signToken(tenant, sb.ID, expires, scopes...)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.CreateSandboxTokenResponse{Token: tok, ExpiresAt: timestamppb.New(expires)}), nil
}

func snapshotProto(sn *snapshotRow) *farstarv1.Snapshot {
	return &farstarv1.Snapshot{
		Id: sn.ID, Name: sn.Name, SandboxId: sn.SandboxID, ConnectionId: sn.ConnectionID, Provider: sn.Provider,
		IncludesMemory: sn.IncludesMemory, CreatedAt: timestamppb.New(sn.CreatedAt),
	}
}

// CreateSnapshot implements farstar.v1.SandboxService.
func (a sandboxAPI) CreateSnapshot(ctx context.Context, req *connect.Request[farstarv1.CreateSnapshotRequest]) (*connect.Response[farstarv1.CreateSnapshotResponse], error) {
	s, tenant, m := a.s, tenantFrom(ctx), req.Msg
	sb, err := s.visibleSandbox(ctx, tenant, m.GetSandboxId())
	if err != nil {
		return nil, err
	}
	if sb.State != stateRunning && sb.State != stateStopped {
		return nil, failedPrecondition("sandbox %s is %s; only a running or stopped sandbox can be snapshotted", sb.ID, sb.State)
	}
	snap := snapshotRow{ID: newID("snp"), TenantID: tenant, Name: m.GetName(), SandboxID: sb.ID}
	if snap.Name == "" {
		snap.Name = snap.ID
	}
	if len(snap.Name) > maxLabelValue || hasNUL(snap.Name) {
		return nil, invalidArgument("the snapshot name is too long or contains NUL")
	}
	conn, err := s.sandboxConnection(ctx, &sb)
	if err != nil {
		return nil, err
	}
	if _, err := conn.snapshotter(); err != nil {
		return nil, capabilityError(err)
	}
	snap.ConnectionID, snap.Provider = conn.row.ID, conn.row.Provider
	snap.IncludesMemory = conn.drv.Capabilities().MemorySnapshot

	err = s.withLease(ctx, &sb, func(cur sandboxRow) error {
		if cur.State != stateRunning && cur.State != stateStopped {
			return failedPrecondition("sandbox %s is %s; only a running or stopped sandbox can be snapshotted", cur.ID, cur.State)
		}
		ref, err := conn.snapshot(ctx, sb.ProviderSandboxID, snap.Name)
		if err != nil {
			return capabilityError(err)
		}
		snap.ProviderRef = ref
		bg := context.WithoutCancel(ctx)
		if snap, err = s.store.insertSnapshot(bg, snap); err != nil {
			// Do not keep a provider snapshot nobody can see.
			if derr := conn.deleteSnapshot(bg, ref); derr != nil {
				s.log.Error("could not delete an unrecorded snapshot", "connection", conn.row.ID, "snapshot_ref", ref, "error", derr)
			}
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.CreateSnapshotResponse{Snapshot: snapshotProto(&snap)}), nil
}

// ListSnapshots implements farstar.v1.SandboxService.
func (a sandboxAPI) ListSnapshots(ctx context.Context, _ *connect.Request[farstarv1.ListSnapshotsRequest]) (*connect.Response[farstarv1.ListSnapshotsResponse], error) {
	rows, err := a.s.store.listSnapshots(ctx, tenantFrom(ctx))
	if err != nil {
		return nil, err
	}
	out := &farstarv1.ListSnapshotsResponse{}
	for i := range rows {
		out.Snapshots = append(out.Snapshots, snapshotProto(&rows[i]))
	}
	return connect.NewResponse(out), nil
}

// DeleteSnapshot implements farstar.v1.SandboxService. The snapshot is
// deleted at the provider first; the row goes only when that worked.
func (a sandboxAPI) DeleteSnapshot(ctx context.Context, req *connect.Request[farstarv1.DeleteSnapshotRequest]) (*connect.Response[farstarv1.DeleteSnapshotResponse], error) {
	s, tenant, id := a.s, tenantFrom(ctx), req.Msg.GetId()
	snap, err := s.store.snapshot(ctx, tenant, id)
	if errors.Is(err, errNotFound) {
		return nil, notFound("snapshot %s not found", id)
	}
	if err != nil {
		return nil, err
	}
	if env, err := s.store.environmentBySnapshot(ctx, tenant, snap.ID); err == nil {
		return nil, failedPrecondition("snapshot %s belongs to environment %q; delete the environment instead", snap.ID, env.Name)
	} else if !errors.Is(err, errNotFound) {
		return nil, err
	}
	conn, err := s.openConnection(ctx, tenant, snap.ConnectionID)
	if err != nil {
		return nil, providerError(err)
	}
	if err := conn.deleteSnapshot(ctx, snap.ProviderRef); err != nil {
		return nil, capabilityError(err)
	}
	if err := s.store.deleteSnapshot(context.WithoutCancel(ctx), tenant, id); err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.DeleteSnapshotResponse{}), nil
}
