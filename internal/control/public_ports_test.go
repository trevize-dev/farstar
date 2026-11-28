package control

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/gen/farstar/v1/farstarv1connect"
	"farstar.sh/farstar/internal/relay"
)

func TestPublicPorts(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tn := e.newTenant()
	tn.connect("main", newBackend(t), 0)
	sb := tn.mustCreate(&farstarv1.CreateSandboxRequest{Image: "x"}).Sandbox
	ports := farstarv1connect.NewPublicPortServiceClient(http.DefaultClient, e.api.URL, bearerAuth(tn.key))

	var revoked []string
	e.s.OnPublicPortRevoked(func(label string) { revoked = append(revoked, label) })
	resolver := e.s.PublicPortResolver()

	publish := func(c farstarv1connect.PublicPortServiceClient, id string, port int32) (*farstarv1.PublicPort, error) {
		res, err := c.PublishPort(ctx, connect.NewRequest(&farstarv1.PublishPortRequest{SandboxId: id, Port: port}))
		if err != nil {
			return nil, err
		}
		return res.Msg.PublicPort, nil
	}
	pp, err := publish(ports, sb.Id, 3773)
	if err != nil {
		t.Fatal(err)
	}
	if !relay.ValidPublicLabel(pp.Label) || strings.Contains(pp.Label, sb.Id) || pp.Url != "http://"+pp.Label+".preview.test" || pp.Port != 3773 || pp.SandboxId != sb.Id {
		t.Errorf("published = %+v", pp)
	}
	// Publishing again keeps the hostname; another port gets its own.
	again, err := publish(ports, sb.Id, 3773)
	if err != nil || again.Label != pp.Label {
		t.Errorf("publish again = %+v, %v", again, err)
	}
	other, err := publish(ports, sb.Id, 8080)
	if err != nil || other.Label == pp.Label {
		t.Errorf("second port = %+v, %v", other, err)
	}
	if got, err := resolver.ResolvePublicPort(ctx, pp.Label); err != nil || got != (relay.PublicPort{Sandbox: sb.Id, Port: 3773, Tenant: tn.id}) {
		t.Errorf("resolve = %+v, %v", got, err)
	}
	if _, err := resolver.ResolvePublicPort(ctx, "pp"+strings.Repeat("a", 26)); !errors.Is(err, relay.ErrNoPublicPort) {
		t.Errorf("unknown label: %v", err)
	}
	list, err := ports.ListPublicPorts(ctx, connect.NewRequest(&farstarv1.ListPublicPortsRequest{SandboxId: sb.Id}))
	if err != nil || len(list.Msg.PublicPorts) != 2 {
		t.Fatalf("list = %v, %v", list, err)
	}

	// Another tenant sees nothing and can change nothing.
	tn2 := e.newTenant()
	ports2 := farstarv1connect.NewPublicPortServiceClient(http.DefaultClient, e.api.URL, bearerAuth(tn2.key))
	if _, err := publish(ports2, sb.Id, 22); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("other tenant publish: %v", err)
	}
	if l, err := ports2.ListPublicPorts(ctx, connect.NewRequest(&farstarv1.ListPublicPortsRequest{})); err != nil || len(l.Msg.PublicPorts) != 0 {
		t.Errorf("other tenant list: %v %v", l, err)
	}
	if _, err := ports2.UnpublishPort(ctx, connect.NewRequest(&farstarv1.UnpublishPortRequest{SandboxId: sb.Id, Port: 3773})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("other tenant unpublish: %v", err)
	}
	if _, err := publish(ports, sb.Id, 0); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("port 0: %v", err)
	}

	// Unpublishing tells the relay and stops resolving.
	if _, err := ports.UnpublishPort(ctx, connect.NewRequest(&farstarv1.UnpublishPortRequest{SandboxId: sb.Id, Port: 3773})); err != nil {
		t.Fatal(err)
	}
	if len(revoked) != 1 || revoked[0] != pp.Label {
		t.Errorf("revoked = %v", revoked)
	}
	if _, err := resolver.ResolvePublicPort(ctx, pp.Label); !errors.Is(err, relay.ErrNoPublicPort) {
		t.Errorf("unpublished label resolves: %v", err)
	}

	// Deleting the sandbox removes the rest.
	if _, err := tn.sandboxes.DeleteSandbox(ctx, connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: sb.Id})); err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolvePublicPort(ctx, other.Label); !errors.Is(err, relay.ErrNoPublicPort) {
		t.Errorf("label of a deleted sandbox resolves: %v", err)
	}
	if l, err := ports.ListPublicPorts(ctx, connect.NewRequest(&farstarv1.ListPublicPortsRequest{})); err != nil || len(l.Msg.PublicPorts) != 0 {
		t.Errorf("list after delete: %v %v", l, err)
	}
	if _, err := publish(ports, sb.Id, 3773); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("publish on a deleted sandbox: %v", err)
	}

	// Without a preview domain there is no hostname to hand out.
	s2 := e.newServer(func(cfg *Config) { cfg.PreviewDomain = "" })
	if _, err := (publicPortAPI{s2}).PublishPort(context.WithValue(ctx, tenantKey{}, tn.id), connect.NewRequest(&farstarv1.PublishPortRequest{SandboxId: sb.Id, Port: 1})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("no preview domain: %v", err)
	}
}
