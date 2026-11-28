package control

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/provider"
	"farstar.sh/farstar/internal/token"
)

// The reconciler makes the database and the providers agree. Every pass is
// safe to run on several replicas at once: work is either an idempotent,
// row-locked state transition, or claimed with FOR UPDATE SKIP LOCKED. Nothing
// it needs is kept only in memory.

// reconcileBatch bounds how many rows one pass takes.
const reconcileBatch = 100

// reconcileParallel bounds how many items of a pass run at once. It stays
// well below the per-connection bulkhead (maxInFlight), so a pass whose rows
// all sit on one connection does not fill that connection's slots and make
// its own calls, or the API's, fail fast.
const reconcileParallel = 16

// each runs fn for the items, at most reconcileParallel at a time, and waits.
// Provider calls inside fn are bounded by their deadlines and by the
// per-connection bulkhead, so a provider that hangs delays a pass by a few
// deadlines at most and takes no capacity from other connections.
func each[T any](items []T, fn func(T)) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, reconcileParallel)
	for _, it := range items {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			fn(it)
		})
	}
	wg.Wait()
}

// dropSandbox runs the provider deletes owed for a sandbox and logs a failure;
// what fails stays queued for retryCleanups.
func (s *Server) dropSandbox(ctx context.Context, tenant, id string) {
	if err := s.cleanupSandbox(ctx, tenant, id); err != nil {
		s.log.Warn("provider sandbox delete failed; it stays queued", "sandbox", id, "error", err)
	}
}

// reapExpired deletes sandboxes past their expires_at.
func (s *Server) reapExpired(ctx context.Context) error {
	rows, err := s.store.expiredSandboxes(ctx, reconcileBatch)
	if err != nil {
		return err
	}
	each(rows, func(sb sandboxRow) {
		// Another replica may reap the same rows: only the one whose
		// transition applied logs it and runs the provider delete.
		applied, err := s.store.expireSandbox(ctx, sb.TenantID, sb.ID, s.tune.cleanupGrace)
		if err != nil {
			s.log.Error("could not delete expired sandbox", "sandbox", sb.ID, "error", err)
			return
		}
		if !applied {
			return
		}
		s.log.Info("sandbox expired", "sandbox", sb.ID, "tenant", sb.TenantID)
		s.dropSandbox(ctx, sb.TenantID, sb.ID)
	})
	return nil
}

// failStuck fails sandboxes whose creation did not settle in time, for
// example because the replica creating them died, and deletes their provider
// sandbox.
func (s *Server) failStuck(ctx context.Context) error {
	rows, err := s.store.stuckSandboxes(ctx, s.tune.stuckAfter, reconcileBatch)
	if err != nil {
		return err
	}
	each(rows, func(sb sandboxRow) {
		msg := "the sandbox was not running after " + s.tune.stuckAfter.String()
		if _, ok, err := s.store.failSandbox(ctx, sb.TenantID, sb.ID, msg, kindTimeout, false, s.tune.cleanupGrace); err != nil || !ok {
			if err != nil {
				s.log.Error("could not fail stuck sandbox", "sandbox", sb.ID, "error", err)
			}
			return
		}
		s.log.Warn("sandbox was stuck while being created", "sandbox", sb.ID, "tenant", sb.TenantID, "state", sb.State)
		s.dropSandbox(ctx, sb.TenantID, sb.ID)
	})
	return nil
}

// retryCleanups retries queued provider deletes.
func (s *Server) retryCleanups(ctx context.Context) error {
	rows, err := s.store.claimDueCleanups(ctx, reconcileBatch, s.tune.cleanupRetry)
	if err != nil {
		return err
	}
	each(rows, func(c cleanupRow) {
		if err := s.runCleanup(ctx, c); err != nil {
			s.log.Warn("provider sandbox delete failed; it will be retried",
				"connection", c.ConnectionID, "provider_sandbox", c.ProviderSandboxID, "attempts", c.Attempts, "error", err)
		}
	})
	return nil
}

