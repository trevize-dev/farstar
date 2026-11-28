package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/relay"
)

// Public ports: see PublicPortService in proto/farstar/v1/farstar.proto and
// internal/relay/public.go. The control plane owns the labels; the relay
// resolves them through PublicPortResolver.

type publicPortRow struct {
	Label     string
	TenantID  string
	SandboxID string
	Port      int
	CreatedAt time.Time
}

// newPublicLabel returns "pp" and 26 random base32 characters (130 bits).
func newPublicLabel() string { return "pp" + randomText(26) }

// insertPublicPort stores a new label for a port, or returns the existing
// one. The sandbox must exist, belong to the tenant and not be deleted.
func (st *store) insertPublicPort(ctx context.Context, tenant, sandboxID string, port int) (publicPortRow, error) {
	var row publicPortRow
	err := pgx.BeginFunc(ctx, st.db, func(tx pgx.Tx) error {
		var state string
		if err := tx.QueryRow(ctx, `SELECT state FROM sandboxes WHERE tenant_id = $1 AND id = $2 AND NOT unassigned FOR SHARE`, tenant, sandboxID).Scan(&state); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound
			}
			return err
		}
		if state == stateDeleted {
			return errNotFound
		}
		err := tx.QueryRow(ctx, `
			INSERT INTO public_ports (label, tenant_id, sandbox_id, port) VALUES ($1, $2, $3, $4)
			ON CONFLICT (sandbox_id, port) DO UPDATE SET port = EXCLUDED.port
			RETURNING label, tenant_id, sandbox_id, port, created_at`,
			newPublicLabel(), tenant, sandboxID, port,
		).Scan(&row.Label, &row.TenantID, &row.SandboxID, &row.Port, &row.CreatedAt)
		return err
	})
	return row, err
}

func (st *store) listPublicPorts(ctx context.Context, tenant, sandboxID string) ([]publicPortRow, error) {
	rows, err := st.db.Query(ctx, `
		SELECT p.label, p.tenant_id, p.sandbox_id, p.port, p.created_at
		FROM public_ports p JOIN sandboxes s ON s.id = p.sandbox_id
		WHERE p.tenant_id = $1 AND ($2 = '' OR p.sandbox_id = $2) AND s.state <> 'deleted'
		ORDER BY p.sandbox_id, p.port`, tenant, sandboxID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (publicPortRow, error) {
		var p publicPortRow
		err := r.Scan(&p.Label, &p.TenantID, &p.SandboxID, &p.Port, &p.CreatedAt)
		return p, err
	})
}

// deletePublicPort removes a port's label and returns it.
func (st *store) deletePublicPort(ctx context.Context, tenant, sandboxID string, port int) (string, error) {
	var label string
	err := st.db.QueryRow(ctx, `DELETE FROM public_ports WHERE tenant_id = $1 AND sandbox_id = $2 AND port = $3 RETURNING label`, tenant, sandboxID, port).Scan(&label)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNotFound
	}
	return label, err
}

// resolvePublicPort is the relay's lookup. A deleted sandbox has no public
// ports, and neither has a suspended tenant or one being deleted; a stopped
// sandbox keeps them (the relay then answers that it is not running).
func (st *store) resolvePublicPort(ctx context.Context, label string) (relay.PublicPort, error) {
	var p relay.PublicPort
	err := st.db.QueryRow(ctx, `
		SELECT p.sandbox_id, p.port, p.tenant_id FROM public_ports p
		JOIN sandboxes s ON s.id = p.sandbox_id
		JOIN tenants t ON t.id = p.tenant_id
		WHERE p.label = $1 AND s.state <> 'deleted' AND t.suspended_at IS NULL AND t.deletion_requested_at IS NULL`,
		label).Scan(&p.Sandbox, &p.Port, &p.Tenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, relay.ErrNoPublicPort
	}
	return p, err
}

// publicPortResolver implements relay.PublicPortResolver on the store.
type publicPortResolver struct{ st *store }

func (r publicPortResolver) ResolvePublicPort(ctx context.Context, label string) (relay.PublicPort, error) {
	if !relay.ValidPublicLabel(label) {
		return relay.PublicPort{}, relay.ErrNoPublicPort
	}
	return r.st.resolvePublicPort(ctx, label)
}

