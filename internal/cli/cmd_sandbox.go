package cli

import (
	"context"
	"flag"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
)

func sandboxCommands() []*command {
	return []*command{
		{
			name:  "create",
			short: "Create a sandbox and print its ID",
			long: `Creates a sandbox on the first provider connection that accepts it and waits
until it is running. Prints only the sandbox ID, so it can be captured in a
shell variable; --json prints the full sandbox.

Use --idempotency-key to make a retried create return the same sandbox.

A sandbox created with --secret can reach only its secrets' hosts over HTTPS.
Pass --allow-host for every other host it needs, such as a package registry;
no secret is sent to those hosts.`,
			example: "farstar create --image ubuntu:24.04 --cpu 2 --memory 4096 --lifetime 2h --label task=build",
			run:     runCreate,
		},
		{
			name:    "list",
			short:   "List sandboxes (alias: ls)",
			example: "farstar list --label task=build --json",
			run:     runList,
		},
		{
			name:    "get",
			args:    "ID",
			short:   "Show one sandbox",
			example: "farstar get sbx4k2m9q --json",
			run:     runGet,
		},
		{
			name:    "delete",
			args:    "ID...",
			short:   "Delete sandboxes (alias: rm)",
			long:    "Deletes each sandbox at its provider. Deleting a sandbox twice is not an error.",
			example: "farstar delete sbx4k2m9q sbx81hd0za",
			run:     runDelete,
		},
		{
			name:    "stop",
			args:    "ID",
			short:   "Stop a sandbox, keeping its disk",
			long:    "Fails when the provider cannot stop sandboxes; 'farstar connections list' shows which can.",
			example: "farstar stop sbx4k2m9q",
			run:     runStop,
		},
		{
			name:    "start",
			args:    "ID",
			short:   "Start a stopped sandbox",
			example: "farstar start sbx4k2m9q",
			run:     runStart,
		},
		{
			name:    "snapshot",
			args:    "ID",
			short:   "Snapshot a sandbox and print the snapshot ID",
			long:    "A snapshot can only be restored on the connection it was taken on: 'farstar create --snapshot ID'.",
			example: "farstar snapshot sbx4k2m9q --name before-upgrade",
			run:     runSnapshot,
		},
		{
			name:    "snapshots list",
			short:   "List snapshots (also plain 'farstar snapshots')",
			example: "farstar snapshots --json",
			run:     runSnapshotsList,
		},
		{
			name:    "snapshots",
			short:   "List snapshots",
			example: "farstar snapshots --json",
			run:     runSnapshotsList,
		},
		{
			name:    "snapshots remove",
			args:    "ID...",
			short:   "Delete snapshots",
			example: "farstar snapshots remove snp7c1x0b2",
			run:     runSnapshotsRemove,
		},
	}
}

// nonEmptyFlags fails when one of the named flags was given with an empty
// value, which would otherwise read as "not given" further down.
func nonEmptyFlags(fs *flag.FlagSet, names ...string) error {
	var err error
	fs.Visit(func(f *flag.Flag) {
		if err != nil {
			return
		}
		for _, n := range names {
			if f.Name == n && strings.TrimSpace(f.Value.String()) == "" {
				err = usagef("--%s needs a value", n)
			}
		}
	})
	return err
}

// maxListPages bounds how many pages 'farstar list' follows.
const maxListPages = 10000

// resourceFlags registers --cpu, --memory, --disk and --gpu.
type resourceFlags struct {
	cpu    float64
	memory int
	disk   int
	gpu    string
}

func (r *resourceFlags) register(fs *flag.FlagSet) {
	fs.Float64Var(&r.cpu, "cpu", 0, "CPU `cores`; fractions are allowed where the provider supports them")
	fs.IntVar(&r.memory, "memory", 0, "Memory in `MB`")
	fs.IntVar(&r.disk, "disk", 0, "Disk in `GB`")
	fs.StringVar(&r.gpu, "gpu", "", "GPU `type`, on connections with the gpu capability")
}