// reconcilePools replaces pooled sandboxes that are too old and creates new
// ones for pools that are short.
func (s *Server) reconcilePools(ctx context.Context) error {
	stale, err := s.store.staleUnassigned(ctx, reconcileBatch)
	if err != nil {
		return err
	}
	each(stale, func(sb sandboxRow) {
		// Locking the row decides the race with a concurrent claim: if the
		// claim won, the sandbox is no longer unassigned and is left alone.
		_, applied, err := s.store.retireIfUnassigned(ctx, sb.TenantID, sb.ID, s.tune.cleanupGrace)
		if err != nil {
			s.log.Error("could not retire pooled sandbox", "sandbox", sb.ID, "error", err)
			return
		}
		if applied {
			s.dropSandbox(ctx, sb.TenantID, sb.ID)
		}
	})

	planned, pools, err := s.store.planRefills(ctx, s.tune.poolBurst, s.poolRoom)
	if err != nil {
		return err
	}
	for _, sb := range planned {
		pool := pools[*sb.PoolID]
		plan := createPlan{sb: sb, pool: &pool}
		conn, err := s.store.connection(ctx, sb.TenantID, pool.ConnectionID)
		switch {
		case err == nil:
			plan.candidates = []connectionRow{conn}
		case !errors.Is(err, errNotFound):
			// Leave the row; failStuck clears it and the pool is refilled.
			s.log.Error("could not load pool connection", "pool", pool.Name, "error", err)
			continue
		}
		s.startProvision(plan)
	}
	return nil
}

// checkLiveness compares RUNNING sandboxes with their provider: one that is
// gone or in an error state becomes FAILED, one the provider stopped
// (auto-stop) becomes STOPPED. A pool sandbox that nobody holds is failed and
// deleted instead of stopped. Sandboxes under an operation lease are skipped
// (see claimLivenessBatch).
func (s *Server) checkLiveness(ctx context.Context) error {
	rows, err := s.store.claimLivenessBatch(ctx, s.tune.livenessEvery, reconcileBatch)
	if err != nil {
		return err
	}
	each(rows, func(sb sandboxRow) {
		conn, err := s.openConnection(ctx, sb.TenantID, sb.ConnectionID)
		if err != nil {
			s.log.Warn("cannot check sandbox: its connection cannot be opened", "sandbox", sb.ID, "error", err)
			return
		}
		psb, err := conn.get(ctx, sb.ProviderSandboxID)
		switch {
		case err != nil && isProviderError(err) && provider.KindOf(err) == provider.KindNotFound:
			if _, ok, err := s.store.failSandbox(ctx, sb.TenantID, sb.ID, "the provider sandbox no longer exists", kindLost, true, 0); err != nil {
				s.log.Error("could not fail lost sandbox", "sandbox", sb.ID, "error", err)
			} else if ok {
				s.log.Warn("sandbox is gone at the provider", "sandbox", sb.ID, "tenant", sb.TenantID)
			}
		case err != nil:
			// Unknown is not gone: try again next time.
			s.log.Debug("sandbox liveness check failed", "sandbox", sb.ID, "error", err)
		case sb.Unassigned && (psb.State == provider.StateStopped || psb.State == provider.StateError):
			// A pool sandbox nobody holds is of no use stopped: nothing
			// would ever start it again. Fail it and delete it; the pool
			// is refilled.
			msg := "the provider stopped the sandbox while it was in the pool"
			if psb.State == provider.StateError {
				msg = "the sandbox failed at the provider while it was in the pool"
			}
			s.failAndDrop(ctx, &sb, msg)
			s.wake()
		case psb.State == provider.StateError:
			s.failAndDrop(ctx, &sb, "the sandbox failed at the provider")
		case psb.State == provider.StateStopped:
			if _, _, err := s.store.stopSandbox(ctx, sb.TenantID, sb.ID); err != nil {
				s.log.Error("could not mark sandbox stopped", "sandbox", sb.ID, "error", err)
			}
		}
	})
	return nil
}

// failAndDrop fails a running sandbox that is broken at the provider and
// deletes it there.
func (s *Server) failAndDrop(ctx context.Context, sb *sandboxRow, msg string) {
	_, ok, err := s.store.failSandbox(ctx, sb.TenantID, sb.ID, msg, kindLost, false, s.tune.cleanupGrace)
	if err != nil {
		s.log.Error("could not fail sandbox", "sandbox", sb.ID, "error", err)
		return
	}
	if ok {
		s.log.Warn("sandbox failed at the provider", "sandbox", sb.ID, "tenant", sb.TenantID, "reason", msg)
		s.dropSandbox(ctx, sb.TenantID, sb.ID)
	}
}

