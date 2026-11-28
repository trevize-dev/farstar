package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"farstar.sh/farstar/internal/control"
)

// Operator commands for a multi-tenant server. They talk to the database
// (FARSTAR_DATABASE_URL) directly, like "farstar server rekey"; work at a
// provider is done by the running control planes. See docs/operating.md.

// stdout and stdin are replaced in tests.
var (
	stdout io.Writer = os.Stdout
	stdin  io.Reader = os.Stdin
)

func openAdmin(ctx context.Context) (*control.Admin, error) {
	dbURL, err := requireEnv("FARSTAR_DATABASE_URL")
	if err != nil {
		return nil, err
	}
	limits, err := serverLimits()
	if err != nil {
		return nil, err
	}
	return control.OpenAdmin(ctx, control.AdminConfig{DatabaseURL: dbURL, Limits: limits})
}

// operatorName is who the audit trail names: --actor, else the login name.
func operatorName(flagValue string) string {
	if v := strings.TrimSpace(flagValue); v != "" {
		return control.OperatorActor(v)
	}
	if u, err := user.Current(); err == nil {
		return control.OperatorActor(u.Username)
	}
	return control.OperatorActor("")
}

// parseInterleaved parses flags that may come before or after the
// positional arguments, and returns the positional ones.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

const tenantsUsage = `usage:
  farstar server tenants list
  farstar server tenants show <tenant>
  farstar server tenants limits set <tenant> <limit>=<value>...
  farstar server tenants limits clear <tenant> [<limit>...]
  farstar server tenants limits defaults
  farstar server tenants suspend <tenant> --reason "..."
  farstar server tenants unsuspend <tenant>
  farstar server tenants delete <tenant> [--yes] [--force] [--no-wait]

<tenant> is a tenant ID, a tenant name, or a sign-in identity (boat:<account
ID>, or the account ID alone). Every command that changes something takes
--actor to name the operator in the audit trail (default: the login name).`

func tenantsCommand(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprintln(stdout, tenantsUsage)
		return nil
	}
	switch args[0] {
	case "list":
		return tenantsList(ctx, args[1:])
	case "show":
		return tenantsShow(ctx, args[1:])
	case "limits":
		return tenantsLimits(ctx, args[1:])
	case "suspend":
		return tenantsSuspend(ctx, args[1:], true)
	case "unsuspend":
		return tenantsSuspend(ctx, args[1:], false)
	case "delete":
		return tenantsDelete(ctx, args[1:])
	}
	return fmt.Errorf("server tenants: unknown subcommand %q (try: list, show, limits, suspend, unsuspend, delete)", args[0])
}

func tenantState(t *control.TenantInfo) string {
	switch {
	case t.DeletionRequestedAt != nil:
		return "deleting"
	case t.SuspendedAt != nil:
		return "suspended"
	}
	return "active"
}

func bytesText(n int64) string {
	if n == 0 {
		return "0"
	}
	return control.FormatLimit(control.LimitRelayBytesPerDay, n)
}

func tenantsList(ctx context.Context, args []string) error {
	if len(args) > 0 {
		return errors.New("server tenants list takes no arguments")
	}
	a, err := openAdmin(ctx)
	if err != nil {
		return err
	}
	defer a.Close()
	ts, err := a.ListTenants(ctx)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tIDENTITY\tSTATE\tCREATED\tRUNNING\tSANDBOXES\tSESSIONS\tKEYS\tPORTS\tSANDBOX-H 30D\tRELAY MONTH\tEGRESS MONTH")
	for i := range ts {
		t := &ts[i]
		identity := t.Identity
		if identity == "" {
			identity = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%.1f\t%s\t%s\n",
			t.ID, t.Name, identity, tenantState(t), t.CreatedAt.UTC().Format(time.DateOnly),
			t.RunningSandboxes, t.Sandboxes, t.Sessions, t.APIKeys, t.PublicPorts,
			t.SandboxSeconds30d/3600, bytesText(t.RelayBytesMonth), bytesText(t.EgressBytesMonth))
	}
	return tw.Flush()
}