// proto returns nil when no resource flag was given, so the server default
// applies.
func (r *resourceFlags) proto() (*farstarv1.Resources, error) {
	if r.cpu < 0 || r.memory < 0 || r.disk < 0 {
		return nil, usagef("--cpu, --memory and --disk must not be negative")
	}
	if math.IsNaN(r.cpu) || math.IsInf(r.cpu, 0) {
		return nil, usagef("--cpu must be a number of cores")
	}
	if r.memory > math.MaxInt32 || r.disk > math.MaxInt32 {
		return nil, usagef("--memory and --disk must be at most %d", math.MaxInt32)
	}
	if r.cpu == 0 && r.memory == 0 && r.disk == 0 && r.gpu == "" {
		return nil, nil
	}
	return &farstarv1.Resources{Cpu: r.cpu, MemoryMb: int32(r.memory), DiskGb: int32(r.disk), Gpu: r.gpu}, nil
}

// allowHostUsage describes --allow-host on create and opencode.
const allowHostUsage = "Extra `host` the sandbox may reach through the egress proxy without a secret, such as registry.npmjs.org or *.example.com (repeatable)"

func sandboxState(sb *farstarv1.Sandbox) string {
	return enumLabel(sb.GetState().String(), "SANDBOX_STATE_")
}

func (a *app) printSandbox(sb *farstarv1.Sandbox) {
	w := a.stdout
	fmt.Fprintf(w, "ID:          %s\n", sb.GetId())
	fmt.Fprintf(w, "State:       %s\n", sandboxState(sb))
	if sb.GetError() != "" {
		fmt.Fprintf(w, "Error:       %s\n", sb.GetError())
	}
	fmt.Fprintf(w, "Provider:    %s\n", orDash(sb.GetProvider()))
	fmt.Fprintf(w, "Connection:  %s\n", orDash(sb.GetConnectionId()))
	fmt.Fprintf(w, "Image:       %s\n", orDash(sb.GetImage()))
	fmt.Fprintf(w, "Region:      %s\n", orDash(sb.GetRegion()))
	if r := sb.GetResources(); r != nil {
		fmt.Fprintf(w, "Resources:   %g CPU, %d MB memory, %d GB disk\n", r.GetCpu(), r.GetMemoryMb(), r.GetDiskGb())
	}
	if sb.GetPool() != "" {
		fmt.Fprintf(w, "Pool:        %s\n", sb.GetPool())
	}
	if len(sb.GetLabels()) > 0 {
		fmt.Fprintf(w, "Labels:      %s\n", labelList(sb.GetLabels()))
	}
	if len(sb.GetAllowedHosts()) > 0 {
		fmt.Fprintf(w, "Allow hosts: %s\n", strings.Join(sb.GetAllowedHosts(), ", "))
	}
	fmt.Fprintf(w, "Created:     %s\n", fmtTime(sb.GetCreatedAt()))
	fmt.Fprintf(w, "Expires:     %s\n", fmtTime(sb.GetExpiresAt()))
	fmt.Fprintf(w, "Relay:       %s\n", orDash(sb.GetRelayUrl()))
	for i, at := range sb.GetAttempts() {
		result := "ok"
		if at.GetError() != "" {
			result = at.GetErrorKind() + ": " + at.GetError()
		}
		fmt.Fprintf(w, "Attempt %d:   %s (%s) %s, %s\n", i+1, at.GetConnectionId(), at.GetProvider(), result, fmtDuration(at.GetDuration()))
	}
}

func labelList(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		keys[i] = k + "=" + m[k]
	}
	return strings.Join(keys, ",")
}

