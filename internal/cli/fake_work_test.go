package cli

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/gen/farstar/v1/farstarv1connect"
	"farstar.sh/farstar/internal/token"
)

// fakeWork is an in-memory SessionService and EnvironmentService on top of
// the fake control plane. Every session's sandbox is the harness's one
// sandbox.
type fakeWork struct {
	farstarv1connect.UnimplementedSessionServiceHandler
	farstarv1connect.UnimplementedEnvironmentServiceHandler

	cp *fakeControlPlane

	mu       sync.Mutex
	sessions []*farstarv1.Session
	envs     map[string]*farstarv1.Environment
	puts     []*farstarv1.PutEnvironmentRequest
	ended    []*farstarv1.EndSessionRequest
	resumes  int
	canStop  bool
	seq      int
}

func newFakeWork(cp *fakeControlPlane) *fakeWork {
	return &fakeWork{cp: cp, envs: map[string]*farstarv1.Environment{}, canStop: true}
}

func (w *fakeWork) find(ref string) *farstarv1.Session {
	for _, s := range w.sessions {
		if s.GetId() == ref || (s.GetName() == ref && s.GetState() != farstarv1.SessionState_SESSION_STATE_ENDED) {
			return s
		}
	}
	return nil
}

func (w *fakeWork) refresh(s *farstarv1.Session) *farstarv1.Session {
	if s.GetState() == farstarv1.SessionState_SESSION_STATE_ENDED {
		return proto.Clone(s).(*farstarv1.Session)
	}
	w.cp.mu.Lock()
	state := w.cp.state
	w.cp.mu.Unlock()
	s.SandboxState = state
	switch state {
	case farstarv1.SandboxState_SANDBOX_STATE_STOPPED:
		s.State = farstarv1.SessionState_SESSION_STATE_STOPPED
	default:
		s.State = farstarv1.SessionState_SESSION_STATE_RUNNING
	}
	s.CanStop = w.canStop
	return proto.Clone(s).(*farstarv1.Session)
}

func (w *fakeWork) CreateSession(ctx context.Context, req *connect.Request[farstarv1.CreateSessionRequest]) (*connect.Response[farstarv1.CreateSessionResponse], error) {
	m := req.Msg
	out := &farstarv1.CreateSessionResponse{}
	if m.GetSandbox() != nil {
		resp, err := w.cp.CreateSandbox(ctx, connect.NewRequest(m.GetSandbox()))
		if err != nil {
			return nil, err
		}
		out.CreatedSandbox, out.Token, out.TokenExpiresAt = resp.Msg.GetSandbox(), resp.Msg.GetToken(), resp.Msg.GetTokenExpiresAt()
	} else {
		if err := w.cp.lookup(m.GetSandboxId()); err != nil {
			return nil, err
		}
		tok, exp := w.cp.sign([]string{token.ScopeExec, token.ScopeFiles, token.ScopePorts}, time.Hour)
		out.Token, out.TokenExpiresAt = tok, timestamppb.New(exp)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.find(m.GetName()) != nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("a session named %q exists", m.GetName()))
	}
	w.seq++
	autoStop := m.GetAutoStopAfter()
	if autoStop == nil {
		autoStop = durationpb.New(30 * time.Minute)
	}
	s := &farstarv1.Session{
		Id: fmt.Sprintf("ses%07d", w.seq), Name: m.GetName(), SandboxId: testSandbox, Tool: m.GetTool(),
		ToolConfig: maps.Clone(m.GetToolConfig()), Source: m.GetSource(), Directory: m.GetDirectory(), Branch: m.GetBranch(),
		Environment: m.GetEnvironment(), AutoStopAfter: autoStop, Provider: "fake", ConnectionId: "con1",
		CreatedAt: timestamppb.Now(),
	}
	w.sessions = append(w.sessions, s)
	out.Session = w.refresh(s)
	return connect.NewResponse(out), nil
}

func (w *fakeWork) GetSession(_ context.Context, req *connect.Request[farstarv1.GetSessionRequest]) (*connect.Response[farstarv1.GetSessionResponse], error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.find(req.Msg.GetId())
	if s == nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("session %q not found", req.Msg.GetId()))
	}
	return connect.NewResponse(&farstarv1.GetSessionResponse{Session: w.refresh(s)}), nil
}

func (w *fakeWork) ListSessions(_ context.Context, req *connect.Request[farstarv1.ListSessionsRequest]) (*connect.Response[farstarv1.ListSessionsResponse], error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := &farstarv1.ListSessionsResponse{}
	for _, s := range w.sessions {
		if s.GetState() == farstarv1.SessionState_SESSION_STATE_ENDED && !req.Msg.GetIncludeEnded() {
			continue
		}
		if r := req.Msg.GetRepo(); r != "" && s.GetSource().GetRepo() != r {
			continue
		}
		out.Sessions = append(out.Sessions, w.refresh(s))
	}
	return connect.NewResponse(out), nil
}

