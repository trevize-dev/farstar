package control

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/token"
)

// defaultSessionAutoStop is a session's auto_stop_after when the request
// leaves it unset.
const defaultSessionAutoStop = 30 * time.Minute

const (
	maxToolConfig      = 64
	maxToolConfigValue = 4096
	maxSessionField    = 1024
)

// ---------------------------------------------------------------------------
// Store
// ---------------------------------------------------------------------------

type sessionRow struct {
	ID              string
	TenantID        string
	Name            string
	SandboxID       string
	Tool            string
	ToolConfig      map[string]string
	Repo            string
	RepoPath        string
	Host            string
	BaseBranch      string
	BaseCommit      string
	Directory       string
	Branch          string
	Environment     string
	AutoStopSeconds int64
	StopReason      string
	EndedAt         *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

const sessionCols = `id, tenant_id, name, sandbox_id, tool, tool_config, repo, repo_path, host, base_branch, base_commit,
	directory, branch, environment, auto_stop_seconds, stop_reason, ended_at, created_at, updated_at`

func scanSession(row pgx.Row) (sessionRow, error) {
	var s sessionRow
	err := row.Scan(&s.ID, &s.TenantID, &s.Name, &s.SandboxID, &s.Tool, &s.ToolConfig, &s.Repo, &s.RepoPath, &s.Host,
		&s.BaseBranch, &s.BaseCommit, &s.Directory, &s.Branch, &s.Environment, &s.AutoStopSeconds, &s.StopReason,
		&s.EndedAt, &s.CreatedAt, &s.UpdatedAt)
	return s, noRows(err)
}

func collectSessions(rows pgx.Rows, err error) ([]sessionRow, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (sessionRow, error) { return scanSession(r) })
}

func (st *store) insertSession(ctx context.Context, s sessionRow) (sessionRow, error) {
	if s.ToolConfig == nil {
		s.ToolConfig = map[string]string{}
	}
	return scanSession(st.db.QueryRow(ctx, `
		INSERT INTO sessions (id, tenant_id, name, sandbox_id, tool, tool_config, repo, repo_path, host, base_branch, base_commit,
		    directory, branch, environment, auto_stop_seconds)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		RETURNING `+sessionCols,
		s.ID, s.TenantID, s.Name, s.SandboxID, s.Tool, s.ToolConfig, s.Repo, s.RepoPath, s.Host, s.BaseBranch, s.BaseCommit,
		s.Directory, s.Branch, s.Environment, s.AutoStopSeconds))
}

// session finds a session by ID, or by the name of one that has not ended.
func (st *store) session(ctx context.Context, tenant, idOrName string) (sessionRow, error) {
	return scanSession(st.db.QueryRow(ctx, `
		SELECT `+sessionCols+` FROM sessions
		WHERE tenant_id = $1 AND (id = $2 OR (name = $2 AND ended_at IS NULL))
		ORDER BY (id = $2) DESC LIMIT 1`, tenant, idOrName))
}

func (st *store) listSessions(ctx context.Context, tenant string, includeEnded bool, repo, tool string) ([]sessionRow, error) {
	return collectSessions(st.db.Query(ctx, `
		SELECT `+sessionCols+` FROM sessions
		WHERE tenant_id = $1 AND ($2 OR ended_at IS NULL) AND ($3 = '' OR repo = $3) AND ($4 = '' OR tool = $4)
		ORDER BY created_at DESC, id DESC LIMIT 500`, tenant, includeEnded, repo, tool))
}

// sessionUpdate holds the fields UpdateSession may change; nil leaves one
// alone.
type sessionUpdate struct {
	toolConfig map[string]string
	branch     *string
	directory  *string
	autoStop   *int64
	baseCommit *string
}

