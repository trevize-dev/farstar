package control

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"farstar.sh/farstar/internal/provider"
)

// Labels set on every provider sandbox, so an operator can map a provider
// resource back to Farstar.
const (
	labelSandboxID = "farstar-sandbox-id"
	labelTenantID  = "farstar-tenant-id"
)

// createPlan is everything needed to turn a PENDING row into a running
// sandbox. The environment is only ever held here, in memory: it is passed
// to the provider and not stored.
type createPlan struct {
	sb          sandboxRow
	env         map[string]string
	snapshotRef string
	// candidates are the connections to try, in order.
	candidates []connectionRow
	// caCert is the grant CA to install, or empty.
	caCert string
	// pool is set when warming a pool sandbox.
	pool *poolRow
}

// createFailure is why a create did not produce a running sandbox.
type createFailure struct {
	kind string
	msg  string
}

func (f *createFailure) Error() string { return f.msg }

// placement is a candidate with its breaker state at selection time.
type placement struct {
	row connectionRow
	// trial means the breaker is half-open: the candidate may only be used
	// by the one create that claims the trial.
	trial bool
}

// orderCandidates applies the circuit breakers. Connections with an open
// breaker are left out; half-open ones stay in as trials. When that leaves
// nothing, every candidate is used as a last resort.
func (s *Server) orderCandidates(rows []connectionRow) (out []placement, lastResort bool) {
	now := time.Now()
	for _, r := range rows {
		switch {
		case r.BreakerOpenedAt == nil:
			out = append(out, placement{row: r})
		case now.Sub(*r.BreakerOpenedAt) >= s.tune.breakerCooldown:
			out = append(out, placement{row: r, trial: true})
		}
	}
	if len(out) > 0 {
		return out, false
	}
	for _, r := range rows {
		out = append(out, placement{row: r})
	}
	return out, true
}

// unsupported says why a connection cannot host the sandbox, or returns "".
// Checking here keeps a request that one provider cannot serve from being
// rejected outright instead of moving on to a provider that can.
func unsupported(caps provider.Capabilities, p *createPlan) string {
	sb := &p.sb
	switch {
	case sb.GPU != "" && !caps.GPU:
		return "the provider has no GPU support"
	case sb.Region != "" && len(caps.Regions) > 0 && !slices.Contains(caps.Regions, sb.Region):
		return fmt.Sprintf("the provider has no region %q", sb.Region)
	case caps.MaxLifetime > 0 && time.Duration(sb.LifetimeSeconds)*time.Second > caps.MaxLifetime:
		return fmt.Sprintf("the provider limits sandbox lifetime to %s", caps.MaxLifetime)
	case p.snapshotRef != "" && !caps.Snapshot:
		return "the provider cannot restore snapshots"
	}
	return ""
}