// PublicPortResolver returns the relay's view of public ports, for a relay
// running in this process.
func (s *Server) PublicPortResolver() relay.PublicPortResolver { return publicPortResolver{s.store} }

// NewPublicPortResolver returns the resolver for a relay that runs without
// a control plane beside it. It only reads the database. Call the returned
// function to close the database pool.
func NewPublicPortResolver(ctx context.Context, databaseURL string, log *slog.Logger) (relay.PublicPortResolver, func(), error) {
	db, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, nil, fmt.Errorf("control: database: %w", err)
	}
	return publicPortResolver{&store{db: db}}, db.Close, nil
}

// OnPublicPortRevoked registers fn to be called with every label that is
// revoked, so a relay in the same process stops serving it at once.
func (s *Server) OnPublicPortRevoked(fn func(label string)) { s.publicPortRevoked = fn }

// ---------------------------------------------------------------------------
// API
// ---------------------------------------------------------------------------

type publicPortAPI struct{ s *Server }

func (s *Server) publicPortProto(p publicPortRow) *farstarv1.PublicPort {
	return &farstarv1.PublicPort{
		SandboxId: p.SandboxID,
		Port:      int32(p.Port),
		Label:     p.Label,
		Url:       s.relayURL.Scheme + "://" + p.Label + "." + s.cfg.PreviewDomain,
		CreatedAt: timestamppb.New(p.CreatedAt),
	}
}

func checkPort(port int32) error {
	if port < 1 || port > 65535 {
		return invalidArgument("port must be 1-65535")
	}
	return nil
}

func (a publicPortAPI) PublishPort(ctx context.Context, req *connect.Request[farstarv1.PublishPortRequest]) (*connect.Response[farstarv1.PublishPortResponse], error) {
	s, tenant := a.s, tenantFrom(ctx)
	id, port := req.Msg.GetSandboxId(), req.Msg.GetPort()
	if id == "" {
		return nil, invalidArgument("the sandbox ID is required")
	}
	if err := checkPort(port); err != nil {
		return nil, err
	}
	if s.cfg.PreviewDomain == "" {
		return nil, failedPrecondition("public ports need a preview domain (FARSTAR_PREVIEW_DOMAIN), and this server has none")
	}
	// Publishing a port that is already public returns its label and adds
	// nothing, so it does not count.
	if err := s.checkLimit(ctx, s.store.db, tenant, LimitPublicPorts, id, int(port)); err != nil {
		return nil, err
	}
	row, err := s.store.insertPublicPort(ctx, tenant, id, int(port))
	if errors.Is(err, errNotFound) {
		return nil, notFound("sandbox %s not found", id)
	}
	if err != nil {
		return nil, err
	}
	s.log.Info("public port published", "sandbox", id, "port", port)
	return connect.NewResponse(&farstarv1.PublishPortResponse{PublicPort: s.publicPortProto(row)}), nil
}

func (a publicPortAPI) ListPublicPorts(ctx context.Context, req *connect.Request[farstarv1.ListPublicPortsRequest]) (*connect.Response[farstarv1.ListPublicPortsResponse], error) {
	s := a.s
	rows, err := s.store.listPublicPorts(ctx, tenantFrom(ctx), req.Msg.GetSandboxId())
	if err != nil {
		return nil, err
	}
	out := &farstarv1.ListPublicPortsResponse{}
	for _, r := range rows {
		out.PublicPorts = append(out.PublicPorts, s.publicPortProto(r))
	}
	return connect.NewResponse(out), nil
}

func (a publicPortAPI) UnpublishPort(ctx context.Context, req *connect.Request[farstarv1.UnpublishPortRequest]) (*connect.Response[farstarv1.UnpublishPortResponse], error) {
	s := a.s
	id, port := req.Msg.GetSandboxId(), req.Msg.GetPort()
	if err := checkPort(port); err != nil {
		return nil, err
	}
	label, err := s.store.deletePublicPort(ctx, tenantFrom(ctx), id, int(port))
	if errors.Is(err, errNotFound) {
		return nil, notFound("port %d of sandbox %s is not public", port, id)
	}
	if err != nil {
		return nil, err
	}
	if s.publicPortRevoked != nil {
		s.publicPortRevoked(label)
	}
	s.log.Info("public port unpublished", "sandbox", id, "port", port)
	return connect.NewResponse(&farstarv1.UnpublishPortResponse{}), nil
}