func (st *store) updateSession(ctx context.Context, tenant, id string, u sessionUpdate) (row sessionRow, err error) {
	err = st.tx(ctx, func(tx pgx.Tx) error {
		row, err = scanSession(tx.QueryRow(ctx, `SELECT `+sessionCols+` FROM sessions WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenant, id))
		if err != nil {
			return err
		}
		cfg := maps.Clone(row.ToolConfig)
		if cfg == nil {
			cfg = map[string]string{}
		}
		for k, v := range u.toolConfig {
			if v == "" {
				delete(cfg, k)
			} else {
				cfg[k] = v
			}
		}
		if len(cfg) > maxToolConfig {
			return invalidArgument("tool_config may hold at most %d keys", maxToolConfig)
		}
		row.ToolConfig = cfg
		if u.branch != nil {
			row.Branch = *u.branch
		}
		if u.directory != nil {
			row.Directory = *u.directory
		}
		if u.autoStop != nil {
			row.AutoStopSeconds = *u.autoStop
		}
		if u.baseCommit != nil {
			row.BaseCommit = *u.baseCommit
		}
		row, err = scanSession(tx.QueryRow(ctx, `
			UPDATE sessions SET tool_config = $3, branch = $4, directory = $5, auto_stop_seconds = $6, base_commit = $7, updated_at = now()
			WHERE tenant_id = $1 AND id = $2 RETURNING `+sessionCols,
			tenant, id, row.ToolConfig, row.Branch, row.Directory, row.AutoStopSeconds, row.BaseCommit))
		return err
	})
	return row, err
}

func (st *store) endSession(ctx context.Context, tenant, id string) (sessionRow, error) {
	return scanSession(st.db.QueryRow(ctx, `
		UPDATE sessions SET ended_at = COALESCE(ended_at, now()), updated_at = now()
		WHERE tenant_id = $1 AND id = $2 RETURNING `+sessionCols, tenant, id))
}

// setSessionStopReason records why the sessions of a sandbox are stopped.
func (st *store) setSessionStopReason(ctx context.Context, tenant, sandboxID, reason string) error {
	_, err := st.db.Exec(ctx, `
		UPDATE sessions SET stop_reason = $3, updated_at = now()
		WHERE tenant_id = $1 AND sandbox_id = $2 AND ended_at IS NULL`, tenant, sandboxID, reason)
	return err
}

// sandboxActivity is what the idle reconciler last recorded for a sandbox.
type sandboxActivity struct {
	LastActiveAt *time.Time
	Busy         bool
	Reasons      []string
	CheckedAt    *time.Time
}

func (st *store) activities(ctx context.Context, tenant string, ids []string) (map[string]sandboxActivity, error) {
	out := map[string]sandboxActivity{}
	rows, err := st.db.Query(ctx, `
		SELECT id, last_active_at, activity_busy, activity_reasons, activity_checked_at
		FROM sandboxes WHERE tenant_id = $1 AND id = ANY($2)`, tenant, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var a sandboxActivity
		if err := rows.Scan(&id, &a.LastActiveAt, &a.Busy, &a.Reasons, &a.CheckedAt); err != nil {
			return nil, err
		}
		out[id] = a
	}
	return out, rows.Err()
}

func (st *store) recordActivity(ctx context.Context, tenant, id string, busy bool, reasons []string, lastActive time.Time) error {
	if reasons == nil {
		reasons = []string{}
	}
	_, err := st.db.Exec(ctx, `
		UPDATE sandboxes SET activity_busy = $3, activity_reasons = $4, last_active_at = $5, activity_checked_at = now()
		WHERE tenant_id = $1 AND id = $2`, tenant, id, busy, reasons, lastActive)
	return err
}

// idleCandidate is a running sandbox with a session that wants it stopped
// when idle.
type idleCandidate struct {
	sb       sandboxRow
	autoStop time.Duration
}

// claimIdleChecks hands out RUNNING sandboxes with an open session that has
// auto-stop enabled and that were not checked within every, and stamps them
// so other replicas skip them. A sandbox shared by sessions is only stopped
// when none of them says never, after the longest of their timeouts.
func (st *store) claimIdleChecks(ctx context.Context, every time.Duration, limit int) ([]idleCandidate, error) {
	rows, err := collectSandboxes(st.db.Query(ctx, `
		UPDATE sandboxes SET activity_checked_at = now()
		WHERE id IN (
		    SELECT s.id FROM sandboxes s
		    WHERE s.state = 'running'
		      AND EXISTS (SELECT 1 FROM sessions e WHERE e.sandbox_id = s.id AND e.ended_at IS NULL AND e.auto_stop_seconds > 0)
		      AND NOT EXISTS (SELECT 1 FROM sessions e WHERE e.sandbox_id = s.id AND e.ended_at IS NULL AND e.auto_stop_seconds = 0)
		      AND (s.activity_checked_at IS NULL OR s.activity_checked_at < now() - make_interval(secs => $1))
		    ORDER BY s.activity_checked_at NULLS FIRST LIMIT $2 FOR UPDATE OF s SKIP LOCKED)
		RETURNING `+sandboxCols, every.Seconds(), limit))
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	limits := map[string]int64{}
	r, err := st.db.Query(ctx, `
		SELECT sandbox_id, max(auto_stop_seconds) FROM sessions
		WHERE sandbox_id = ANY($1) AND ended_at IS NULL GROUP BY sandbox_id`, ids)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	for r.Next() {
		var id string
		var secs int64
		if err := r.Scan(&id, &secs); err != nil {
			return nil, err
		}
		limits[id] = secs
	}
	if err := r.Err(); err != nil {
		return nil, err
	}
	out := make([]idleCandidate, 0, len(rows))
	for _, sb := range rows {
		if secs := limits[sb.ID]; secs > 0 {
			out = append(out, idleCandidate{sb: sb, autoStop: time.Duration(secs) * time.Second})
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Idle stop
// ---------------------------------------------------------------------------

// stopIdle asks the agents of sandboxes with auto-stop sessions what is going
// on, records it, and stops those that were idle for longer than their
// sessions allow. A sandbox whose agent cannot be asked is left alone (the
// liveness check deals with lost sandboxes), and one on a provider that
// cannot stop keeps running: nothing is ever deleted for being idle.
func (s *Server) stopIdle(ctx context.Context) error {
	cands, err := s.store.claimIdleChecks(ctx, s.tune.idleCheckEvery, reconcileBatch)
	if err != nil {
		return err
	}
	each(cands, func(c idleCandidate) {
		sb := c.sb
		rc, err := s.relayClient(sb.TenantID, sb.ID, time.Minute)
		if err != nil {
			return
		}
		actx, cancel := context.WithTimeout(ctx, 15*time.Second)
		act, err := rc.Activity(actx)
		cancel()
		if err != nil {
			s.log.Debug("could not ask the agent about activity", "sandbox", sb.ID, "error", err)
			return
		}
		idle := time.Duration(act.IdleSeconds) * time.Second
		lastActive := time.Now().Add(-idle)
		if err := s.store.recordActivity(ctx, sb.TenantID, sb.ID, act.Busy, act.Reasons, lastActive); err != nil {
			s.log.Error("could not record sandbox activity", "sandbox", sb.ID, "error", err)
			return
		}
		if act.Busy || idle < c.autoStop {
			return
		}
		conn, err := s.openConnection(ctx, sb.TenantID, sb.ConnectionID)
		if err != nil {
			return
		}
		if _, err := conn.stopper("stop"); err != nil {
			// Shown on the session as can_stop=false.
			return
		}
		if _, err := s.stopRunning(ctx, sb, stopByIdle); err != nil {
			s.log.Warn("could not stop idle sandbox", "sandbox", sb.ID, "tenant", sb.TenantID, "error", err)
			return
		}
		s.log.Info("stopped idle sandbox", "sandbox", sb.ID, "tenant", sb.TenantID, "idle", idle.Round(time.Second))
	})
	return nil
}

// ---------------------------------------------------------------------------
// API
// ---------------------------------------------------------------------------

// sessionAPI implements farstar.v1.SessionService.
type sessionAPI struct{ s *Server }

func sessionState(sess *sessionRow, sbState string) farstarv1.SessionState {
	if sess.EndedAt != nil {
		return farstarv1.SessionState_SESSION_STATE_ENDED
	}
	switch sbState {
	case statePending, stateProvisioning:
		return farstarv1.SessionState_SESSION_STATE_STARTING
	case stateRunning:
		return farstarv1.SessionState_SESSION_STATE_RUNNING
	case stateStopped:
		return farstarv1.SessionState_SESSION_STATE_STOPPED
	}
	return farstarv1.SessionState_SESSION_STATE_LOST
}

// sessionProtos builds API messages, loading the sandboxes they need.
func (s *Server) sessionProtos(ctx context.Context, tenant string, rows []sessionRow) ([]*farstarv1.Session, error) {
	ids := make([]string, 0, len(rows))
	for i := range rows {
		ids = append(ids, rows[i].SandboxID)
	}
	sandboxes := map[string]sandboxRow{}
	if len(ids) > 0 {
		sbs, err := collectSandboxes(s.store.db.Query(ctx, `SELECT `+sandboxCols+` FROM sandboxes WHERE tenant_id = $1 AND id = ANY($2)`, tenant, ids))
		if err != nil {
			return nil, err
		}
		for _, sb := range sbs {
			sandboxes[sb.ID] = sb
		}
	}
	acts, err := s.store.activities(ctx, tenant, ids)
	if err != nil {
		return nil, err
	}
	canStop := map[string]bool{}
	out := make([]*farstarv1.Session, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		sb, ok := sandboxes[r.SandboxID]
		state := stateDeleted
		if ok {
			state = sb.State
		}
		msg := &farstarv1.Session{
			Id: r.ID, Name: r.Name, State: sessionState(r, state), SandboxId: r.SandboxID, SandboxState: stateProto[state],
			Tool: r.Tool, ToolConfig: r.ToolConfig, Directory: r.Directory, Branch: r.Branch, Environment: r.Environment,
			Source: &farstarv1.SessionSource{
				Repo: r.Repo, RepoPath: r.RepoPath, Host: r.Host, BaseBranch: r.BaseBranch, BaseCommit: r.BaseCommit,
			},
			AutoStopAfter: durationpb.New(time.Duration(r.AutoStopSeconds) * time.Second),
			StopReason:    r.StopReason,
			ConnectionId:  sb.ConnectionID,
			Provider:      sb.Provider,
			CreatedAt:     timestamppb.New(r.CreatedAt),
			UpdatedAt:     timestamppb.New(r.UpdatedAt),
			EndedAt:       timestampOrNil(r.EndedAt),
		}
		if sb.State != stateStopped {
			msg.StopReason = ""
		}
		if a, ok := acts[r.SandboxID]; ok && a.CheckedAt != nil {
			msg.Activity = &farstarv1.SessionActivity{
				Busy: a.Busy, Reasons: a.Reasons, LastActiveAt: timestampOrNil(a.LastActiveAt), CheckedAt: timestampOrNil(a.CheckedAt),
			}
		}
		if sb.ConnectionID != "" {
			v, seen := canStop[sb.ConnectionID]
			if !seen {
				if conn, err := s.openConnection(ctx, tenant, sb.ConnectionID); err == nil {
					_, serr := conn.stopper("stop")
					v = serr == nil
				}
				canStop[sb.ConnectionID] = v
			}
			msg.CanStop = v
		}
		out = append(out, msg)
	}
	return out, nil
}

func (s *Server) sessionProto(ctx context.Context, r sessionRow) (*farstarv1.Session, error) {
	out, err := s.sessionProtos(ctx, r.TenantID, []sessionRow{r})
	if err != nil {
		return nil, err
	}
	return out[0], nil
}

func (s *Server) lookupSession(ctx context.Context, tenant, ref string) (sessionRow, error) {
	if ref == "" {
		return sessionRow{}, invalidArgument("the session ID or name is required")
	}
	r, err := s.store.session(ctx, tenant, ref)
	if errors.Is(err, errNotFound) {
		return r, notFound("session %q not found", ref)
	}
	return r, err
}

func validateToolConfig(m map[string]string) error {
	if len(m) > maxToolConfig {
		return invalidArgument("tool_config may hold at most %d keys", maxToolConfig)
	}
	for k, v := range m {
		if k == "" || len(k) > maxLabelKey || len(v) > maxToolConfigValue || hasNUL(k) || hasNUL(v) {
			return invalidArgument("tool_config %q: keys are 1-%d and values 0-%d characters, without NUL", k, maxLabelKey, maxToolConfigValue)
		}
	}
	return nil
}

func validateSessionText(fields map[string]string) error {
	for name, v := range fields {
		if len(v) > maxSessionField || strings.ContainsRune(v, 0) {
			return invalidArgument("%s is too long or contains NUL", name)
		}
	}
	return nil
}

// CreateSession implements farstar.v1.SessionService.
func (a sessionAPI) CreateSession(ctx context.Context, req *connect.Request[farstarv1.CreateSessionRequest]) (*connect.Response[farstarv1.CreateSessionResponse], error) {
	s, tenant, m := a.s, tenantFrom(ctx), req.Msg
	if (m.GetSandboxId() == "") == (m.GetSandbox() == nil) {
		return nil, invalidArgument("exactly one of sandbox_id and sandbox is required")
	}
	name := strings.TrimSpace(m.GetName())
	if name == "" {
		name = "session-" + strings.ToLower(randomText(6))
	}
	if !validName(name) {
		return nil, invalidArgument("session name %q must be 1-63 characters of a-z, A-Z, 0-9, '.', '_' or '-'", name)
	}
	if err := validateToolConfig(m.GetToolConfig()); err != nil {
		return nil, err
	}
	src := m.GetSource()
	if err := validateSessionText(map[string]string{
		"tool": m.GetTool(), "directory": m.GetDirectory(), "branch": m.GetBranch(), "environment": m.GetEnvironment(),
		"source.repo": src.GetRepo(), "source.repo_path": src.GetRepoPath(), "source.host": src.GetHost(),
		"source.base_branch": src.GetBaseBranch(), "source.base_commit": src.GetBaseCommit(),
	}); err != nil {
		return nil, err
	}
	autoStop := defaultSessionAutoStop
	if m.GetAutoStopAfter() != nil {
		var err error
		if autoStop, err = validateDuration("auto_stop_after", m.GetAutoStopAfter()); err != nil {
			return nil, err
		}
	}
	// Fail on a taken name before creating anything.
	if existing, err := s.store.session(ctx, tenant, name); err == nil && existing.EndedAt == nil {
		return nil, alreadyExists("a session named %q exists; attach to it, end it, or pick another name", name)
	}
	if err := s.checkLimit(ctx, s.store.db, tenant, LimitSessions); err != nil {
		return nil, err
	}

	out := &farstarv1.CreateSessionResponse{}
	sandboxID := m.GetSandboxId()
	if sbReq := m.GetSandbox(); sbReq != nil {
		resp, err := sandboxAPI(a).CreateSandbox(ctx, connect.NewRequest(sbReq))
		if err != nil {
			return nil, err
		}
		out.CreatedSandbox, out.Token, out.TokenExpiresAt = resp.Msg.GetSandbox(), resp.Msg.GetToken(), resp.Msg.GetTokenExpiresAt()
		sandboxID = out.CreatedSandbox.GetId()
	} else {
		sb, err := s.visibleSandbox(ctx, tenant, sandboxID)
		if err != nil {
			return nil, err
		}
		if sb.State == stateDeleted || sb.State == stateFailed {
			return nil, failedPrecondition("sandbox %s is %s", sb.ID, sb.State)
		}
		expires := time.Now().Add(s.tune.userTokenTTL)
		tok, err := s.signToken(tenant, sb.ID, expires, token.ScopeExec, token.ScopeFiles, token.ScopePorts)
		if err != nil {
			return nil, err
		}
		out.Token, out.TokenExpiresAt = tok, timestamppb.New(expires)
	}
	row, err := s.store.insertSession(ctx, sessionRow{
		ID: newID("ses"), TenantID: tenant, Name: name, SandboxID: sandboxID, Tool: m.GetTool(), ToolConfig: m.GetToolConfig(),
		Repo: src.GetRepo(), RepoPath: src.GetRepoPath(), Host: src.GetHost(), BaseBranch: src.GetBaseBranch(), BaseCommit: src.GetBaseCommit(),
		Directory: m.GetDirectory(), Branch: m.GetBranch(), Environment: m.GetEnvironment(),
		AutoStopSeconds: int64(autoStop / time.Second),
	})
	if err != nil {
		if out.CreatedSandbox != nil {
			// Do not leave a sandbox behind that no session owns.
			if _, derr := s.store.deleteSandbox(context.WithoutCancel(ctx), tenant, sandboxID, true, s.tune.cleanupGrace); derr == nil {
				s.dropSandbox(context.WithoutCancel(ctx), tenant, sandboxID)
			}
		}
		if isUniqueViolation(err) {
			return nil, alreadyExists("a session named %q exists; attach to it, end it, or pick another name", name)
		}
		return nil, err
	}
	if out.Session, err = s.sessionProto(ctx, row); err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

// GetSession implements farstar.v1.SessionService.
func (a sessionAPI) GetSession(ctx context.Context, req *connect.Request[farstarv1.GetSessionRequest]) (*connect.Response[farstarv1.GetSessionResponse], error) {
	r, err := a.s.lookupSession(ctx, tenantFrom(ctx), req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	msg, err := a.s.sessionProto(ctx, r)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.GetSessionResponse{Session: msg}), nil
}

// ListSessions implements farstar.v1.SessionService.
func (a sessionAPI) ListSessions(ctx context.Context, req *connect.Request[farstarv1.ListSessionsRequest]) (*connect.Response[farstarv1.ListSessionsResponse], error) {
	tenant, m := tenantFrom(ctx), req.Msg
	rows, err := a.s.store.listSessions(ctx, tenant, m.GetIncludeEnded(), m.GetRepo(), m.GetTool())
	if err != nil {
		return nil, err
	}
	msgs, err := a.s.sessionProtos(ctx, tenant, rows)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.ListSessionsResponse{Sessions: msgs}), nil
}

// UpdateSession implements farstar.v1.SessionService.
func (a sessionAPI) UpdateSession(ctx context.Context, req *connect.Request[farstarv1.UpdateSessionRequest]) (*connect.Response[farstarv1.UpdateSessionResponse], error) {
	s, tenant, m := a.s, tenantFrom(ctx), req.Msg
	r, err := s.lookupSession(ctx, tenant, m.GetId())
	if err != nil {
		return nil, err
	}
	if r.EndedAt != nil {
		return nil, failedPrecondition("session %s has ended", r.Name)
	}
	if err := validateToolConfig(m.GetToolConfig()); err != nil {
		return nil, err
	}
	if err := validateSessionText(map[string]string{"branch": m.GetBranch(), "directory": m.GetDirectory(), "base_commit": m.GetBaseCommit()}); err != nil {
		return nil, err
	}
	u := sessionUpdate{toolConfig: m.GetToolConfig()}
	if m.Branch != nil {
		u.branch = m.Branch
	}
	if m.Directory != nil {
		u.directory = m.Directory
	}
	if m.BaseCommit != nil {
		u.baseCommit = m.BaseCommit
	}
	if m.GetAutoStopAfter() != nil {
		d, err := validateDuration("auto_stop_after", m.GetAutoStopAfter())
		if err != nil {
			return nil, err
		}
		secs := int64(d / time.Second)
		u.autoStop = &secs
	}
	row, err := s.store.updateSession(ctx, tenant, r.ID, u)
	if err != nil {
		return nil, err
	}
	msg, err := s.sessionProto(ctx, row)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.UpdateSessionResponse{Session: msg}), nil
}

// ResumeSession implements farstar.v1.SessionService.
func (a sessionAPI) ResumeSession(ctx context.Context, req *connect.Request[farstarv1.ResumeSessionRequest]) (*connect.Response[farstarv1.ResumeSessionResponse], error) {
	s, tenant := a.s, tenantFrom(ctx)
	r, err := s.lookupSession(ctx, tenant, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	if r.EndedAt != nil {
		return nil, failedPrecondition("session %s has ended", r.Name)
	}
	sb, err := s.store.sandbox(ctx, tenant, r.SandboxID)
	if errors.Is(err, errNotFound) {
		return nil, failedPrecondition("the sandbox of session %s no longer exists", r.Name)
	}
	if err != nil {
		return nil, err
	}
	out := &farstarv1.ResumeSessionResponse{}
	switch sb.State {
	case stateRunning:
	case stateStopped:
		if sb, err = s.startStopped(ctx, sb); err != nil {
			return nil, err
		}
		out.Started = true
	case statePending, stateProvisioning:
		if sb, err = s.awaitSettled(ctx, sb, nil); err != nil {
			return nil, err
		}
		if sb.State != stateRunning {
			return nil, failedPrecondition("the sandbox of session %s is %s: %s", r.Name, sb.State, sb.Error)
		}
	default:
		return nil, failedPrecondition("the sandbox of session %s is %s; end the session", r.Name, sb.State)
	}
	expires := time.Now().Add(s.tune.userTokenTTL)
	tok, err := s.signToken(tenant, sb.ID, expires, token.ScopeExec, token.ScopeFiles, token.ScopePorts)
	if err != nil {
		return nil, err
	}
	out.Token, out.TokenExpiresAt = tok, timestamppb.New(expires)
	if r, err = s.store.session(ctx, tenant, r.ID); err != nil {
		return nil, err
	}
	if out.Session, err = s.sessionProto(ctx, r); err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

// EndSession implements farstar.v1.SessionService.
func (a sessionAPI) EndSession(ctx context.Context, req *connect.Request[farstarv1.EndSessionRequest]) (*connect.Response[farstarv1.EndSessionResponse], error) {
	s, tenant := a.s, tenantFrom(ctx)
	r, err := s.lookupSession(ctx, tenant, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	if !req.Msg.GetKeepSandbox() {
		if _, err := s.store.deleteSandbox(ctx, tenant, r.SandboxID, true, s.tune.cleanupGrace); err != nil && !errors.Is(err, errNotFound) {
			return nil, err
		}
	}
	if r, err = s.store.endSession(ctx, tenant, r.ID); err != nil {
		return nil, err
	}
	if !req.Msg.GetKeepSandbox() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.tune.deleteTimeout+10*time.Second)
		defer cancel()
		if err := s.cleanupSandbox(cctx, tenant, r.SandboxID); err != nil {
			return nil, unavailable("session %s ended and sandbox %s is marked deleted, but deleting it at the provider failed and will be retried: %v", r.Name, r.SandboxID, err)
		}
	}
	msg, err := s.sessionProto(ctx, r)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.EndSessionResponse{Session: msg}), nil
}