func runCreate(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	image := fs.String("image", "", "OCI `image`, or a template name on providers without custom images")
	snapshot := fs.String("snapshot", "", "Create from this snapshot `ID` instead of an image")
	var res resourceFlags
	res.register(fs)
	var env, labels keyValues
	var envName string
	fs.Var(&env, "env", "Environment variable as `KEY=VALUE` (repeatable)")
	fs.StringVar(&envName, "environment", "", "Environment `NAME` to start from ('farstar env list')")
	fs.Var(&labels, "label", "Label as `KEY=VALUE` (repeatable)")
	var connections, secrets, allowHosts stringList
	fs.Var(&connections, "connection", "Connection `name` to try, in order (repeatable; default: all, by priority)")
	fs.Var(&secrets, "secret", "Secret `name` the sandbox may use through the egress proxy (repeatable)")
	fs.Var(&allowHosts, "allow-host", allowHostUsage)
	region := fs.String("region", "", "Provider `region`")
	lifetime := fs.Duration("lifetime", 0, "Delete the sandbox this long after creation, such as 2h (default: never)")
	autoStop := fs.Duration("auto-stop", 0, "Stop the sandbox after this much idle time, such as 15m")
	pool := fs.String("pool", "", "Take a pre-warmed sandbox from this pool `name` when one is ready")
	idem := fs.String("idempotency-key", "", "Retrying with the same `key` returns the same sandbox")
	noWait := fs.Bool("no-wait", false, "Return once the sandbox is accepted instead of waiting for it to run")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 0); err != nil {
		return err
	}
	if err := nonEmptyFlags(fs, "image", "snapshot", "environment", "pool", "region"); err != nil {
		return err
	}
	if *lifetime < 0 || *autoStop < 0 {
		return usagef("--lifetime and --auto-stop must not be negative")
	}
	resources, err := res.proto()
	if err != nil {
		return err
	}
	req := &farstarv1.CreateSandboxRequest{
		Image:          *image,
		SnapshotId:     *snapshot,
		Resources:      resources,
		Env:            env.m,
		Labels:         labels.m,
		Connections:    connections,
		Region:         *region,
		IdempotencyKey: *idem,
		Secrets:        secrets,
		AllowedHosts:   allowHosts,
		Pool:           *pool,
		NoWait:         *noWait,
	}
	if *lifetime > 0 {
		req.Lifetime = durationpb.New(*lifetime)
	}
	if *autoStop > 0 {
		req.AutoStopAfter = durationpb.New(*autoStop)
	}
	if envName != "" {
		if err := a.applyEnvironment(ctx, req, envName); err != nil {
			return err
		}
	}
	api, err := a.api()
	if err != nil {
		return err
	}
	resp, err := api.sandboxes.CreateSandbox(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	sb := resp.Msg.GetSandbox()
	if sb.GetId() == "" {
		return failf("error", "the control plane returned no sandbox")
	}
	// The token stays in this process's memory. It is not printed and not
	// saved; later commands mint their own.
	if tok := resp.Msg.GetToken(); tok != "" {
		expires := time.Now().Add(tokenTTL)
		if exp := resp.Msg.GetTokenExpiresAt(); exp != nil {
			expires = exp.AsTime()
		}
		a.rememberToken(sb.GetId(), sandboxToken{token: tok, scopes: []string{scopeExec, scopeFiles, scopePorts}, expires: expires})
	}
	if a.json {
		if err := a.printJSON(&farstarv1.GetSandboxResponse{Sandbox: sb}); err != nil {
			return err
		}
	} else {
		fmt.Fprintln(a.stdout, sb.GetId())
	}
	if sb.GetState() == farstarv1.SandboxState_SANDBOX_STATE_FAILED {
		return failf("failed_precondition", "sandbox %s failed: %s", sb.GetId(), sb.GetError())
	}
	return nil
}

