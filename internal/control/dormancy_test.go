package control

import (
	"context"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
)

func TestDormancyStates(t *testing.T) {
	d := newDormancy()
	if d.isDormant() {
		t.Fatal("a new control plane is dormant")
	}
	if err := d.waitAwake(context.Background()); err != nil {
		t.Fatalf("waitAwake on an awake control plane: %v", err)
	}
	if d.quietFor() < time.Hour {
		t.Error("quietFor without any request is short")
	}

	d.sleep()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := d.waitAwake(ctx); err == nil {
		t.Fatal("waitAwake returned while dormant")
	}

	woke := make(chan error, 1)
	go func() { woke <- d.waitAwake(context.Background()) }()
	d.touch()
	select {
	case <-d.nudge:
	default:
		t.Fatal("a request did not nudge the dormant control plane")
	}
	if d.quietFor() > time.Second {
		t.Error("quietFor did not restart at the request")
	}
	d.wakeUp()
	select {
	case err := <-woke:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waitAwake did not return after wakeUp")
	}
	// Both are idempotent.
	d.wakeUp()
	d.sleep()
	d.sleep()
	d.wakeUp()
	if d.isDormant() {
		t.Fatal("dormant after wakeUp")
	}
}

func TestPendingWork(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	work := func() workState {
		t.Helper()
		w, err := e.s.store.pendingWork(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	if w := work(); w.busy || !w.next.IsZero() {
		t.Fatalf("empty database: %+v, want no work", w)
	}

	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	if !work().busy {
		t.Error("a running sandbox is not work")
	}

	// A stopped sandbox is only work when it expires.
	expires := time.Now().Add(time.Hour).Truncate(time.Microsecond)
	e.exec(`UPDATE sandboxes SET state = 'stopped', expires_at = $2 WHERE id = $1`, sb.Id, expires)
	if w := work(); w.busy || !w.next.Equal(expires) {
		t.Errorf("stopped sandbox: %+v, want idle until %v", w, expires)
	}

	soon := time.Now().Add(time.Minute).Truncate(time.Microsecond)
	e.exec(`INSERT INTO provider_cleanups (tenant_id, connection_id, provider_sandbox_id, next_attempt_at)
		SELECT tenant_id, connection_id, 'gone', $2 FROM sandboxes WHERE id = $1`, sb.Id, soon)
	if w := work(); w.busy || !w.next.Equal(soon) {
		t.Errorf("queued cleanup: %+v, want idle until %v", w, soon)
	}
	e.exec(`DELETE FROM provider_cleanups`)

	if _, err := tn.pools.PutPool(ctx, connect.NewRequest(&farstarv1.PutPoolRequest{Name: "warm", Connection: "main", Size: 1})); err != nil {
		t.Fatal(err)
	}
	if !work().busy {
		t.Error("a warm pool is not work")
	}
	e.exec(`UPDATE pools SET size = 0`)
	e.exec(`UPDATE tenants SET deletion_requested_at = now() WHERE id = $1`, tn.id)
	if !work().busy {
		t.Error("a tenant being deleted is not work")
	}
}

// Without work and requests the control plane goes dormant: the loops stop
// and /healthz answers without the database. A request wakes it, and so does
// the safety wake-up for work written behind its back.
func TestRunDormant(t *testing.T) {
	e := newEnv(t)
	e.s.tune.dormantCheckEvery = 50 * time.Millisecond
	e.s.tune.dormantWakeEvery = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.s.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	eventually(t, "the control plane to go dormant", e.s.dorm.isDormant)
	resp, err := http.Get(e.api.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz while dormant: %d", resp.StatusCode)
	}
	if e.s.dorm.quietFor() < time.Hour {
		t.Error("/healthz counted as a request")
	}

	// A request wakes it; a running sandbox keeps it awake.
	tn := e.newTenant()
	b := newBackend(t)
	tn.connect("main", b, 0)
	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x", Lifetime: durationpb.New(time.Hour)}).Sandbox
	eventually(t, "a request to wake the control plane", func() bool { return !e.s.dorm.isDormant() })
	time.Sleep(300 * time.Millisecond)
	if e.s.dorm.isDormant() {
		t.Fatal("dormant with a running sandbox")
	}

	// Once the sandbox is gone it goes dormant again.
	if _, err := tn.sandboxes.DeleteSandbox(ctx, connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	eventually(t, "dormant again after the delete", e.s.dorm.isDormant)
}

// Work written straight to the database, as the operator CLI does, is found
// by the safety wake-up.
func TestRunDormantSafetyWake(t *testing.T) {
	e := newEnv(t)
	e.s.tune.dormantCheckEvery = 50 * time.Millisecond
	e.s.tune.dormantWakeEvery = 100 * time.Millisecond
	tn := e.newTenant()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.s.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	eventually(t, "the control plane to go dormant", e.s.dorm.isDormant)
	e.exec(`UPDATE tenants SET deletion_requested_at = now() WHERE id = $1`, tn.id)
	eventually(t, "the deletion to be processed", func() bool {
		return e.count(`SELECT count(*) FROM tenants WHERE id = $1 AND deletion_requested_at IS NOT NULL`, tn.id) == 0
	})
}
