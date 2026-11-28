package control

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/provider"
)

// ---------------------------------------------------------------------------
// Connections
// ---------------------------------------------------------------------------

// connectionAPI implements farstar.v1.ConnectionService.
type connectionAPI struct{ s *Server }

func capabilitiesProto(c provider.Capabilities) *farstarv1.Capabilities {
	out := &farstarv1.Capabilities{
		CustomImage: c.CustomImage, Stop: c.Stop, Snapshot: c.Snapshot, MemorySnapshot: c.MemorySnapshot,
		Fork: c.Fork, NativeEgressPolicy: c.NativeEgressPolicy, Gpu: c.GPU, Regions: c.Regions,
	}
	if c.MaxLifetime > 0 {
		out.MaxLifetime = durationpb.New(c.MaxLifetime)
	}
	return out
}

// connectionProto builds the API message. Capabilities come from the driver;
// when it cannot be built (credentials that no longer decrypt, a provider
// this build does not include) they are left empty.
func (s *Server) connectionProto(c *connectionRow) *farstarv1.Connection {
	out := &farstarv1.Connection{
		Id: c.ID, Name: c.Name, Provider: c.Provider, Priority: c.Priority,
		Health:    farstarv1.ConnectionHealth_CONNECTION_HEALTH_HEALTHY,
		CreatedAt: timestamppb.New(c.CreatedAt),
	}
	// Open and half-open both read as unhealthy: the connection is skipped
	// until a trial create succeeds.
	if c.BreakerOpenedAt != nil {
		out.Health = farstarv1.ConnectionHealth_CONNECTION_HEALTH_UNHEALTHY
	}
	if c.AuthKind == authOAuth && c.NeedsSignIn {
		out.Health = farstarv1.ConnectionHealth_CONNECTION_HEALTH_NEEDS_SIGN_IN
	}
	if conn, err := s.open(*c); err == nil {
		out.Capabilities = capabilitiesProto(conn.drv.Capabilities())
	} else {
		out.Capabilities = &farstarv1.Capabilities{}
	}
	return out
}

// ListProviders implements farstar.v1.ConnectionService.
func (a connectionAPI) ListProviders(context.Context, *connect.Request[farstarv1.ListProvidersRequest]) (*connect.Response[farstarv1.ListProvidersResponse], error) {
	out := &farstarv1.ListProvidersResponse{}
	for _, name := range provider.Names() {
		if !a.s.providerAllowed(name) {
			continue
		}
		out.Providers = append(out.Providers, &farstarv1.Provider{Name: name, CredentialKeys: providerCredentialKeys[name]})
	}
	return connect.NewResponse(out), nil
}

// checkCredentials rejects credentials the driver cannot be built from, and
// provider addresses the server's policy refuses (provider_urls.go).
func (s *Server) checkCredentials(ctx context.Context, providerName string, creds map[string]string) error {
	if len(creds) > 32 {
		return invalidArgument("too many credential keys")
	}
	for k, v := range creds {
		if k == "" || len(k) > 128 || len(v) > 16<<10 {
			return invalidArgument("credential %q: the key or value is too long", k)
		}
	}
	if err := s.providerPolicy().check(ctx, providerName, creds, true); err != nil {
		return invalidArgument("%v", err)
	}
	if _, err := provider.New(providerName, provider.Credentials(creds)); err != nil {
		return invalidArgument("the %s driver does not accept these credentials: %v", providerName, err)
	}
	return nil
}