// providerSpec builds the driver request for one placement attempt.
func providerSpec(p *createPlan, caps provider.Capabilities, attempt int) provider.Spec {
	sb := &p.sb
	labels := maps.Clone(sb.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels[labelSandboxID] = sb.ID
	labels[labelTenantID] = sb.TenantID

	// A sandbox without an expiry should live as long as the provider
	// allows, not as long as the provider's (often short) default.
	lifetime := time.Duration(sb.LifetimeSeconds) * time.Second
	if lifetime == 0 {
		lifetime = caps.MaxLifetime
	}
	spec := provider.Spec{
		Snapshot:       p.snapshotRef,
		CPU:            sb.CPU,
		MemoryMB:       int(sb.MemoryMB),
		DiskGB:         int(sb.DiskGB),
		GPU:            sb.GPU,
		Region:         sb.Region,
		Env:            p.env,
		Labels:         labels,
		IdempotencyKey: fmt.Sprintf("%s-%d", sb.ID, attempt),
		AutoStopAfter:  time.Duration(sb.AutoStopSeconds) * time.Second,
		Lifetime:       lifetime,
	}
	if p.snapshotRef == "" {
		spec.Image = sb.Image
	}
	return spec
}

// startProvision runs provision in the background and returns a channel that
// is closed when it is done. The work runs under the server's lifetime, not
// the request's: a caller that goes away does not abort its sandbox.
func (s *Server) startProvision(p createPlan) <-chan struct{} {
	done := make(chan struct{})
	spawned := s.spawn(func(ctx context.Context) {
		defer close(done)
		if err := s.provision(ctx, p); err != nil {
			s.log.Warn("sandbox was not created", "sandbox", p.sb.ID, "tenant", p.sb.TenantID, "error", err)
			var cf *createFailure
			if !errors.As(err, &cf) {
				// A database error cut provision short. Do not leave the
				// row PENDING or PROVISIONING for its caller to wait on.
				s.abandonCreate(p.sb.TenantID, p.sb.ID)
			}
		}
	})
	if !spawned {
		// The server is closing: nothing was created at a provider yet.
		if _, _, err := s.store.failSandbox(context.Background(), p.sb.TenantID, p.sb.ID,
			"the control plane shut down before the sandbox could be created", kindShutdown, true, 0); err != nil {
			s.log.Warn("could not fail a sandbox at shutdown; the reconciler will", "sandbox", p.sb.ID, "error", err)
		}
		close(done)
	}
	return done
}

// abandonCreate fails a sandbox whose provision stopped on an error of the
// control plane itself, queuing the delete of its provider sandbox, and tries
// that delete. When the database is still unavailable the row stays as it is
// and failStuck fails it later.
func (s *Server) abandonCreate(tenant, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), s.tune.deleteTimeout+10*time.Second)
	defer cancel()
	_, ok, err := s.store.failSandbox(ctx, tenant, id, "the control plane could not record the sandbox's progress", string(provider.KindUnavailable), false, s.tune.cleanupGrace)
	if err != nil {
		s.log.Error("could not fail an abandoned create; the reconciler will", "sandbox", id, "error", err)
		return
	}
	if ok {
		s.dropSandbox(ctx, tenant, id)
	}
}