func (w *fakeWork) UpdateSession(_ context.Context, req *connect.Request[farstarv1.UpdateSessionRequest]) (*connect.Response[farstarv1.UpdateSessionResponse], error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.find(req.Msg.GetId())
	if s == nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("session %q not found", req.Msg.GetId()))
	}
	for k, v := range req.Msg.GetToolConfig() {
		if v == "" {
			delete(s.ToolConfig, k)
		} else {
			s.ToolConfig[k] = v
		}
	}
	return connect.NewResponse(&farstarv1.UpdateSessionResponse{Session: w.refresh(s)}), nil
}

func (w *fakeWork) ResumeSession(_ context.Context, req *connect.Request[farstarv1.ResumeSessionRequest]) (*connect.Response[farstarv1.ResumeSessionResponse], error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.find(req.Msg.GetId())
	if s == nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("session %q not found", req.Msg.GetId()))
	}
	w.resumes++
	w.cp.mu.Lock()
	started := w.cp.state == farstarv1.SandboxState_SANDBOX_STATE_STOPPED
	w.cp.state = farstarv1.SandboxState_SANDBOX_STATE_RUNNING
	w.cp.mu.Unlock()
	tok, exp := w.cp.sign([]string{token.ScopeExec, token.ScopeFiles, token.ScopePorts}, time.Hour)
	return connect.NewResponse(&farstarv1.ResumeSessionResponse{Session: w.refresh(s), Token: tok, TokenExpiresAt: timestamppb.New(exp), Started: started}), nil
}

func (w *fakeWork) EndSession(_ context.Context, req *connect.Request[farstarv1.EndSessionRequest]) (*connect.Response[farstarv1.EndSessionResponse], error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.find(req.Msg.GetId())
	if s == nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("session %q not found", req.Msg.GetId()))
	}
	w.ended = append(w.ended, req.Msg)
	if !req.Msg.GetKeepSandbox() {
		w.cp.mu.Lock()
		w.cp.deleted = append(w.cp.deleted, s.GetSandboxId())
		w.cp.mu.Unlock()
	}
	s.State, s.EndedAt = farstarv1.SessionState_SESSION_STATE_ENDED, timestamppb.Now()
	return connect.NewResponse(&farstarv1.EndSessionResponse{Session: proto.Clone(s).(*farstarv1.Session)}), nil
}

func (w *fakeWork) PutEnvironment(_ context.Context, req *connect.Request[farstarv1.PutEnvironmentRequest]) (*connect.Response[farstarv1.PutEnvironmentResponse], error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	m := req.Msg
	w.puts = append(w.puts, m)
	e := &farstarv1.Environment{
		Id: "env" + m.GetName(), Name: m.GetName(), Repo: m.GetRepo(), SnapshotId: m.GetSnapshotId(), ConnectionId: "con-main",
		Provider: "fake", Recipe: m.GetRecipe(), RecipePath: m.GetRecipePath(), RecipeHash: m.GetRecipeHash(), Image: m.GetImage(),
		BaseCommit: m.GetBaseCommit(), Tools: m.GetTools(), Ports: m.GetPorts(), AutoStopAfter: m.GetAutoStopAfter(),
		Directory: m.GetDirectory(), BuiltAt: timestamppb.Now(), BuildDuration: m.GetBuildDuration(),
	}
	w.envs[e.GetName()] = e
	return connect.NewResponse(&farstarv1.PutEnvironmentResponse{Environment: e}), nil
}

func (w *fakeWork) GetEnvironment(_ context.Context, req *connect.Request[farstarv1.GetEnvironmentRequest]) (*connect.Response[farstarv1.GetEnvironmentResponse], error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	e, ok := w.envs[req.Msg.GetName()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("environment %q not found", req.Msg.GetName()))
	}
	return connect.NewResponse(&farstarv1.GetEnvironmentResponse{Environment: e}), nil
}

func (w *fakeWork) ListEnvironments(_ context.Context, req *connect.Request[farstarv1.ListEnvironmentsRequest]) (*connect.Response[farstarv1.ListEnvironmentsResponse], error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := &farstarv1.ListEnvironmentsResponse{}
	for _, e := range w.envs {
		if r := req.Msg.GetRepo(); r == "" || e.GetRepo() == r {
			out.Environments = append(out.Environments, e)
		}
	}
	return connect.NewResponse(out), nil
}

func (w *fakeWork) DeleteEnvironment(_ context.Context, req *connect.Request[farstarv1.DeleteEnvironmentRequest]) (*connect.Response[farstarv1.DeleteEnvironmentResponse], error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.envs[req.Msg.GetName()]; !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("environment %q not found", req.Msg.GetName()))
	}
	delete(w.envs, req.Msg.GetName())
	return connect.NewResponse(&farstarv1.DeleteEnvironmentResponse{}), nil
}