// CreateConnection implements farstar.v1.ConnectionService.
func (a connectionAPI) CreateConnection(ctx context.Context, req *connect.Request[farstarv1.CreateConnectionRequest]) (*connect.Response[farstarv1.CreateConnectionResponse], error) {
	s, tenant, m := a.s, tenantFrom(ctx), req.Msg
	if !validName(m.GetName()) {
		return nil, invalidArgument("the connection name must be 1-63 characters of a-z, A-Z, 0-9, '.', '_' or '-'")
	}
	if !slices.Contains(provider.Names(), m.GetProvider()) {
		return nil, invalidArgument("unknown provider %q; available: %s", m.GetProvider(), strings.Join(provider.Names(), ", "))
	}
	if !s.providerAllowed(m.GetProvider()) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the %q provider runs sandboxes on the server's own machine and is not enabled on this server (FARSTAR_MACHINE_PROVIDERS)", m.GetProvider()))
	}
	if err := s.checkLimit(ctx, s.store.db, tenant, LimitConnections); err != nil {
		return nil, err
	}
	creds := m.GetCredentials()
	if creds == nil {
		creds = map[string]string{}
	}
	if err := s.checkCredentials(ctx, m.GetProvider(), creds); err != nil {
		return nil, err
	}
	row := connectionRow{ID: newID("con"), TenantID: tenant, Name: m.GetName(), Provider: m.GetProvider(), Priority: m.GetPriority()}
	var err error
	if row.Credentials, err = s.sealCredentials(row.ID, creds); err != nil {
		return nil, err
	}
	row, err = s.store.insertConnection(ctx, row)
	if isUniqueViolation(err) {
		return nil, alreadyExists("a connection named %q already exists", m.GetName())
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.CreateConnectionResponse{Connection: s.connectionProto(&row)}), nil
}

// ListConnections implements farstar.v1.ConnectionService.
func (a connectionAPI) ListConnections(ctx context.Context, _ *connect.Request[farstarv1.ListConnectionsRequest]) (*connect.Response[farstarv1.ListConnectionsResponse], error) {
	rows, err := a.s.store.listConnections(ctx, tenantFrom(ctx))
	if err != nil {
		return nil, err
	}
	out := &farstarv1.ListConnectionsResponse{}
	for i := range rows {
		out.Connections = append(out.Connections, a.s.connectionProto(&rows[i]))
	}
	return connect.NewResponse(out), nil
}

// connectionByRef loads a connection by ID or name for an API call.
func (s *Server) connectionByRef(ctx context.Context, tenant, ref string) (connectionRow, error) {
	if ref == "" {
		return connectionRow{}, invalidArgument("the connection ID is required")
	}
	row, err := s.store.connection(ctx, tenant, ref)
	if errors.Is(err, errNotFound) {
		return row, notFound("connection %q not found", ref)
	}
	return row, err
}

// UpdateConnection implements farstar.v1.ConnectionService.
func (a connectionAPI) UpdateConnection(ctx context.Context, req *connect.Request[farstarv1.UpdateConnectionRequest]) (*connect.Response[farstarv1.UpdateConnectionResponse], error) {
	s, tenant, m := a.s, tenantFrom(ctx), req.Msg
	row, err := s.connectionByRef(ctx, tenant, m.GetId())
	if err != nil {
		return nil, err
	}
	var sealed []byte
	if creds := m.GetCredentials(); len(creds) > 0 {
		if err := s.checkCredentials(ctx, row.Provider, creds); err != nil {
			return nil, err
		}
		if sealed, err = s.sealCredentials(row.ID, creds); err != nil {
			return nil, err
		}
	}
	row, err = s.store.updateConnection(ctx, tenant, row.ID, m.Priority, sealed)
	if errors.Is(err, errNotFound) {
		return nil, notFound("connection %q not found", m.GetId())
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.UpdateConnectionResponse{Connection: s.connectionProto(&row)}), nil
}

