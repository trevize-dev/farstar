package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"farstar.sh/farstar/internal/provider"
)

// prefixed qualifies a comma-separated column list with a table alias.
func prefixed(alias, cols string) string {
	parts := strings.Split(cols, ",")
	for i, p := range parts {
		parts[i] = alias + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

// providerCredentialKeys lists the credential keys each known driver reads.
var providerCredentialKeys = map[string][]string{
	"boat":    {"api_key", "api_url", "org"},
	"daytona": {"api_key", "api_url", "organization_id", "target"},
	"e2b":     {"api_key", "api_url", "domain", "timeout", "max_timeout"},
	"docker":  {"host"},
	"host":    {"root"},
}

// connectionBind binds sealed credentials to their connection.
func connectionBind(id string) string { return "connection:" + id }

// sealCredentials encrypts a credential map for the connection row.
func (s *Server) sealCredentials(connectionID string, creds map[string]string) ([]byte, error) {
	raw, err := json.Marshal(creds)
	if err != nil {
		return nil, err
	}
	return s.box.seal(raw, connectionBind(connectionID))
}

func (s *Server) openCredentials(c *connectionRow) (provider.Credentials, error) {
	raw, err := s.box.open(c.Credentials, connectionBind(c.ID))
	if err != nil {
		return nil, err
	}
	creds := provider.Credentials{}
	if err := json.Unmarshal(raw, &creds); err != nil {
		return nil, err
	}
	return creds, nil
}

// driverCache keeps one driver per connection, rebuilt when the connection
// row changes. It is only a cache: losing it costs a constructor call.
type driverCache struct {
	mu      sync.Mutex
	drivers map[string]cachedDriver
	slots   map[string]chan struct{}
}

type cachedDriver struct {
	version time.Time
	driver  provider.Driver
}

func (dc *driverCache) forget(connectionID string) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	delete(dc.drivers, connectionID)
	delete(dc.slots, connectionID)
}

// connHandle is a connection with its driver. All provider calls go through
// its methods, which give every call its own deadline and never block longer
// than that, whatever the driver does.
type connHandle struct {
	s     *Server
	row   connectionRow
	drv   provider.Driver
	slots chan struct{}
}

// open builds (or reuses) the driver for a connection row.
// machineProviders are the drivers that run sandboxes on the machine the
// control plane itself runs on. A tenant who can use one can reach that
// machine (its Docker daemon, its processes), so on a shared server they
// must stay off; a single-user server turns them on.
var machineProviders = map[string]bool{"docker": true, "host": true}

// providerAllowed reports whether tenants may use the provider.
func (s *Server) providerAllowed(name string) bool {
	return !machineProviders[name] || slices.Contains(s.cfg.MachineProviders, name)
}

func (s *Server) open(row connectionRow) (*connHandle, error) {
	if !s.providerAllowed(row.Provider) {
		return nil, provider.Errorf(row.Provider, "new", provider.KindUnsupported, "the %q provider is not enabled on this server", row.Provider)
	}
	dc := &s.drivers
	dc.mu.Lock()
	defer dc.mu.Unlock()
	slots := dc.slots[row.ID]
	if slots == nil {
		slots = make(chan struct{}, s.tune.maxInFlight)
		dc.slots[row.ID] = slots
	}
	if row.AuthKind == authOAuth && row.NeedsSignIn {
		return nil, errSignInAgain(row.Provider)
	}
	if c, ok := dc.drivers[row.ID]; ok && c.version.Equal(row.UpdatedAt) {
		return &connHandle{s: s, row: row, drv: c.driver, slots: slots}, nil
	}
	creds, err := s.openCredentials(&row)
	if err != nil {
		return nil, provider.Errorf(row.Provider, "new", provider.KindAuth, "%v", err)
	}
	// Connections saved before the address policy existed, or under a more
	// permissive one, are checked again (without DNS) before any use.
	if err := s.providerPolicy().check(context.Background(), row.Provider, creds, false); err != nil {
		return nil, provider.Errorf(row.Provider, "new", provider.KindInvalid, "connection %s: %v", row.Name, err)
	}
	drv, err := s.newDriver(row, creds)
	if err != nil {
		if !isProviderError(err) {
			// A driver constructor rejecting the stored credentials.
			err = provider.Errorf(row.Provider, "new", provider.KindInvalid, "%v", err)
		}
		return nil, err
	}
	dc.drivers[row.ID] = cachedDriver{version: row.UpdatedAt, driver: drv}
	return &connHandle{s: s, row: row, drv: drv, slots: slots}, nil
}

// openConnection loads a connection of the tenant and opens its driver.
func (s *Server) openConnection(ctx context.Context, tenant, id string) (*connHandle, error) {
	row, err := s.store.connection(ctx, tenant, id)
	if err != nil {
		return nil, err
	}
	return s.open(row)
}

// guarded runs one provider call so that it can never hold its caller longer
// than d.
//
// The call gets a context with the deadline, but the caller does not rely on
// the driver honouring it: when the deadline passes (or ctx is cancelled) the
// caller gets a KindUnavailable error at once and the call is left behind in
// its own goroutine. A late result is handed to late, when given, so that a
// sandbox created after its caller gave up can still be deleted.
//
// Calls left behind keep their slot in the connection's bulkhead until the
// driver returns. A provider that hangs therefore fills only its own
// connection's slots, after which calls to that connection fail fast; calls
// to every other connection are unaffected.
func guarded[T any](ctx context.Context, c *connHandle, op string, d time.Duration, fn func(context.Context) (T, error), late func(T)) (T, error) {
	var zero T
	select {
	case c.slots <- struct{}{}:
	default:
		return zero, provider.Errorf(c.row.Provider, op, provider.KindUnavailable,
			"%d calls to connection %s are already in flight", cap(c.slots), c.row.Name)
	}

	type result struct {
		v   T
		err error
	}
	const (
		pending int32 = iota
		delivered
		abandoned
	)
	var state atomic.Int32
	ch := make(chan result, 1)
	cctx, cancel := context.WithTimeout(ctx, d)
	go func() {
		v, err := safely(cctx, c.row.Provider, op, fn)
		// Free the slot before handling a late result: that handling makes
		// provider calls of its own.
		<-c.slots
		// Claim delivery before cancelling: cancelling first would wake the
		// caller, which would then take a finished call for a timeout.
		won := state.CompareAndSwap(pending, delivered)
		cancel()
		if won {
			ch <- result{v, err}
			return
		}
		if err == nil && late != nil {
			// Run it as server work, so Close waits for it, and with
			// panics contained like any provider call.
			handle := func(context.Context) {
				_, _ = safely(context.Background(), c.row.Provider, op+"_late", func(context.Context) (nothing, error) {
					late(v)
					return nothing{}, nil
				})
			}
			if !c.s.spawn(handle) {
				handle(context.Background())
			}
		}
	}()

	select {
	case r := <-ch:
		return r.v, r.err
	case <-cctx.Done():
		if !state.CompareAndSwap(pending, abandoned) {
			r := <-ch // the call finished at the same moment
			return r.v, r.err
		}
		if ctx.Err() != nil {
			return zero, provider.Errorf(c.row.Provider, op, provider.KindUnavailable, "abandoned: %v", context.Cause(ctx))
		}
		return zero, provider.Errorf(c.row.Provider, op, provider.KindUnavailable, "timed out after %s", d)
	}
}

// safely turns a driver panic into an error, so one faulty driver cannot take
// the control plane down.
func safely[T any](ctx context.Context, prov, op string, fn func(context.Context) (T, error)) (v T, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = provider.Errorf(prov, op, provider.KindUnavailable, "driver panic: %v", r)
		}
	}()
	return fn(ctx)
}

