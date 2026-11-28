package cli

import (
	"context"
	"fmt"
	"os"
	"strings"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/provider/host"
)

func connectionCommands() []*command {
	return []*command{
		{
			name:    "providers",
			short:   "List the sandbox providers this control plane supports",
			long:    "Shows each provider and the credential keys it reads, for 'farstar connections add'. A provider listed with (none) is connected without credentials.",
			example: "farstar providers",
			run:     runProviders,
		},
		{
			name:  "connections add",
			args:  "NAME",
			short: "Connect one of your own sandbox-provider accounts",
			long: `'farstar providers' lists the credential keys each provider reads. Pass one
--credential per key. A provider that reads none, such as docker, needs no
--credential at all.

A credential is KEY=VALUE. To keep secrets out of your shell history use
KEY=@FILE to read the value from a file, or KEY=- to read it from stdin. One
trailing newline is removed from file and stdin values. Credentials are stored
encrypted by the control plane and never printed.`,
			example: "farstar connections add main --provider e2b --credential api_key=@/run/secrets/e2b\nfarstar connections add local --provider docker",
			run:     runConnectionsAdd,
		},
		{
			name:    "connections list",
			short:   "List provider connections",
			example: "farstar connections list --json",
			run:     runConnectionsList,
		},
		{
			name:    "connections remove",
			args:    "NAME...",
			short:   "Remove provider connections",
			example: "farstar connections remove main",
			run:     runConnectionsRemove,
		},
		{
			name:  "connections test",
			args:  "NAME",
			short: "Run the conformance probe against a connection",
			long: `Creates a real sandbox on the connection, runs a command, round-trips a file,
connects the agent and deletes the sandbox. Each step is printed. Exits 1 when
any step fails.`,
			example: "farstar connections test main",
			run:     runConnectionsTest,
		},
	}
}

