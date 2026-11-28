package cli

import (
	"context"
	"fmt"
	"strconv"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/gen/farstar/v1/farstarv1connect"
)

func portCommands() []*command {
	return []*command{
		{
			name:  "ports publish",
			args:  "ID PORT",
			short: "Publish a sandbox port on a public hostname that needs no Farstar token",
			long: `Prints a hostname under the preview domain with a random, unguessable label.
Anyone who has the URL reaches the port: the relay asks for no token and passes
every request, header (Authorization and cookies included) and WebSocket
through unchanged. The application on the port must authenticate its users
itself. The hostname stays the same for the life of the sandbox, also across
stop and start, until 'farstar ports unpublish'. See docs/public-ports.md.

Publishing a port that is already public prints its existing hostname.`,
			example: "farstar ports publish sbx123 3773",
			run:     runPortsPublish,
		},
		{
			name:    "ports list",
			args:    "[ID]",
			short:   "List public ports, of one sandbox or of all",
			example: "farstar ports list sbx123",
			run:     runPortsList,
		},
		{
			name:    "ports unpublish",
			args:    "ID PORT",
			short:   "Revoke a public port's hostname",
			long:    `New requests to the hostname are refused at once, and open connections through it are closed (within a few seconds on relays in other processes). Publishing the port again gives it a new hostname.`,
			example: "farstar ports unpublish sbx123 3773",
			run:     runPortsUnpublish,
		},
	}
}

// publicPortClient talks to PublicPortService with the configured login.
func (a *app) publicPortClient() (farstarv1connect.PublicPortServiceClient, error) {
	api, err := a.api()
	if err != nil {
		return nil, err
	}
	key := api.settings.apiKey
	auth := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("Authorization", "Bearer "+key)
			return next(ctx, req)
		}
	}))
	return farstarv1connect.NewPublicPortServiceClient(a.http, api.settings.apiURL, auth), nil
}

// publicPortResult is a public port in --json output.
type publicPortResult struct {
	SandboxID string `json:"sandbox_id"`
	Port      int32  `json:"port"`
	URL       string `json:"url"`
	Label     string `json:"label"`
	CreatedAt string `json:"created_at"`
}

func toPublicPortResult(p *farstarv1.PublicPort) publicPortResult {
	return publicPortResult{SandboxID: p.GetSandboxId(), Port: p.GetPort(), URL: p.GetUrl(), Label: p.GetLabel(), CreatedAt: fmtTime(p.GetCreatedAt())}
}

// publishPort publishes a port and returns it.
func (a *app) publishPort(ctx context.Context, id string, port int) (*farstarv1.PublicPort, error) {
	c, err := a.publicPortClient()
	if err != nil {
		return nil, err
	}
	res, err := c.PublishPort(ctx, connect.NewRequest(&farstarv1.PublishPortRequest{SandboxId: id, Port: int32(port)}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetPublicPort(), nil
}

func (a *app) unpublishPort(ctx context.Context, id string, port int) error {
	c, err := a.publicPortClient()
	if err != nil {
		return err
	}
	_, err = c.UnpublishPort(ctx, connect.NewRequest(&farstarv1.UnpublishPortRequest{SandboxId: id, Port: int32(port)}))
	return err
}

func (a *app) publicPorts(ctx context.Context, id string) ([]*farstarv1.PublicPort, error) {
	c, err := a.publicPortClient()
	if err != nil {
		return nil, err
	}
	res, err := c.ListPublicPorts(ctx, connect.NewRequest(&farstarv1.ListPublicPortsRequest{SandboxId: id}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetPublicPorts(), nil
}

func runPortsPublish(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 2); err != nil {
		return err
	}
	port, err := parsePort(pos[1], false)
	if err != nil {
		return err
	}
	p, err := a.publishPort(ctx, pos[0], port)
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(toPublicPortResult(p))
	}
	fmt.Fprintln(a.stdout, p.GetUrl())
	fmt.Fprintf(a.stderr, "farstar: anyone with this URL reaches port %d of %s without a Farstar token; the application there must authenticate its users\n", port, pos[0])
	return nil
}

func runPortsList(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef("unexpected argument %q: usage is 'farstar %s %s'", pos[1], c.name, c.args)
	}
	id := ""
	if len(pos) == 1 {
		id = pos[0]
	}
	ps, err := a.publicPorts(ctx, id)
	if err != nil {
		return err
	}
	if a.json {
		out := []publicPortResult{}
		for _, p := range ps {
			out = append(out, toPublicPortResult(p))
		}
		return a.printJSON(out)
	}
	var rows [][]string
	for _, p := range ps {
		rows = append(rows, []string{p.GetSandboxId(), strconv.Itoa(int(p.GetPort())), p.GetUrl(), fmtTime(p.GetCreatedAt())})
	}
	a.table([]string{"SANDBOX", "PORT", "URL", "CREATED"}, rows)
	return nil
}

func runPortsUnpublish(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 2); err != nil {
		return err
	}
	port, err := parsePort(pos[1], false)
	if err != nil {
		return err
	}
	if err := a.unpublishPort(ctx, pos[0], port); err != nil {
		return err
	}
	if a.json {
		return a.printJSON(map[string]any{"sandbox_id": pos[0], "port": port, "unpublished": true})
	}
	fmt.Fprintf(a.stdout, "Unpublished port %d of %s.\n", port, pos[0])
	return nil
}
