package control

import (
	"context"
	"errors"
	"math"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
)

// maxRecipe bounds the stored recipe file.
const maxRecipe = 64 << 10

type environmentRow struct {
	ID              string
	TenantID        string
	Name            string
	Repo            string
	SnapshotID      string
	ConnectionID    string
	Provider        string
	Recipe          string
	RecipePath      string
	RecipeHash      string
	Image           string
	BaseCommit      string
	Tools           map[string]string
	Ports           []int32
	AutoStopSeconds int64
	Directory       string
	BuildSeconds    float64
	BuiltAt         time.Time
}

const environmentCols = `id, tenant_id, name, repo, snapshot_id, connection_id, provider, recipe, recipe_path, recipe_hash,
	image, base_commit, tools, ports, auto_stop_seconds, directory, build_seconds, built_at`

func scanEnvironment(row pgx.Row) (environmentRow, error) {
	var e environmentRow
	err := row.Scan(&e.ID, &e.TenantID, &e.Name, &e.Repo, &e.SnapshotID, &e.ConnectionID, &e.Provider, &e.Recipe, &e.RecipePath,
		&e.RecipeHash, &e.Image, &e.BaseCommit, &e.Tools, &e.Ports, &e.AutoStopSeconds, &e.Directory, &e.BuildSeconds, &e.BuiltAt)
	return e, noRows(err)
}

func collectEnvironments(rows pgx.Rows, err error) ([]environmentRow, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (environmentRow, error) { return scanEnvironment(r) })
}

// putEnvironment creates or replaces an environment and returns the row it
// replaced, if any, so its snapshot can be deleted.
func (st *store) putEnvironment(ctx context.Context, e environmentRow) (row environmentRow, old *environmentRow, err error) {
	if e.Tools == nil {
		e.Tools = map[string]string{}
	}
	if e.Ports == nil {
		e.Ports = []int32{}
	}
	err = st.tx(ctx, func(tx pgx.Tx) error {
		prev, err := scanEnvironment(tx.QueryRow(ctx, `SELECT `+environmentCols+` FROM environments WHERE tenant_id = $1 AND name = $2 FOR UPDATE`, e.TenantID, e.Name))
		switch {
		case err == nil:
			old = &prev
			e.ID = prev.ID
		case !errors.Is(err, errNotFound):
			return err
		}
		row, err = scanEnvironment(tx.QueryRow(ctx, `
			INSERT INTO environments (id, tenant_id, name, repo, snapshot_id, connection_id, provider, recipe, recipe_path, recipe_hash,
			    image, base_commit, tools, ports, auto_stop_seconds, directory, build_seconds, built_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, now())
			ON CONFLICT (tenant_id, name) DO UPDATE SET
			    repo = EXCLUDED.repo, snapshot_id = EXCLUDED.snapshot_id, connection_id = EXCLUDED.connection_id,
			    provider = EXCLUDED.provider, recipe = EXCLUDED.recipe, recipe_path = EXCLUDED.recipe_path,
			    recipe_hash = EXCLUDED.recipe_hash, image = EXCLUDED.image, base_commit = EXCLUDED.base_commit,
			    tools = EXCLUDED.tools, ports = EXCLUDED.ports, auto_stop_seconds = EXCLUDED.auto_stop_seconds,
			    directory = EXCLUDED.directory, build_seconds = EXCLUDED.build_seconds, built_at = now()
			RETURNING `+environmentCols,
			e.ID, e.TenantID, e.Name, e.Repo, e.SnapshotID, e.ConnectionID, e.Provider, e.Recipe, e.RecipePath, e.RecipeHash,
			e.Image, e.BaseCommit, e.Tools, e.Ports, e.AutoStopSeconds, e.Directory, e.BuildSeconds))
		return err
	})
	return row, old, err
}

func (st *store) environment(ctx context.Context, tenant, idOrName string) (environmentRow, error) {
	return scanEnvironment(st.db.QueryRow(ctx, `SELECT `+environmentCols+` FROM environments WHERE tenant_id = $1 AND (id = $2 OR name = $2)`, tenant, idOrName))
}