// provision takes a PENDING sandbox to RUNNING: it tries the placement
// candidates in order, fails over on capacity, rate-limit, availability and
// credential errors, and installs the agent. Whenever it gives up on a
// provider sandbox it queues and attempts its deletion first.
//
// No lock, transaction or pooled connection is held across a provider call,
// and every provider call has its own deadline.
func (s *Server) provision(ctx context.Context, p createPlan) error {
	tenant, id := p.sb.TenantID, p.sb.ID
	// Give up before the reconciler declares the sandbox stuck.
	ctx, cancel := context.WithDeadline(ctx, p.sb.CreatedAt.Add(s.tune.stuckAfter*9/10))
	defer cancel()
	// State changes must also be written when ctx is done.
	bg := context.WithoutCancel(ctx)

	seq := int32(0)
	record := func(c *connectionRow, started time.Time, kind, msg string) {
		seq++
		err := s.store.insertAttempt(bg, tenant, attemptRow{
			SandboxID: id, Seq: seq, ConnectionID: c.ID, Provider: c.Provider,
			Error: msg, ErrorKind: kind, Duration: time.Since(started),
		})
		if err != nil {
			s.log.Error("could not record placement attempt", "sandbox", id, "error", err)
		}
	}
	// cleanup runs the provider deletes queued for this sandbox.
	cleanup := func() {
		cctx, cancel := context.WithTimeout(bg, s.tune.deleteTimeout+10*time.Second)
		defer cancel()
		if err := s.cleanupSandbox(cctx, tenant, id); err != nil {
			s.log.Warn("provider sandbox delete failed; it stays queued", "sandbox", id, "error", err)
		}
	}
	gone := &createFailure{kind: kindLost, msg: "the sandbox was deleted or failed while it was being created"}

	last := &createFailure{kind: kindNoPlacement, msg: "no provider connection is available"}
	candidates, lastResort := s.orderCandidates(p.candidates)
	for _, cand := range candidates {
		if ctx.Err() != nil {
			break
		}
		started := time.Now()
		row := cand.row
		if cand.trial && !lastResort {
			ok, err := s.store.breakerClaimTrial(bg, tenant, row.ID, s.tune.breakerCooldown)
			if err != nil {
				return err
			}
			if !ok {
				last = &createFailure{kind: string(provider.KindUnavailable), msg: fmt.Sprintf("connection %s is unhealthy and another create is already probing it", row.Name)}
				record(&row, started, last.kind, last.msg)
				continue
			}
		}

		conn, err := s.open(row)
		if err != nil {
			last = &createFailure{kind: string(provider.KindOf(err)), msg: err.Error()}
			record(&row, started, last.kind, last.msg)
			continue
		}
		caps := conn.drv.Capabilities()
		if why := unsupported(caps, &p); why != "" {
			last = &createFailure{kind: string(provider.KindUnsupported), msg: fmt.Sprintf("connection %s: %s", row.Name, why)}
			record(&row, started, last.kind, last.msg)
			continue
		}

		psb, err := conn.create(ctx, providerSpec(&p, caps, int(seq)+1), func(late provider.Sandbox) {
			s.disown(tenant, conn, late.ID, id, "create finished after its deadline")
		})
		if err != nil {
			last = &createFailure{kind: string(provider.KindOf(err)), msg: err.Error()}
			record(&row, started, last.kind, last.msg)
			if isProviderError(err) && provider.KindOf(err) == provider.KindUnsupported {
				// This provider lacks something the request needs; another
				// may not. It says nothing about the connection's health.
				continue
			}
			if !failsOver(err) {
				break // the request can never succeed as written
			}
			if err := s.store.breakerFailure(bg, tenant, row.ID, s.tune.breakerThreshold); err != nil {
				s.log.Error("could not record breaker failure", "connection", row.ID, "error", err)
			}
			continue
		}

		// From here on a provider sandbox exists. Record it at once, so that
		// whatever happens next, the row or the cleanup queue points at it.
		if _, ok, err := s.store.toProvisioning(bg, tenant, id, &row, psb.ID, psb.Region); err != nil || !ok {
			s.disown(tenant, conn, psb.ID, id, "sandbox no longer pending")
			if err != nil {
				return err
			}
			record(&row, started, gone.kind, gone.msg)
			return gone
		}

		tokenExpiry := s.agentTokenExpiry(&p.sb)
		berr := s.bootstrap(ctx, conn, bootstrapInput{
			tenant: tenant, sandboxID: id, providerSandboxID: psb.ID,
			tokenExpiry: tokenExpiry, caCert: p.caCert,
		})
		if berr == nil {
			// Only a sandbox that came up all the way closes the breaker: a
			// connection whose creates work but whose sandboxes never run
			// the agent is not healthy.
			if err := s.store.breakerSuccess(bg, tenant, row.ID); err != nil {
				s.log.Error("could not record breaker success", "connection", row.ID, "error", err)
			}
			// The attempt is recorded before the state flips, so whoever
			// sees RUNNING also sees the attempt that got it there.
			record(&row, started, "", "")
			_, ok, err := s.store.toRunning(bg, tenant, id, tokenExpiry)
			if err != nil {
				return err // the reconciler fails the row and cleans up
			}
			if !ok {
				// Deleted or failed meanwhile; that transition queued the
				// provider delete.
				cleanup()
				return gone
			}
			return nil
		}

		last = &createFailure{kind: bootstrapKind(berr), msg: fmt.Sprintf("connection %s: %v", row.Name, berr)}
		record(&row, started, last.kind, last.msg)
		_, ok, err := s.store.backToPending(bg, tenant, id, s.tune.cleanupGrace)
		cleanup()
		if err != nil {
			return err
		}
		if !ok {
			return gone
		}
	}

	switch {
	case s.base.Err() != nil:
		last = &createFailure{kind: kindShutdown, msg: "the control plane shut down while the sandbox was being created"}
	case ctx.Err() != nil:
		last = &createFailure{kind: kindTimeout, msg: fmt.Sprintf("the sandbox was not running after %s; last error: %s", s.tune.stuckAfter*9/10, last.msg)}
	}
	if _, _, err := s.store.failSandbox(bg, tenant, id, last.msg, last.kind, false, s.tune.cleanupGrace); err != nil {
		return err
	}
	cleanup()
	if p.pool != nil {
		if err := s.store.setPoolBackoff(bg, tenant, p.pool.ID, s.tune.poolBackoff); err != nil {
			s.log.Error("could not back off pool refill", "pool", p.pool.Name, "error", err)
		}
	}
	return last
}