// renewTokens replaces the agent token of running sandboxes well before it
// expires, so a sandbox keeps its relay connection for as long as it lives.
//
// The new token is pushed to the agent through the relay. The agent
// re-authenticates its open tunnels with it, which nothing in flight notices,
// and uses it for later reconnects. When the agent cannot be reached that way
// and the old token is about to run out (or already has: the agent is then
// locked out of the relay), the agent is restarted through the provider with
// a fresh token instead.
func (s *Server) renewTokens(ctx context.Context) error {
	rows, err := s.store.claimTokenRenewals(ctx, s.tune.tokenRenewBefore, s.tune.tokenRetryEvery, reconcileBatch)
	if err != nil {
		return err
	}
	each(rows, func(sb sandboxRow) {
		if err := s.renewToken(ctx, &sb); err != nil {
			s.log.Warn("could not renew agent token; it will be retried", "sandbox", sb.ID, "tenant", sb.TenantID,
				"expires_at", sb.AgentTokenExpiresAt, "error", err)
		}
	})
	return nil
}

func (s *Server) renewToken(ctx context.Context, sb *sandboxRow) error {
	expiry := s.agentTokenExpiry(sb)
	if !expiry.After(time.Now()) {
		// The sandbox itself has expired: a token would be born expired and
		// a restart would wait for an agent that cannot connect. The reaper
		// deletes the sandbox.
		return nil
	}
	next, err := s.signToken(sb.TenantID, sb.ID, expiry, token.ScopeAgent)
	if err != nil {
		return err
	}
	// The new token is also the credential for handing it over: only an
	// agent-scope token for the sandbox may replace the agent's token.
	rc := &agentapi.Client{RelayURL: s.relayURL.String(), Sandbox: sb.ID, Token: next, HTTP: s.httpc}
	pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	_, pushErr := rc.ReplaceToken(pctx, next)
	cancel()
	if pushErr == nil {
		s.stats.tokenPushes.Add(1)
		return s.store.setAgentTokenExpiry(context.WithoutCancel(ctx), sb.TenantID, sb.ID, expiry)
	}

	urgent := sb.AgentTokenExpiresAt == nil || time.Until(*sb.AgentTokenExpiresAt) < s.tune.tokenRenewUrgent
	if !urgent {
		return fmt.Errorf("push through the relay: %w", pushErr)
	}
	// Last resort: start the agent again through the provider. Hold the
	// operation lease so this does not interleave with a stop or a start.
	holder, err := s.store.acquireLease(ctx, sb.TenantID, sb.ID, s.tune.opLease)
	if err != nil || holder == "" {
		return fmt.Errorf("push through the relay: %w (restart postponed: the sandbox is busy)", pushErr)
	}
	defer func() { _ = s.store.releaseLease(context.WithoutCancel(ctx), sb.TenantID, sb.ID, holder) }()
	cur, err := s.store.sandboxAny(ctx, sb.TenantID, sb.ID)
	if err != nil || cur.State != stateRunning {
		return err
	}
	conn, err := s.openConnection(ctx, sb.TenantID, sb.ConnectionID)
	if err != nil {
		return err
	}
	caCert, err := s.store.grantCACert(ctx, sb.TenantID, sb.ID)
	if err != nil && !errors.Is(err, errNotFound) {
		return err
	}
	err = s.bootstrap(ctx, conn, bootstrapInput{
		tenant: sb.TenantID, sandboxID: sb.ID, providerSandboxID: sb.ProviderSandboxID,
		tokenExpiry: expiry, caCert: caCert,
	})
	if err != nil {
		return fmt.Errorf("push through the relay: %v; restart through the provider: %w", pushErr, err)
	}
	s.stats.tokenRestarts.Add(1)
	s.log.Warn("agent was restarted to give it a fresh token", "sandbox", sb.ID, "tenant", sb.TenantID, "push_error", pushErr)
	return s.store.setAgentTokenExpiry(context.WithoutCancel(ctx), sb.TenantID, sb.ID, expiry)
}