// DeleteConnection implements farstar.v1.ConnectionService.
func (a connectionAPI) DeleteConnection(ctx context.Context, req *connect.Request[farstarv1.DeleteConnectionRequest]) (*connect.Response[farstarv1.DeleteConnectionResponse], error) {
	s, tenant := a.s, tenantFrom(ctx)
	row, err := s.connectionByRef(ctx, tenant, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	switch err := s.store.deleteConnection(ctx, tenant, row.ID); {
	case errors.Is(err, errInUse):
		return nil, failedPrecondition("connection %s still has sandboxes, pools, snapshots or pending provider deletes; remove those first", row.Name)
	case errors.Is(err, errNotFound):
		return nil, notFound("connection %q not found", req.Msg.GetId())
	case err != nil:
		return nil, err
	}
	s.drivers.forget(row.ID)
	return connect.NewResponse(&farstarv1.DeleteConnectionResponse{}), nil
}

// Secrets and secret stores are in secret_service.go.

// ---------------------------------------------------------------------------
// Pools
// ---------------------------------------------------------------------------

// poolAPI implements farstar.v1.PoolService.
type poolAPI struct{ s *Server }

const maxPoolSize = 100

func poolProto(p *poolRow, ready int32) *farstarv1.Pool {
	return &farstarv1.Pool{
		Name: p.Name, ConnectionId: p.ConnectionID, Image: p.Image, Region: p.Region,
		Resources: &farstarv1.Resources{Cpu: p.CPU, MemoryMb: p.MemoryMB, DiskGb: p.DiskGB, Gpu: p.GPU},
		Size:      p.Size, Ready: ready, MaxAge: durationpb.New(time.Duration(p.MaxAgeSeconds) * time.Second),
	}
}

// retire runs the provider deletes of pool sandboxes that were just retired.
func (s *Server) retire(retired []sandboxRow) {
	for _, sb := range retired {
		s.spawn(func(ctx context.Context) {
			if err := s.cleanupSandbox(ctx, sb.TenantID, sb.ID); err != nil {
				s.log.Warn("provider sandbox delete failed; it stays queued", "sandbox", sb.ID, "error", err)
			}
		})
	}
}

// PutPool implements farstar.v1.PoolService.
func (a poolAPI) PutPool(ctx context.Context, req *connect.Request[farstarv1.PutPoolRequest]) (*connect.Response[farstarv1.PutPoolResponse], error) {
	s, tenant, m := a.s, tenantFrom(ctx), req.Msg
	if !validName(m.GetName()) {
		return nil, invalidArgument("the pool name must be 1-63 characters of a-z, A-Z, 0-9, '.', '_' or '-'")
	}
	if m.GetSize() < 0 || m.GetSize() > maxPoolSize {
		return nil, invalidArgument("size must be between 0 and %d", maxPoolSize)
	}
	if len(m.GetImage()) > maxSandboxImage || hasNUL(m.GetImage()) {
		return nil, invalidArgument("image is too long or contains NUL")
	}
	if len(m.GetRegion()) > maxShortText || hasNUL(m.GetRegion()) || len(m.GetResources().GetGpu()) > maxShortText || hasNUL(m.GetResources().GetGpu()) {
		return nil, invalidArgument("region and resources.gpu must be at most %d characters, without NUL", maxShortText)
	}
	if err := validateResources(m.GetResources()); err != nil {
		return nil, err
	}
	maxAge, err := validateDuration("max_age", m.GetMaxAge())
	if err != nil {
		return nil, err
	}
	if m.GetConnection() == "" {
		return nil, invalidArgument("connection is required: a pool lives on one connection")
	}
	connRow, err := s.connectionByRef(ctx, tenant, m.GetConnection())
	if err != nil {
		return nil, err
	}
	conn, err := s.open(connRow)
	if err != nil {
		return nil, providerError(err)
	}
	caps := conn.drv.Capabilities()
	// A pool the connection cannot serve would fail to warm every pass.
	probe := createPlan{sb: sandboxRow{GPU: m.GetResources().GetGpu(), Region: m.GetRegion()}}
	if why := unsupported(caps, &probe); why != "" {
		return nil, failedPrecondition("connection %s cannot host this pool: %s", connRow.Name, why)
	}
	if maxAge == 0 {
		// Provider-aware default: well inside the provider's lifetime cap,
		// so a sandbox still has most of its life left when handed out.
		maxAge = s.tune.poolDefaultAge
		if caps.MaxLifetime > 0 {
			maxAge = min(maxAge, caps.MaxLifetime/2)
		}
	}
	if caps.MaxLifetime > 0 && maxAge >= caps.MaxLifetime {
		return nil, invalidArgument("max_age must be shorter than the provider's sandbox lifetime limit of %s", caps.MaxLifetime)
	}
	if maxAge < time.Second {
		return nil, invalidArgument("max_age must be at least one second")
	}
	row, retired, err := s.store.putPool(ctx, poolRow{
		ID: newID("pol"), TenantID: tenant, Name: m.GetName(), ConnectionID: connRow.ID,
		Image: m.GetImage(), Region: m.GetRegion(),
		CPU: m.GetResources().GetCpu(), MemoryMB: m.GetResources().GetMemoryMb(), DiskGB: m.GetResources().GetDiskGb(), GPU: m.GetResources().GetGpu(),
		Size: m.GetSize(), MaxAgeSeconds: int64(maxAge / time.Second),
	}, s.tune.cleanupGrace)
	if err != nil {
		return nil, err
	}
	s.retire(retired)
	s.wake()
	ready, err := s.store.poolReady(ctx, tenant)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&farstarv1.PutPoolResponse{Pool: poolProto(&row, ready[row.ID])}), nil
}