type nothing struct{}

func (c *connHandle) create(ctx context.Context, spec provider.Spec, late func(provider.Sandbox)) (provider.Sandbox, error) {
	return guarded(ctx, c, "create", c.s.tune.createTimeout, func(ctx context.Context) (provider.Sandbox, error) {
		return c.drv.Create(ctx, spec)
	}, late)
}

func (c *connHandle) get(ctx context.Context, id string) (provider.Sandbox, error) {
	return guarded(ctx, c, "get", c.s.tune.getTimeout, func(ctx context.Context) (provider.Sandbox, error) {
		return c.drv.Get(ctx, id)
	}, nil)
}

func (c *connHandle) delete(ctx context.Context, id string) error {
	_, err := guarded(ctx, c, "delete", c.s.tune.deleteTimeout, func(ctx context.Context) (nothing, error) {
		return nothing{}, c.drv.Delete(ctx, id)
	}, nil)
	if provider.KindOf(err) == provider.KindNotFound && isProviderError(err) {
		return nil // already gone
	}
	return err
}

func (c *connHandle) exec(ctx context.Context, id string, cmd []string, opts provider.ExecOptions) (provider.ExecResult, error) {
	return guarded(ctx, c, "exec", c.s.tune.execTimeout, func(ctx context.Context) (provider.ExecResult, error) {
		return c.drv.Exec(ctx, id, cmd, opts)
	}, nil)
}

// writeFile uploads what open returns. The reader is opened and closed inside
// the guarded call, so a call that is left behind does not leak it.
func (c *connHandle) writeFile(ctx context.Context, id, path string, open func() (io.ReadCloser, error), mode fs.FileMode) error {
	_, err := guarded(ctx, c, "write_file", c.s.tune.writeTimeout, func(ctx context.Context) (nothing, error) {
		r, err := open()
		if err != nil {
			return nothing{}, err
		}
		defer r.Close()
		return nothing{}, c.drv.WriteFile(ctx, id, path, r, mode)
	}, nil)
	return err
}

// errUnsupported marks a capability the driver does not have.
var errUnsupported = errors.New("unsupported")

func (c *connHandle) stopper(what string) (provider.Stopper, error) {
	st, ok := c.drv.(provider.Stopper)
	if !ok || !c.drv.Capabilities().Stop {
		return nil, fmt.Errorf("%w: provider %q cannot %s sandboxes", errUnsupported, c.row.Provider, what)
	}
	return st, nil
}