func (st *store) environmentBySnapshot(ctx context.Context, tenant, snapshotID string) (environmentRow, error) {
	return scanEnvironment(st.db.QueryRow(ctx, `SELECT `+environmentCols+` FROM environments WHERE tenant_id = $1 AND snapshot_id = $2 LIMIT 1`, tenant, snapshotID))
}

func (st *store) listEnvironments(ctx context.Context, tenant, repo string) ([]environmentRow, error) {
	return collectEnvironments(st.db.Query(ctx, `
		SELECT `+environmentCols+` FROM environments WHERE tenant_id = $1 AND ($2 = '' OR repo = $2) ORDER BY name`, tenant, repo))
}

func (st *store) deleteEnvironment(ctx context.Context, tenant, id string) error {
	_, err := st.db.Exec(ctx, `DELETE FROM environments WHERE tenant_id = $1 AND id = $2`, tenant, id)
	return err
}

// environmentAPI implements farstar.v1.EnvironmentService.
type environmentAPI struct{ s *Server }

func environmentProto(e *environmentRow) *farstarv1.Environment {
	return &farstarv1.Environment{
		Id: e.ID, Name: e.Name, Repo: e.Repo, SnapshotId: e.SnapshotID, ConnectionId: e.ConnectionID, Provider: e.Provider,
		Recipe: e.Recipe, RecipePath: e.RecipePath, RecipeHash: e.RecipeHash, Image: e.Image, BaseCommit: e.BaseCommit,
		Tools: e.Tools, Ports: e.Ports, AutoStopAfter: durationpb.New(time.Duration(e.AutoStopSeconds) * time.Second),
		Directory: e.Directory, BuiltAt: timestamppb.New(e.BuiltAt),
		BuildDuration: durationpb.New(time.Duration(e.BuildSeconds * float64(time.Second))),
	}
}

// PutEnvironment implements farstar.v1.EnvironmentService.
func (a environmentAPI) PutEnvironment(ctx context.Context, req *connect.Request[farstarv1.PutEnvironmentRequest]) (*connect.Response[farstarv1.PutEnvironmentResponse], error) {
	s, tenant, m := a.s, tenantFrom(ctx), req.Msg
	if !validName(m.GetName()) {
		return nil, invalidArgument("environment name %q must be 1-63 characters of a-z, A-Z, 0-9, '.', '_' or '-'", m.GetName())
	}
	if len(m.GetRecipe()) > maxRecipe {
		return nil, invalidArgument("the recipe is larger than %d bytes", maxRecipe)
	}
	if err := validateSessionText(map[string]string{
		"repo": m.GetRepo(), "recipe_path": m.GetRecipePath(), "recipe_hash": m.GetRecipeHash(), "image": m.GetImage(),
		"base_commit": m.GetBaseCommit(), "directory": m.GetDirectory(),
	}); err != nil {
		return nil, err
	}
	if err := validateToolConfig(m.GetTools()); err != nil {
		return nil, err
	}
	for _, p := range m.GetPorts() {
		if p < 1 || p > 65535 {
			return nil, invalidArgument("port %d is not a port number", p)
		}
	}
	autoStop, err := validateDuration("auto_stop_after", m.GetAutoStopAfter())
	if err != nil {
		return nil, err
	}
	build := m.GetBuildDuration().AsDuration().Seconds()
	if build < 0 || math.IsNaN(build) {
		build = 0
	}
	if err := s.checkLimit(ctx, s.store.db, tenant, LimitEnvironments, m.GetName()); err != nil {
		return nil, err
	}
	snap, err := s.store.snapshot(ctx, tenant, m.GetSnapshotId())
	if errors.Is(err, errNotFound) {
		return nil, notFound("snapshot %q not found", m.GetSnapshotId())
	}
	if err != nil {
		return nil, err
	}
	row, old, err := s.store.putEnvironment(ctx, environmentRow{
		ID: newID("env"), TenantID: tenant, Name: m.GetName(), Repo: m.GetRepo(), SnapshotID: snap.ID,
		ConnectionID: snap.ConnectionID, Provider: snap.Provider, Recipe: m.GetRecipe(), RecipePath: m.GetRecipePath(),
		RecipeHash: m.GetRecipeHash(), Image: m.GetImage(), BaseCommit: m.GetBaseCommit(), Tools: m.GetTools(),
		Ports: m.GetPorts(), AutoStopSeconds: int64(autoStop / time.Second), Directory: m.GetDirectory(), BuildSeconds: build,
	})
	if err != nil {
		return nil, err
	}
	if old != nil && old.SnapshotID != row.SnapshotID {
		s.dropSnapshot(context.WithoutCancel(ctx), tenant, old.SnapshotID)
	}
	return connect.NewResponse(&farstarv1.PutEnvironmentResponse{Environment: environmentProto(&row)}), nil
}

