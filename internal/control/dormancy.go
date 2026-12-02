package control

import (
	"context"
	"sync"
	"time"
)

// Dormancy lets the database sleep while the control plane has nothing to
// do. Serverless Postgres (Neon) suspends its compute after a few minutes
// without a query and bills nothing while suspended, but the reconciler
// loops query every few seconds whether or not there is work, and so did
// the health check.
//
// So the control plane goes dormant when the database holds no work for the
// reconciler (pendingWork) and no request came in for a while: the loops
// stop and /healthz stops pinging the database. It wakes up for the next
// request, at the earliest deadline the database named (a stopped sandbox
// that expires, a provider delete to retry) and, as a safety net for work
// written to the database by another process such as the operator CLI,
// after dormantWakeEvery at the latest. Each replica decides on its own.
type dormancy struct {
	mu      sync.Mutex
	dormant bool
	// awake is closed while the control plane is awake; the loops wait on
	// it.
	awake chan struct{}
	// lastRequest is when the last request came in.
	lastRequest time.Time
	// nudge wakes a dormant control plane. touch always sends to it, so a
	// request that arrives while the supervisor is deciding is not lost.
	nudge chan struct{}
	now   func() time.Time
}

func newDormancy() *dormancy {
	awake := make(chan struct{})
	close(awake)
	return &dormancy{awake: awake, nudge: make(chan struct{}, 1), now: time.Now}
}

// touch records a request and wakes the control plane if it is dormant.
func (d *dormancy) touch() {
	d.mu.Lock()
	d.lastRequest = d.now()
	d.mu.Unlock()
	select {
	case d.nudge <- struct{}{}:
	default:
	}
}

// quietFor reports how long no request came in.
func (d *dormancy) quietFor() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lastRequest.IsZero() {
		return time.Duration(1<<63 - 1)
	}
	return d.now().Sub(d.lastRequest)
}

// isDormant reports whether the control plane is dormant.
func (d *dormancy) isDormant() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dormant
}

// waitAwake blocks while the control plane is dormant.
func (d *dormancy) waitAwake(ctx context.Context) error {
	d.mu.Lock()
	awake := d.awake
	d.mu.Unlock()
	select {
	case <-awake:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *dormancy) sleep() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.dormant {
		d.dormant = true
		d.awake = make(chan struct{})
	}
}

func (d *dormancy) wakeUp() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.dormant {
		d.dormant = false
		close(d.awake)
	}
}

// drainNudge forgets requests that came in before now: quietFor accounts
// for them.
func (d *dormancy) drainNudge() {
	select {
	case <-d.nudge:
	default:
	}
}

// workState is what pendingWork found.
type workState struct {
	// busy: there is work the loops must keep looking at (sandboxes being
	// created or running, warm pools, tenants being deleted).
	busy bool
	// next is the earliest time work becomes due, or zero for none.
	next time.Time
}

// pendingWork tells whether the reconciler has work now or later. It is one
// query that only reads.
func (st *store) pendingWork(ctx context.Context) (workState, error) {
	var w workState
	var next *time.Time
	err := st.db.QueryRow(ctx, `
		SELECT
		    EXISTS (SELECT 1 FROM sandboxes WHERE state IN ('pending', 'provisioning', 'running'))
		    OR EXISTS (SELECT 1 FROM sandboxes WHERE unassigned AND state = 'stopped')
		    OR EXISTS (SELECT 1 FROM pools WHERE size > 0)
		    OR EXISTS (SELECT 1 FROM tenants WHERE deletion_requested_at IS NOT NULL),
		    LEAST(
		        (SELECT min(expires_at) FROM sandboxes WHERE state = 'stopped' AND expires_at IS NOT NULL),
		        (SELECT min(next_attempt_at) FROM provider_cleanups),
		        (SELECT min(expires_at) FROM auth_pending),
		        (SELECT min(expires_at) FROM auth_codes))`).Scan(&w.busy, &next)
	if next != nil {
		w.next = *next
	}
	return w, err
}

// superviseDormancy puts the control plane to sleep when there is nothing to
// do and wakes it up again. It runs beside the loops in Run.
func (s *Server) superviseDormancy(ctx context.Context) {
	if s.tune.dormantCheckEvery <= 0 {
		return
	}
	d := s.dorm
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.tune.dormantCheckEvery):
		}
		d.drainNudge()
		if d.quietFor() < s.tune.dormantCheckEvery {
			continue
		}
		w, err := s.store.pendingWork(ctx)
		if err != nil {
			if ctx.Err() == nil {
				s.log.Warn("could not check for reconciler work; staying awake", "error", err)
			}
			continue
		}
		if w.busy {
			continue
		}
		wakeIn := s.tune.dormantWakeEvery
		if !w.next.IsZero() {
			wakeIn = max(0, min(wakeIn, time.Until(w.next)))
		}
		d.sleep()
		s.log.Info("control plane is dormant: no reconciler work, the database may sleep", "wake_in", wakeIn.Round(time.Second))
		reason := "scheduled"
		select {
		case <-ctx.Done():
			d.wakeUp()
			return
		case <-time.After(wakeIn):
		case <-d.nudge:
			reason = "request"
		}
		d.wakeUp()
		s.log.Info("control plane is awake", "reason", reason)
	}
}
