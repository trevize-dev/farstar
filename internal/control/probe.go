package control

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/provider"
)

// defaultProbeImage is used by TestConnection on providers that take OCI
// images. Providers without custom images get their default template.
const defaultProbeImage = "debian:stable-slim"

// Probe step names, in the order they run.
const (
	probeCreate    = "create"
	probeExec      = "exec"
	probeWriteFile = "write_file"
	probeAgent     = "agent"
	probeDelete    = "delete"
)

const probeFilePath = sandboxDir + "/probe.txt"

// TestConnection implements farstar.v1.ConnectionService: the conformance
// probe. It creates a real sandbox on the connection and exercises exactly
// what the control plane relies on. The steps are always reported in the
// same order; a step that could not run because an earlier one failed is
// reported as failed with that reason. The sandbox is always deleted.
func (a connectionAPI) TestConnection(ctx context.Context, req *connect.Request[farstarv1.TestConnectionRequest]) (*connect.Response[farstarv1.TestConnectionResponse], error) {
	s, tenant := a.s, tenantFrom(ctx)
	row, err := s.connectionByRef(ctx, tenant, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	out := &farstarv1.TestConnectionResponse{Ok: true}
	step := func(name string, fn func() error) bool {
		started := time.Now()
		err := fn()
		st := &farstarv1.ProbeStep{Name: name, Ok: err == nil, Duration: durationpb.New(time.Since(started))}
		if err != nil {
			st.Error = err.Error()
			out.Ok = false
		}
		out.Steps = append(out.Steps, st)
		return err == nil
	}
	skip := func(why string, names ...string) {
		for _, name := range names {
			out.Steps = append(out.Steps, &farstarv1.ProbeStep{Name: name, Error: "not run: " + why})
		}
		out.Ok = false
	}

	// The probe sandbox has an ID like any other so tokens can be bound to
	// it, but no sandbox row: it is only ever tracked by its cleanup row.
	probeID := newID("prb")
	var conn *connHandle
	var psb provider.Sandbox
	created := step(probeCreate, func() error {
		if conn, err = s.open(row); err != nil {
			return err
		}
		caps := conn.drv.Capabilities()
		image := req.Msg.GetImage()
		if image == "" && caps.CustomImage {
			image = defaultProbeImage
		}
		lifetime := 15 * time.Minute
		if caps.MaxLifetime > 0 {
			lifetime = min(lifetime, caps.MaxLifetime)
		}
		psb, err = conn.create(ctx, provider.Spec{
			Image:          image,
			Labels:         map[string]string{labelSandboxID: probeID, labelTenantID: tenant, "farstar-probe": "true"},
			IdempotencyKey: probeID,
			Lifetime:       lifetime,
		}, func(late provider.Sandbox) {
			s.disown(tenant, conn, late.ID, probeID, "probe create finished after its deadline")
		})
		if err != nil {
			return err
		}
		// A working create is also evidence for the circuit breaker.
		if err := s.store.breakerSuccess(context.WithoutCancel(ctx), tenant, row.ID); err != nil {
			s.log.Error("could not record breaker success", "connection", row.ID, "error", err)
		}
		// Track the sandbox before doing anything else with it, so it is
		// deleted even if this process dies mid-probe.
		_, err = queueCleanup(context.WithoutCancel(ctx), s.store.db, tenant, row.ID, psb.ID, probeID, "connection probe", s.tune.opLease)
		return s.hideInternal("connection probe: could not track the probe sandbox", err)
	})
	if !created {
		if psb.ID != "" {
			// Created but not tracked: delete it now.
			s.disown(tenant, conn, psb.ID, probeID, "connection probe")
		}
		skip("the sandbox was not created", probeExec, probeWriteFile, probeAgent, probeDelete)
		return connect.NewResponse(out), nil
	}

	step(probeExec, func() error {
		const want = "farstar-probe"
		res, err := conn.exec(ctx, psb.ID, []string{"echo", want}, provider.ExecOptions{})
		if err := mustSucceed("echo", res, err); err != nil {
			return err
		}
		if got := strings.TrimSpace(string(res.Stdout)); got != want {
			return fmt.Errorf("echo printed %q, want %q", got, want)
		}
		return nil
	})
	step(probeWriteFile, func() error {
		want := []byte("farstar probe " + probeID + "\n")
		err := conn.writeFile(ctx, psb.ID, probeFilePath, func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(want)), nil
		}, 0o644)
		if err != nil {
			return err
		}
		res, err := conn.exec(ctx, psb.ID, []string{"cat", probeFilePath}, provider.ExecOptions{})
		if err := mustSucceed("read the file back", res, err); err != nil {
			return err
		}
		if !bytes.Equal(res.Stdout, want) {
			return errors.New("the file read back differs from what was written")
		}
		return nil
	})
	step(probeAgent, func() error {
		return s.bootstrap(ctx, conn, bootstrapInput{
			tenant: tenant, sandboxID: probeID, providerSandboxID: psb.ID,
			tokenExpiry: time.Now().Add(s.tune.opLease),
		})
	})
	step(probeDelete, func() error {
		// Clean up even when the caller has gone away.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.tune.deleteTimeout+10*time.Second)
		defer cancel()
		return s.cleanupSandbox(cctx, tenant, probeID)
	})
	return connect.NewResponse(out), nil
}