func runProviders(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	api, err := a.api()
	if err != nil {
		return err
	}
	resp, err := api.connections.ListProviders(ctx, connect.NewRequest(&farstarv1.ListProvidersRequest{}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	rows := make([][]string, 0, len(resp.Msg.GetProviders()))
	for _, p := range resp.Msg.GetProviders() {
		keys := strings.Join(p.GetCredentialKeys(), ", ")
		if keys == "" {
			keys = "(none)"
		}
		rows = append(rows, []string{p.GetName(), keys})
	}
	a.table([]string{"PROVIDER", "CREDENTIAL KEYS"}, rows)
	return nil
}

// resolveCredentials turns KEY=VALUE, KEY=@FILE and KEY=- into values.
func (a *app) resolveCredentials(kv keyValues) (map[string]string, error) {
	out := make(map[string]string, len(kv.order))
	stdinKey := ""
	for _, key := range kv.order {
		val := kv.m[key]
		switch {
		case val == "-":
			if stdinKey != "" {
				return nil, usagef("only one credential can be read from stdin (both %q and %q use '-')", stdinKey, key)
			}
			if isTerminal(a.stdin) {
				prompted, err := a.promptSecret("Value for " + key)
				if err != nil {
					return nil, err
				}
				val = prompted
			} else {
				raw, err := a.readAllStdin(1 << 20)
				if err != nil {
					return nil, err
				}
				val = trimNewline(string(raw))
			}
			stdinKey = key
		case strings.HasPrefix(val, "@"):
			raw, err := os.ReadFile(val[1:])
			if err != nil {
				return nil, failf("invalid_argument", "credential %q: %v", key, err)
			}
			val = trimNewline(string(raw))
		}
		if val == "" {
			return nil, usagef("credential %q is empty", key)
		}
		out[key] = val
	}
	return out, nil
}

func runConnectionsAdd(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	provider := fs.String("provider", "", "Provider `name`, from 'farstar providers' (required)")
	var creds keyValues
	fs.Var(&creds, "credential", "Credential as `KEY=VALUE`, KEY=@FILE or KEY=- for stdin (repeatable; omit for providers that read none)")
	priority := fs.Int("priority", 0, "Placement priority; lower numbers are tried first")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 1); err != nil {
		return err
	}
	if *provider == "" {
		return usagef("--provider is required (see 'farstar providers')")
	}
	credentials, err := a.resolveCredentials(creds)
	if err != nil {
		return err
	}
	api, err := a.api()
	if err != nil {
		return err
	}
	resp, err := api.connections.CreateConnection(ctx, connect.NewRequest(&farstarv1.CreateConnectionRequest{
		Name:        pos[0],
		Provider:    *provider,
		Credentials: credentials,
		Priority:    int32(*priority),
	}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	conn := resp.Msg.GetConnection()
	fmt.Fprintf(a.stdout, "Added connection %s (%s)\n", conn.GetName(), conn.GetProvider())
	if conn.GetProvider() == host.Name {
		fmt.Fprintln(a.stderr, host.Warning)
	}
	return nil
}

func capabilityList(c *farstarv1.Capabilities) string {
	var caps []string
	add := func(on bool, name string) {
		if on {
			caps = append(caps, name)
		}
	}
	add(c.GetCustomImage(), "image")
	add(c.GetStop(), "stop")
	add(c.GetSnapshot(), "snapshot")
	add(c.GetMemorySnapshot(), "memory-snapshot")
	add(c.GetFork(), "fork")
	add(c.GetNativeEgressPolicy(), "egress-policy")
	add(c.GetGpu(), "gpu")
	return orDash(strings.Join(caps, ","))
}

func runConnectionsList(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	api, err := a.api()
	if err != nil {
		return err
	}
	resp, err := api.connections.ListConnections(ctx, connect.NewRequest(&farstarv1.ListConnectionsRequest{}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	rows := make([][]string, 0, len(resp.Msg.GetConnections()))
	for _, conn := range resp.Msg.GetConnections() {
		rows = append(rows, []string{
			conn.GetName(),
			conn.GetProvider(),
			fmt.Sprint(conn.GetPriority()),
			enumLabel(conn.GetHealth().String(), "CONNECTION_HEALTH_"),
			capabilityList(conn.GetCapabilities()),
			conn.GetId(),
		})
	}
	a.table([]string{"NAME", "PROVIDER", "PRIORITY", "HEALTH", "CAPABILITIES", "ID"}, rows)
	return nil
}

// removeResult is the --json output of every remove and delete command.
type removeResult struct {
	Removed []string        `json:"removed"`
	Failed  []removeFailure `json:"failed"`
}

type removeFailure struct {
	Name  string        `json:"name"`
	Error jsonErrorBody `json:"error"`
}

// removeEach calls remove for every name, keeps going after a failure, and
// reports what happened. It exits 1 when anything failed.
func (a *app) removeEach(names []string, verb string, remove func(name string) error) error {
	res := removeResult{Removed: []string{}, Failed: []removeFailure{}}
	for _, name := range names {
		if err := remove(name); err != nil {
			ce := classify(err)
			res.Failed = append(res.Failed, removeFailure{Name: name, Error: jsonErrorBody{Code: ce.code, Message: ce.msg}})
			if !a.json {
				fmt.Fprintf(a.stderr, "farstar: %s: %s\n", name, ce.msg)
			}
			continue
		}
		res.Removed = append(res.Removed, name)
		if !a.json {
			fmt.Fprintf(a.stdout, "%s %s\n", verb, name)
		}
	}
	if a.json {
		if err := a.printJSON(res); err != nil {
			return err
		}
	}
	if len(res.Failed) > 0 {
		return &cliError{code: "partial_failure", exit: exitError, quiet: true}
	}
	return nil
}

func runConnectionsRemove(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return exactArgs(c, pos, 1)
	}
	api, err := a.api()
	if err != nil {
		return err
	}
	return a.removeEach(pos, "Removed", func(name string) error {
		_, err := api.connections.DeleteConnection(ctx, connect.NewRequest(&farstarv1.DeleteConnectionRequest{Id: name}))
		return err
	})
}

func runConnectionsTest(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	image := fs.String("image", "", "`Image` to test with (default: a small image chosen by the server)")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 1); err != nil {
		return err
	}
	api, err := a.api()
	if err != nil {
		return err
	}
	resp, err := api.connections.TestConnection(ctx, connect.NewRequest(&farstarv1.TestConnectionRequest{Id: pos[0], Image: *image}))
	if err != nil {
		return err
	}
	if a.json {
		if err := a.printJSON(resp.Msg); err != nil {
			return err
		}
	} else {
		for _, step := range resp.Msg.GetSteps() {
			mark := "ok  "
			if !step.GetOk() {
				mark = "FAIL"
			}
			line := fmt.Sprintf("%s  %-16s %s", mark, step.GetName(), fmtDuration(step.GetDuration()))
			if step.GetError() != "" {
				line += "  " + step.GetError()
			}
			fmt.Fprintln(a.stdout, line)
		}
		if resp.Msg.GetOk() {
			fmt.Fprintf(a.stdout, "Connection %s passed\n", pos[0])
		}
	}
	if !resp.Msg.GetOk() {
		return &cliError{code: "probe_failed", msg: "connection " + pos[0] + " failed the probe", exit: exitError, quiet: a.json}
	}
	return nil
}