func runList(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	var labels keyValues
	fs.Var(&labels, "label", "Only sandboxes carrying this `KEY=VALUE` label (repeatable)")
	all := fs.Bool("all", false, "Include deleted and failed sandboxes")
	pos, _, err := a.parse(c, fs, args, false)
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
	out := &farstarv1.ListSandboxesResponse{}
	pageToken := ""
	seen := map[string]bool{}
	for {
		resp, err := api.sandboxes.ListSandboxes(ctx, connect.NewRequest(&farstarv1.ListSandboxesRequest{
			Labels:            labels.m,
			IncludeTerminated: *all,
			PageToken:         pageToken,
		}))
		if err != nil {
			return err
		}
		out.Sandboxes = append(out.Sandboxes, resp.Msg.GetSandboxes()...)
		pageToken = resp.Msg.GetNextPageToken()
		if pageToken == "" {
			break
		}
		// A server that hands out a token twice would loop forever.
		if seen[pageToken] || len(seen) >= maxListPages {
			return failf("unavailable", "the server's sandbox listing does not end (page token repeated or more than %d pages)", maxListPages)
		}
		seen[pageToken] = true
	}
	if a.json {
		return a.printJSON(out)
	}
	rows := make([][]string, 0, len(out.GetSandboxes()))
	for _, sb := range out.GetSandboxes() {
		rows = append(rows, []string{
			sb.GetId(),
			sandboxState(sb),
			orDash(sb.GetProvider()),
			orDash(sb.GetImage()),
			orDash(sb.GetRegion()),
			fmtTime(sb.GetCreatedAt()),
			fmtTime(sb.GetExpiresAt()),
			orDash(labelList(sb.GetLabels())),
		})
	}
	a.table([]string{"ID", "STATE", "PROVIDER", "IMAGE", "REGION", "CREATED", "EXPIRES", "LABELS"}, rows)
	return nil
}

func runGet(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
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
	resp, err := api.sandboxes.GetSandbox(ctx, connect.NewRequest(&farstarv1.GetSandboxRequest{Id: pos[0]}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	a.printSandbox(resp.Msg.GetSandbox())
	return nil
}

func runDelete(ctx context.Context, a *app, c *command, args []string) error {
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
	return a.removeEach(pos, "Deleted", func(id string) error {
		a.releaseT3Connect(ctx, id)
		_, err := api.sandboxes.DeleteSandbox(ctx, connect.NewRequest(&farstarv1.DeleteSandboxRequest{Id: id}))
		return err
	})
}

func runStop(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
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
	resp, err := api.sandboxes.StopSandbox(ctx, connect.NewRequest(&farstarv1.StopSandboxRequest{Id: pos[0]}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	fmt.Fprintf(a.stdout, "Stopped %s\n", pos[0])
	return nil
}

func runStart(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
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
	resp, err := api.sandboxes.StartSandbox(ctx, connect.NewRequest(&farstarv1.StartSandboxRequest{Id: pos[0]}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	fmt.Fprintf(a.stdout, "Started %s\n", pos[0])
	return nil
}

func runSnapshot(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	name := fs.String("name", "", "Snapshot `name` (default: the snapshot's ID)")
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
	resp, err := api.sandboxes.CreateSnapshot(ctx, connect.NewRequest(&farstarv1.CreateSnapshotRequest{SandboxId: pos[0], Name: *name}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	fmt.Fprintln(a.stdout, resp.Msg.GetSnapshot().GetId())
	return nil
}

func runSnapshotsList(ctx context.Context, a *app, c *command, args []string) error {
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
	resp, err := api.sandboxes.ListSnapshots(ctx, connect.NewRequest(&farstarv1.ListSnapshotsRequest{}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	rows := make([][]string, 0, len(resp.Msg.GetSnapshots()))
	for _, s := range resp.Msg.GetSnapshots() {
		kind := "disk"
		if s.GetIncludesMemory() {
			kind = "disk+memory"
		}
		rows = append(rows, []string{s.GetId(), orDash(s.GetName()), orDash(s.GetSandboxId()), orDash(s.GetProvider()), orDash(s.GetConnectionId()), kind, fmtTime(s.GetCreatedAt())})
	}
	a.table([]string{"ID", "NAME", "SANDBOX", "PROVIDER", "CONNECTION", "CONTENTS", "CREATED"}, rows)
	return nil
}

func runSnapshotsRemove(ctx context.Context, a *app, c *command, args []string) error {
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
	return a.removeEach(pos, "Removed", func(id string) error {
		_, err := api.sandboxes.DeleteSnapshot(ctx, connect.NewRequest(&farstarv1.DeleteSnapshotRequest{Id: id}))
		return err
	})
}