// dropSnapshot deletes a snapshot at its provider and then its row, logging
// a failure: an environment that no longer points at it must not fail
// because of it.
func (s *Server) dropSnapshot(ctx context.Context, tenant, id string) {
	if _, err := s.store.environmentBySnapshot(ctx, tenant, id); err == nil {
		return // still in use by another environment
	}
	snap, err := s.store.snapshot(ctx, tenant, id)
	if err != nil {
		return
	}
	conn, err := s.openConnection(ctx, tenant, snap.ConnectionID)
	if err == nil {
		err = conn.deleteSnapshot(ctx, snap.ProviderRef)
	}
	if err != nil {
		s.log.Warn("could not delete a replaced environment's snapshot", "snapshot", id, "error", err)
		return
	}
	if err := s.store.deleteSnapshot(ctx, tenant, id); err != nil {
		s.log.Warn("could not delete a snapshot row", "snapshot", id, "error", err)
	}
}

// GetEnvironment implements farstar.v1.EnvironmentService.
func (a environmentAPI) GetEnvironment(ctx context.Context, req *connect.Request[farstarv1.GetEnvironmentRequest]) (*connect.Response[farstarv1.GetEnvironmentResponse], error) {
	e, err := a.s.store.environment(ctx, tenantFrom(ctx), req.Msg.GetName())
	if errors.Is(err, errNotFound) {
		return nil, notFound("environment %q not found", req.Msg.GetName())
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.GetEnvironmentResponse{Environment: environmentProto(&e)}), nil
}

// ListEnvironments implements farstar.v1.EnvironmentService.
func (a environmentAPI) ListEnvironments(ctx context.Context, req *connect.Request[farstarv1.ListEnvironmentsRequest]) (*connect.Response[farstarv1.ListEnvironmentsResponse], error) {
	rows, err := a.s.store.listEnvironments(ctx, tenantFrom(ctx), req.Msg.GetRepo())
	if err != nil {
		return nil, err
	}
	out := &farstarv1.ListEnvironmentsResponse{}
	for i := range rows {
		out.Environments = append(out.Environments, environmentProto(&rows[i]))
	}
	return connect.NewResponse(out), nil
}

// DeleteEnvironment implements farstar.v1.EnvironmentService.
func (a environmentAPI) DeleteEnvironment(ctx context.Context, req *connect.Request[farstarv1.DeleteEnvironmentRequest]) (*connect.Response[farstarv1.DeleteEnvironmentResponse], error) {
	s, tenant := a.s, tenantFrom(ctx)
	e, err := s.store.environment(ctx, tenant, req.Msg.GetName())
	if errors.Is(err, errNotFound) {
		return nil, notFound("environment %q not found", req.Msg.GetName())
	}
	if err != nil {
		return nil, err
	}
	if err := s.store.deleteEnvironment(ctx, tenant, e.ID); err != nil {
		return nil, err
	}
	s.dropSnapshot(context.WithoutCancel(ctx), tenant, e.SnapshotID)
	return connect.NewResponse(&farstarv1.DeleteEnvironmentResponse{}), nil
}