// ListPools implements farstar.v1.PoolService.
func (a poolAPI) ListPools(ctx context.Context, _ *connect.Request[farstarv1.ListPoolsRequest]) (*connect.Response[farstarv1.ListPoolsResponse], error) {
	tenant := tenantFrom(ctx)
	rows, err := a.s.store.listPools(ctx, tenant)
	if err != nil {
		return nil, err
	}
	ready, err := a.s.store.poolReady(ctx, tenant)
	if err != nil {
		return nil, err
	}
	out := &farstarv1.ListPoolsResponse{}
	for i := range rows {
		out.Pools = append(out.Pools, poolProto(&rows[i], ready[rows[i].ID]))
	}
	return connect.NewResponse(out), nil
}

// DeletePool implements farstar.v1.PoolService. Sandboxes that were already
// handed out keep running; the ones still waiting in the pool are deleted.
func (a poolAPI) DeletePool(ctx context.Context, req *connect.Request[farstarv1.DeletePoolRequest]) (*connect.Response[farstarv1.DeletePoolResponse], error) {
	s, name := a.s, req.Msg.GetName()
	retired, err := s.store.deletePool(ctx, tenantFrom(ctx), name, s.tune.cleanupGrace)
	if errors.Is(err, errNotFound) {
		return nil, notFound("pool %q not found", name)
	}
	if err != nil {
		return nil, err
	}
	s.retire(retired)
	return connect.NewResponse(&farstarv1.DeletePoolResponse{}), nil
}

// ---------------------------------------------------------------------------
// Usage
// ---------------------------------------------------------------------------

// usageAPI implements farstar.v1.UsageService.
type usageAPI struct{ s *Server }

// defaultUsagePeriod is the period reported when the request names no start.
const defaultUsagePeriod = 30 * 24 * time.Hour

// GetUsage implements farstar.v1.UsageService. The period is [start, end):
// end defaults to now and start to 30 days before end. Time that has not
// happened yet is never counted, so an end in the future is cut back to now.
func (a usageAPI) GetUsage(ctx context.Context, req *connect.Request[farstarv1.GetUsageRequest]) (*connect.Response[farstarv1.GetUsageResponse], error) {
	m := req.Msg
	now := time.Now()
	end := now
	if m.GetEnd() != nil {
		if err := m.GetEnd().CheckValid(); err != nil {
			return nil, invalidArgument("end is not a valid timestamp")
		}
		end = m.GetEnd().AsTime()
	}
	if end.After(now) {
		end = now
	}
	start := end.Add(-defaultUsagePeriod)
	if m.GetStart() != nil {
		if err := m.GetStart().CheckValid(); err != nil {
			return nil, invalidArgument("start is not a valid timestamp")
		}
		start = m.GetStart().AsTime()
	}
	if !start.Before(end) {
		return nil, invalidArgument("start must be before end (and before now)")
	}
	rows, err := a.s.store.usage(ctx, tenantFrom(ctx), start, end)
	if err != nil {
		return nil, err
	}
	out := &farstarv1.GetUsageResponse{Start: timestamppb.New(start), End: timestamppb.New(end)}
	for _, u := range rows {
		secs := int64(math.Round(u.Seconds))
		out.Connections = append(out.Connections, &farstarv1.ConnectionUsage{
			ConnectionId: u.ConnectionID, Provider: u.Provider, SandboxSeconds: secs, Sandboxes: u.Sandboxes,
		})
		out.SandboxSeconds += secs
		// A sandbox never moves, so it is counted under one connection.
		out.Sandboxes += u.Sandboxes
	}
	return connect.NewResponse(out), nil
}