func (c *connHandle) snapshotter() (provider.Snapshotter, error) {
	sn, ok := c.drv.(provider.Snapshotter)
	if !ok || !c.drv.Capabilities().Snapshot {
		return nil, fmt.Errorf("%w: provider %q cannot snapshot sandboxes", errUnsupported, c.row.Provider)
	}
	return sn, nil
}

func (c *connHandle) stop(ctx context.Context, id string) error {
	st, err := c.stopper("stop")
	if err != nil {
		return err
	}
	_, err = guarded(ctx, c, "stop", c.s.tune.stopTimeout, func(ctx context.Context) (nothing, error) {
		return nothing{}, st.Stop(ctx, id)
	}, nil)
	return err
}

func (c *connHandle) start(ctx context.Context, id string) error {
	st, err := c.stopper("start")
	if err != nil {
		return err
	}
	_, err = guarded(ctx, c, "start", c.s.tune.stopTimeout, func(ctx context.Context) (nothing, error) {
		return nothing{}, st.Start(ctx, id)
	}, nil)
	return err
}

func (c *connHandle) snapshot(ctx context.Context, id, name string) (string, error) {
	sn, err := c.snapshotter()
	if err != nil {
		return "", err
	}
	return guarded(ctx, c, "snapshot", c.s.tune.snapshotTimeout, func(ctx context.Context) (string, error) {
		return sn.Snapshot(ctx, id, name)
	}, func(ref string) {
		// The caller gave up; do not keep a snapshot nobody knows about.
		// The delete is a provider call like any other: under the
		// connection's bulkhead, with its own deadline.
		if err := c.deleteSnapshot(context.Background(), ref); err != nil {
			c.s.log.Error("could not delete a snapshot that finished after its request gave up",
				"connection", c.row.ID, "snapshot_ref", ref, "error", err)
		}
	})
}

func (c *connHandle) deleteSnapshot(ctx context.Context, ref string) error {
	sn, err := c.snapshotter()
	if err != nil {
		return err
	}
	_, err = guarded(ctx, c, "delete_snapshot", c.s.tune.deleteTimeout, func(ctx context.Context) (nothing, error) {
		return nothing{}, sn.DeleteSnapshot(ctx, ref)
	}, nil)
	if provider.KindOf(err) == provider.KindNotFound && isProviderError(err) {
		return nil
	}
	return err
}

func isProviderError(err error) bool {
	var pe *provider.Error
	return errors.As(err, &pe)
}

// failsOver reports whether a failed create should move on to the next
// placement candidate. Errors that are not driver errors count as the
// provider being unavailable.
func failsOver(err error) bool {
	var pe *provider.Error
	if errors.As(err, &pe) {
		return pe.Failover()
	}
	return true
}

// runCleanup deletes one owed provider sandbox and, once the provider
// confirms, drops the row.
func (s *Server) runCleanup(ctx context.Context, c cleanupRow) error {
	conn, err := s.openConnection(ctx, c.TenantID, c.ConnectionID)
	if err == nil {
		err = conn.delete(ctx, c.ProviderSandboxID)
	}
	if err != nil {
		_ = s.store.noteCleanupError(context.WithoutCancel(ctx), c.TenantID, c.ID, err.Error())
		return s.hideInternal("provider delete: could not load its connection", err)
	}
	return s.hideInternal("provider delete: could not record it", s.store.finishCleanup(context.WithoutCancel(ctx), c.TenantID, c.ID))
}

// cleanupSandbox runs every provider delete owed for a sandbox. Whatever
// fails here stays queued and is retried by the reconciler.
func (s *Server) cleanupSandbox(ctx context.Context, tenant, sandboxID string) error {
	owed, err := s.store.cleanupsForSandbox(ctx, tenant, sandboxID)
	if err != nil {
		return s.hideInternal("could not list owed provider deletes", err)
	}
	var errs []error
	for _, c := range owed {
		if err := s.runCleanup(ctx, c); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// disown queues and attempts the deletion of a provider sandbox that no
// sandbox row points at: one whose create finished after its caller gave up,
// or whose sandbox was deleted while it was being created.
func (s *Server) disown(tenant string, conn *connHandle, providerSandboxID, sandboxID, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), s.tune.deleteTimeout+10*time.Second)
	defer cancel()
	c, err := queueCleanup(ctx, s.store.db, tenant, conn.row.ID, providerSandboxID, sandboxID, reason, s.tune.cleanupGrace)
	if err != nil {
		s.log.Error("could not queue the deletion of a provider sandbox; it may be orphaned",
			"connection", conn.row.ID, "provider_sandbox", providerSandboxID, "sandbox", sandboxID, "error", err)
		// Still try the delete itself.
		if err := conn.delete(ctx, providerSandboxID); err != nil {
			s.log.Error("deleting the provider sandbox failed too", "provider_sandbox", providerSandboxID, "error", err)
		}
		return
	}
	if err := s.runCleanup(ctx, c); err != nil {
		s.log.Warn("provider sandbox delete failed; it stays queued", "provider_sandbox", providerSandboxID, "reason", reason, "error", err)
	}
}