func printTenant(t *control.TenantInfo) {
	w := stdout
	fmt.Fprintf(w, "ID:        %s\n", t.ID)
	fmt.Fprintf(w, "Name:      %s\n", t.Name)
	if t.Identity != "" {
		fmt.Fprintf(w, "Identity:  %s", t.Identity)
		if t.Display != "" {
			fmt.Fprintf(w, " (%s)", t.Display)
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "Created:   %s\n", t.CreatedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(w, "State:     %s\n", tenantState(t))
	if t.SuspendedAt != nil {
		fmt.Fprintf(w, "Suspended: %s", t.SuspendedAt.UTC().Format(time.RFC3339))
		if t.SuspendedReason != "" {
			fmt.Fprintf(w, " (%s)", t.SuspendedReason)
		}
		fmt.Fprintln(w)
	}
	if t.DeletionRequestedAt != nil {
		fmt.Fprintf(w, "Deletion:  requested %s", t.DeletionRequestedAt.UTC().Format(time.RFC3339))
		if t.DeletionError != "" {
			fmt.Fprintf(w, "; last attempt failed: %s", t.DeletionError)
		}
		fmt.Fprintln(w)
	}
	if t.LastAuditAt != nil {
		fmt.Fprintf(w, "Last audit: %s %s\n", t.LastAuditAt.UTC().Format(time.RFC3339), t.LastAuditAction)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintf(w, "  sandbox hours, last 30 days:  %.1f\n", t.SandboxSeconds30d/3600)
	fmt.Fprintf(w, "  sandboxes in the last hour:   %d\n", t.SandboxesLastHour)
	fmt.Fprintf(w, "  relay traffic today / month:  %s / %s\n", bytesText(t.RelayBytesToday), bytesText(t.RelayBytesMonth))
	fmt.Fprintf(w, "  egress traffic today / month: %s / %s\n", bytesText(t.EgressBytesToday), bytesText(t.EgressBytesMonth))
	if t.PendingProviderDel > 0 {
		fmt.Fprintf(w, "  provider deletes pending:     %d\n", t.PendingProviderDel)
	}
	fmt.Fprintln(w)
	counts := map[control.Limit]int64{
		control.LimitRunningSandboxes: t.RunningSandboxes, control.LimitSandboxesPerHour: t.SandboxesLastHour,
		control.LimitSessions: t.Sessions, control.LimitEnvironments: t.Environments, control.LimitSecrets: t.Secrets,
		control.LimitSecretStores: t.SecretStores, control.LimitConnections: t.Connections, control.LimitAPIKeys: t.APIKeys,
		control.LimitPublicPorts:      t.PublicPorts,
		control.LimitRelayBytesPerDay: t.RelayBytesToday, control.LimitRelayBytesPerMonth: t.RelayBytesMonth,
		control.LimitEgressBytesPerDay: t.EgressBytesToday, control.LimitEgressBytesPerMonth: t.EgressBytesMonth,
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "LIMIT\tUSED\tLIMIT\tSOURCE")
	for _, l := range control.LimitNames() {
		used := "-"
		if n, ok := counts[l]; ok {
			used = control.FormatLimit(l, n)
			if n == 0 {
				used = "0"
			}
		}
		src := "default"
		if _, ok := t.Overrides[l]; ok {
			src = "override"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", l, used, control.FormatLimit(l, t.Effective[l]), src)
	}
	_ = tw.Flush()
}

func oneTenantArg(cmd string, args []string) (string, error) {
	if len(args) != 1 {
		return "", fmt.Errorf("server tenants %s takes one tenant", cmd)
	}
	return args[0], nil
}

func tenantsShow(ctx context.Context, args []string) error {
	ref, err := oneTenantArg("show", args)
	if err != nil {
		return err
	}
	a, err := openAdmin(ctx)
	if err != nil {
		return err
	}
	defer a.Close()
	t, err := a.Tenant(ctx, ref)
	if err != nil {
		return err
	}
	printTenant(&t)
	return nil
}

func tenantsLimits(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("server tenants limits: say set, clear or defaults")
	}
	if args[0] == "defaults" {
		limits, err := serverLimits()
		if err != nil {
			return err
		}
		eff := control.DefaultLimits()
		for k, v := range limits {
			eff[k] = v
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "LIMIT\tDEFAULT\tVARIABLE")
		for _, l := range control.LimitNames() {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", l, control.FormatLimit(l, eff[l]), limitEnv(l))
		}
		return tw.Flush()
	}
	fs := flag.NewFlagSet("server tenants limits", flag.ContinueOnError)
	actor := fs.String("actor", "", "operator name for the audit trail")
	pos, err := parseInterleaved(fs, args[1:])
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return errors.New("server tenants limits: which tenant?")
	}
	ref, rest := pos[0], pos[1:]
	a, err := openAdmin(ctx)
	if err != nil {
		return err
	}
	defer a.Close()
	var t control.TenantInfo
	switch args[0] {
	case "set":
		if len(rest) == 0 {
			return errors.New("server tenants limits set: give <limit>=<value> pairs, such as running_sandboxes=5 relay_bytes_per_month=50GB")
		}
		set := control.Limits{}
		for _, kv := range rest {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || !control.KnownLimit(k) {
				return fmt.Errorf("%q is not <limit>=<value>; the limits are: %s", kv, limitList())
			}
			n, err := control.ParseLimit(control.Limit(k), v)
			if err != nil {
				return err
			}
			set[control.Limit(k)] = n
		}
		t, err = a.SetLimits(ctx, ref, set, operatorName(*actor))
	case "clear":
		var names []control.Limit
		for _, k := range rest {
			if !control.KnownLimit(k) {
				return fmt.Errorf("unknown limit %q; the limits are: %s", k, limitList())
			}
			names = append(names, control.Limit(k))
		}
		t, err = a.ClearLimits(ctx, ref, names, operatorName(*actor))
	default:
		return fmt.Errorf("server tenants limits: unknown subcommand %q (try: set, clear, defaults)", args[0])
	}
	if err != nil {
		return err
	}
	printTenant(&t)
	return nil
}

func limitList() string {
	var out []string
	for _, l := range control.LimitNames() {
		out = append(out, string(l))
	}
	return strings.Join(out, ", ")
}

func tenantsSuspend(ctx context.Context, args []string, suspend bool) error {
	name := "unsuspend"
	if suspend {
		name = "suspend"
	}
	fs := flag.NewFlagSet("server tenants "+name, flag.ContinueOnError)
	actor := fs.String("actor", "", "operator name for the audit trail")
	reason := fs.String("reason", "", "why, shown to the tenant (suspend only)")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	ref, err := oneTenantArg(name, pos)
	if err != nil {
		return err
	}
	a, err := openAdmin(ctx)
	if err != nil {
		return err
	}
	defer a.Close()
	var t control.TenantInfo
	if suspend {
		t, err = a.Suspend(ctx, ref, *reason, operatorName(*actor))
	} else {
		t, err = a.Unsuspend(ctx, ref, operatorName(*actor))
	}
	if err != nil {
		return err
	}
	if suspend {
		fmt.Fprintf(stdout, "Suspended %s. Its API keys are refused now; relays and egress proxies refuse it within a few seconds,\nand running control planes stop its %d running sandboxes (sandboxes of providers that cannot stop are deleted).\n\n", t.ID, t.RunningSandboxes)
	} else {
		fmt.Fprintf(stdout, "Unsuspended %s. Its stopped sandboxes stay stopped until it starts them.\n\n", t.ID)
	}
	printTenant(&t)
	return nil
}

// deleteWait bounds how long "tenants delete" waits for the control plane.
var deleteWait = 10 * time.Minute

func tenantsDelete(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("server tenants delete", flag.ContinueOnError)
	actor := fs.String("actor", "", "operator name for the audit trail")
	yes := fs.Bool("yes", false, "do not ask for confirmation")
	force := fs.Bool("force", false, "remove the tenant's rows even if provider deletes keep failing (provider sandboxes may be left behind)")
	noWait := fs.Bool("no-wait", false, "queue the deletion and return")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	ref, err := oneTenantArg("delete", pos)
	if err != nil {
		return err
	}
	a, err := openAdmin(ctx)
	if err != nil {
		return err
	}
	defer a.Close()
	t, err := a.Tenant(ctx, ref)
	if err != nil {
		return err
	}
	if !*yes {
		printTenant(&t)
		fmt.Fprintf(stdout, "\nThis deletes tenant %s: its %d sandboxes at their providers, its boat grant, and every row it owns.\nType the tenant ID to confirm: ", t.ID, t.Sandboxes)
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		if strings.TrimSpace(line) != t.ID {
			return errors.New("not confirmed; nothing was changed")
		}
	}
	id, err := a.RequestDeletion(ctx, t.ID, *force, operatorName(*actor))
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Deletion of %s is queued; a running control plane carries it out.\n", id)
	if *noWait {
		return nil
	}
	return waitForDeletion(ctx, a, id)
}

// deletePoll is how often waitForDeletion looks.
var deletePoll = 2 * time.Second

func waitForDeletion(ctx context.Context, a *control.Admin, id string) error {
	deadline := time.Now().Add(deleteWait)
	lastErr := ""
	for {
		exists, derr, err := a.TenantExists(ctx, id)
		if err != nil {
			return err
		}
		if !exists {
			fmt.Fprintf(stdout, "Tenant %s is deleted.\n", id)
			return nil
		}
		if derr != "" && derr != lastErr {
			fmt.Fprintf(stdout, "Last attempt failed, retrying: %s\n", derr)
			lastErr = derr
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("tenant %s is not deleted yet; is a control plane running? It stays queued: check with \"farstar server tenants show %s\", and run the delete again to retry at once", id, id)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(deletePoll):
		}
	}
}

const takedownUsage = `usage:
  farstar server takedown port <label | hostname | URL> [--reason "..."]
  farstar server takedown sandbox <sandbox ID | public hostname | preview hostname> [--reason "..."]

For abuse reports. A port takedown unpublishes one public port; a sandbox
takedown deletes the sandbox (its provider delete is done by a running
control plane). Both are recorded in the audit trail. To stop the tenant
from publishing again, suspend it.`

func takedownCommand(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprintln(stdout, takedownUsage)
		return nil
	}
	kind := args[0]
	if kind != "port" && kind != "sandbox" {
		return fmt.Errorf("server takedown: unknown subcommand %q (try: port, sandbox)", kind)
	}
	fs := flag.NewFlagSet("server takedown "+kind, flag.ContinueOnError)
	actor := fs.String("actor", "", "operator name for the audit trail")
	reason := fs.String("reason", "", "why, for the audit trail")
	pos, err := parseInterleaved(fs, args[1:])
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("server takedown %s takes one argument", kind)
	}
	a, err := openAdmin(ctx)
	if err != nil {
		return err
	}
	defer a.Close()
	if kind == "port" {
		t, err := a.TakedownPublicPort(ctx, pos[0], *reason, operatorName(*actor))
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Unpublished %s (port %d of sandbox %s, tenant %s). Relays stop serving it within 5 seconds.\n", t.Label, t.Port, t.SandboxID, t.TenantID)
		return nil
	}
	t, err := a.TakedownSandbox(ctx, pos[0], *reason, operatorName(*actor))
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Deleted sandbox %s of tenant %s. Its previews and public ports stop now; a running control plane deletes it at the provider.\n", t.SandboxID, t.TenantID)
	return nil
}

func auditCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("server audit", flag.ContinueOnError)
	tenant := fs.String("tenant", "", "only this tenant (ID, name or identity; a deleted tenant by its ID)")
	since := fs.Duration("since", 0, "only records of this recent period, such as 24h")
	limit := fs.Int("limit", 100, "at most this many records, newest first")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errors.New("server audit takes only flags")
	}
	a, err := openAdmin(ctx)
	if err != nil {
		return err
	}
	defer a.Close()
	var from time.Time
	if *since > 0 {
		from = time.Now().Add(-*since)
	}
	evs, err := a.Audit(ctx, *tenant, from, *limit)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tACTOR\tACTION\tTENANT\tTARGET\tDETAIL")
	for _, ev := range evs {
		keys := make([]string, 0, len(ev.Detail))
		for k := range ev.Detail {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		var detail []string
		for _, k := range keys {
			if ev.Detail[k] != "" {
				detail = append(detail, k+"="+ev.Detail[k])
			}
		}
		target := ev.Target
		if target == "" {
			target = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", ev.At.UTC().Format(time.RFC3339), ev.Actor, ev.Action, ev.TenantID, target, strings.Join(detail, " "))
	}
	return tw.Flush()
}
