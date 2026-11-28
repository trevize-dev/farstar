package control

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The API rate limit is a token bucket per tenant, kept in memory on every
// control-plane replica and shared through the database.
//
// A replica admits a request when its bucket for the tenant holds a token.
// Once a second (rateSyncEvery) it adds the requests it admitted to its own
// row in api_rate_counts, a counter per tenant and replica that only grows,
// and reads the other replicas' rows of the tenants it saw: whatever they
// admitted since the last read is taken out of its own bucket too, down to
// minus one burst. So every replica's bucket drains at the tenant's total
// rate, not only its own share.
//
// Tolerance: nothing is shared between two syncs, so for up to one sync
// interval each of N replicas can admit a full burst plus a second of rate
// on its own: at worst (N-1) x (burst + rate) requests over the limit, once.
// Under sustained load the debits keep the total within the rate. When the
// database cannot be reached the replicas fall back to their own buckets.
// No request waits on the database.

const (
	rateSyncEvery = time.Second
	// rateForget is when a tenant's bucket and its seen counters are
	// dropped after its last request.
	rateForget = 10 * time.Minute
	// rateRowTTL is when another replica's row is no longer read, and
	// rows are deleted after rateRowGC.
	rateRowTTL = 2 * time.Minute
	rateRowGC  = time.Hour
)

type rateLimiter struct {
	replica string
	now     func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
	lastGC  time.Time
}

type bucket struct {
	tokens   float64
	last     time.Time
	touched  time.Time
	admitted int64            // admitted here since the last sync
	seen     map[string]int64 // other replica -> last counter read
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{replica: newID("rep"), now: time.Now, buckets: map[string]*bucket{}}
}

// allow takes a token from the tenant's bucket. rate and burst come from
// the tenant's limits; a rate of 0 means unlimited.
func (rl *rateLimiter) allow(tenant string, rate, burst int64) bool {
	if rate <= 0 {
		return true
	}
	if burst <= 0 {
		burst = rate
	}
	now := rl.now()
	rl.mu.Lock()
	defer rl.mu.Unlock()
	b := rl.buckets[tenant]
	if b == nil {
		b = &bucket{tokens: float64(burst), last: now, seen: map[string]int64{}}
		rl.buckets[tenant] = b
	}
	b.refill(now, rate, burst)
	b.touched = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	b.admitted++
	return true
}

func (b *bucket) refill(now time.Time, rate, burst int64) {
	if dt := now.Sub(b.last).Seconds(); dt > 0 {
		b.tokens = math.Min(float64(burst), b.tokens+dt*float64(rate))
		b.last = now
	}
}

// sync publishes what this replica admitted and debits what the others
// did. limitsFor returns a tenant's rate and burst.
func (rl *rateLimiter) sync(ctx context.Context, db *pgxpool.Pool, limitsFor func(tenant string) (rate, burst int64)) error {
	now := rl.now()
	rl.mu.Lock()
	var tenants, pub []string
	var counts []int64
	for t, b := range rl.buckets {
		if now.Sub(b.touched) > rateForget {
			delete(rl.buckets, t)
			continue
		}
		tenants = append(tenants, t)
		if b.admitted > 0 {
			pub = append(pub, t)
			counts = append(counts, b.admitted)
		}
	}
	rl.mu.Unlock()
	if len(tenants) == 0 {
		return nil
	}
	if len(pub) > 0 {
		if _, err := db.Exec(ctx, `
			INSERT INTO api_rate_counts (tenant_id, replica, admitted)
			SELECT t, $2, n FROM unnest($1::text[], $3::bigint[]) AS u(t, n)
			ON CONFLICT (tenant_id, replica) DO UPDATE
			SET admitted = api_rate_counts.admitted + EXCLUDED.admitted, updated_at = now()`,
			pub, rl.replica, counts); err != nil {
			return fmt.Errorf("publish API rate counts: %w", err)
		}
		// Published: only count what is admitted from now on.
		rl.mu.Lock()
		for i, t := range pub {
			if b := rl.buckets[t]; b != nil {
				b.admitted -= counts[i]
			}
		}
		rl.mu.Unlock()
	}
	rows, err := db.Query(ctx, `
		SELECT tenant_id, replica, admitted FROM api_rate_counts
		WHERE tenant_id = ANY($1) AND replica <> $2 AND updated_at > now() - make_interval(secs => $3)`,
		tenants, rl.replica, rateRowTTL.Seconds())
	if err != nil {
		return fmt.Errorf("read API rate counts: %w", err)
	}
	type row struct {
		tenant, replica string
		admitted        int64
	}
	var others []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.tenant, &r.replica, &r.admitted); err != nil {
			rows.Close()
			return err
		}
		others = append(others, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rl.mu.Lock()
	for _, r := range others {
		b := rl.buckets[r.tenant]
		if b == nil {
			continue
		}
		prev, known := b.seen[r.replica]
		b.seen[r.replica] = r.admitted
		if !known || r.admitted <= prev {
			// First sight of that replica: its past is not ours to
			// charge. A smaller counter is a row that was recreated.
			continue
		}
		rate, burst := limitsFor(r.tenant)
		if rate <= 0 {
			continue
		}
		if burst <= 0 {
			burst = rate
		}
		b.refill(now, rate, burst)
		b.tokens = math.Max(-float64(burst), b.tokens-float64(r.admitted-prev))
	}
	gc := now.Sub(rl.lastGC) > rateRowGC
	if gc {
		rl.lastGC = now
	}
	rl.mu.Unlock()
	if gc {
		if _, err := db.Exec(ctx, `DELETE FROM api_rate_counts WHERE updated_at < now() - make_interval(secs => $1)`, rateRowGC.Seconds()); err != nil {
			return fmt.Errorf("delete old API rate counts: %w", err)
		}
	}
	return nil
}

// rateLimited is the error of a request over the API rate limit.
func rateLimited(rate, burst int64) error {
	return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf(
		"the %s limit of this account (%d per second, %s %d) is exceeded: slow down and retry in a second",
		LimitAPIRate, rate, LimitAPIBurst, burst))
}

// syncRates runs the rate limiter's sync until ctx is done.
func (s *Server) syncRates(ctx context.Context) {
	t := time.NewTicker(rateSyncEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := s.rates.sync(ctx, s.store.db, func(tenant string) (int64, int64) {
			l := s.rateLimitsOf(tenant)
			return l[LimitAPIRate], l[LimitAPIBurst]
		})
		if err != nil && ctx.Err() == nil {
			s.log.Warn("API rate limit sync failed; replicas limit on their own until it works again", "error", err)
		}
	}
}

// rateLimitsOf returns the limits last seen for a tenant by the auth
// interceptor, or the server's defaults.
func (s *Server) rateLimitsOf(tenant string) Limits {
	s.rateLimitsMu.Lock()
	defer s.rateLimitsMu.Unlock()
	if l, ok := s.rateLimitsSeen[tenant]; ok {
		return l
	}
	return s.serverLimits()
}

func (s *Server) noteRateLimits(tenant string, l Limits) {
	s.rateLimitsMu.Lock()
	defer s.rateLimitsMu.Unlock()
	if s.rateLimitsSeen == nil || len(s.rateLimitsSeen) > 100_000 {
		s.rateLimitsSeen = map[string]Limits{}
	}
	s.rateLimitsSeen[tenant] = l
}
