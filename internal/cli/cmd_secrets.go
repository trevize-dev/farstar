package cli

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
)

func secretCommands() []*command {
	return []*command{
		{
			name:  "secrets put",
			args:  "NAME",
			short: "Create or replace a secret",
			long: `A secret never enters a sandbox. The sandbox sees a placeholder, and the
egress proxy swaps it for the real value on requests to the allowed hosts.

The value comes from --value-file, from stdin when stdin is not a terminal, or
from a prompt when it is. --value also works but leaves the value in your
shell history. One trailing newline is removed from file and stdin values.
The value is never printed.

Putting a new value makes a new version; the placeholder stays the same, so
running sandboxes use the new value at their next request. The previous
value is still scrubbed from responses for a short grace period.

With --ref the value is not stored at all: it is read from a secret store
(see 'farstar stores') when a sandbox needs it, as STORE:PATH#KEY, with an
optional @VERSION to pin a version.

--header-format (bearer, basic or raw) adds a header rule: the placeholder is
then only replaced in --header (default Authorization) in that form, and
refused anywhere else.`,
			example: `farstar secrets put github --host api.github.com --env GITHUB_TOKEN --value-file ~/.secrets/github
farstar secrets put github --host api.github.com --env GITHUB_TOKEN --ref vault:ci/github#token
farstar secrets put openai --host api.openai.com --header-format bearer --value-file key.txt`,
			run: runSecretsPut,
		},
		{
			name:    "secrets list",
			short:   "List secrets (names, hosts and placeholders; never values)",
			example: "farstar secrets list --json",
			run:     runSecretsList,
		},
		{
			name:    "secrets remove",
			args:    "NAME...",
			short:   "Remove secrets",
			example: "farstar secrets remove github",
			run:     runSecretsRemove,
		},
		{
			name:    "secrets versions",
			args:    "NAME",
			short:   "List the retained versions of a secret (never values)",
			example: "farstar secrets versions github",
			run:     runSecretsVersions,
		},
		{
			name:    "secrets rollback",
			args:    "NAME VERSION",
			short:   "Make an earlier version's value current again (as a new version)",
			example: "farstar secrets rollback github 3",
			run:     runSecretsRollback,
		},
		{
			name:    "secrets remove-version",
			args:    "NAME VERSION",
			short:   "Delete one retained version (not the current one)",
			example: "farstar secrets remove-version github 2",
			run:     runSecretsRemoveVersion,
		},
	}
}

// parseRef parses STORE:PATH#KEY[@VERSION].
func parseRef(v string) (*farstarv1.SecretReference, error) {
	store, rest, ok := strings.Cut(v, ":")
	if !ok || store == "" {
		return nil, usagef("--ref must be STORE:PATH#KEY, such as vault:ci/github#token")
	}
	path, key, ok := strings.Cut(rest, "#")
	if !ok || path == "" || key == "" {
		return nil, usagef("--ref must be STORE:PATH#KEY, such as vault:ci/github#token")
	}
	ref := &farstarv1.SecretReference{Store: store, Path: path, Key: key}
	if k, ver, ok := strings.Cut(key, "@"); ok {
		n, err := strconv.Atoi(ver)
		if err != nil || n <= 0 {
			return nil, usagef("the version in --ref must be a positive number")
		}
		ref.Key, ref.Version = k, int32(n)
	}
	return ref, nil
}

var headerFormatFlags = map[string]farstarv1.HeaderFormat{
	"bearer": farstarv1.HeaderFormat_HEADER_FORMAT_BEARER,
	"basic":  farstarv1.HeaderFormat_HEADER_FORMAT_BASIC,
	"raw":    farstarv1.HeaderFormat_HEADER_FORMAT_RAW,
}

func runSecretsPut(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	var hosts stringList
	fs.Var(&hosts, "host", "`Host` the secret may be sent to, such as api.github.com or *.example.com (repeatable, required, at most 20)")
	env := fs.String("env", "", "Environment `variable` set in the sandbox to the placeholder")
	value := fs.String("value", "", "Secret `value` (prefer --value-file or stdin)")
	valueFile := fs.String("value-file", "", "Read the value from this `file`; - means stdin")
	ref := fs.String("ref", "", "Read the value from a secret store: `STORE:PATH#KEY[@VERSION]`")
	description := fs.String("description", "", "Free-text `description`")
	header := fs.String("header", "", "Header `name` of the header rule (default Authorization)")
	headerFormat := fs.String("header-format", "", "Header rule `form`: bearer, basic or raw")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 1); err != nil {
		return err
	}
	if len(hosts) == 0 {
		return usagef("at least one --host is required")
	}
	req := &farstarv1.PutSecretRequest{Name: pos[0], Hosts: hosts, Env: *env, Description: *description, HeaderName: *header}
	if *headerFormat != "" {
		f, ok := headerFormatFlags[strings.ToLower(*headerFormat)]
		if !ok {
			return usagef("--header-format must be bearer, basic or raw")
		}
		req.HeaderFormat = f
	} else if *header != "" {
		return usagef("--header needs --header-format")
	}
	if *ref != "" {
		if *value != "" || *valueFile != "" {
			return usagef("--ref cannot be combined with --value or --value-file")
		}
		if req.Reference, err = parseRef(*ref); err != nil {
			return err
		}
	} else {
		if *value != "" && *valueFile != "" {
			return usagef("--value and --value-file cannot be combined")
		}
		secret := *value
		switch {
		case secret != "":
		case *valueFile != "" && *valueFile != "-":
			raw, err := os.ReadFile(*valueFile)
			if err != nil {
				return failf("invalid_argument", "%v", err)
			}
			secret = trimNewline(string(raw))
		case isTerminal(a.stdin):
			if secret, err = a.promptSecret("Value for " + pos[0]); err != nil {
				return err
			}
		default:
			raw, err := a.readAllStdin(1 << 20)
			if err != nil {
				return err
			}
			secret = trimNewline(string(raw))
		}
		if secret == "" {
			return usagef("the secret value is empty: pass --value-file FILE or pipe the value on stdin")
		}
		req.Value = secret
	}
	api, err := a.api()
	if err != nil {
		return err
	}
	resp, err := api.secrets.PutSecret(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	if sec := resp.Msg.GetSecret(); sec.GetReference() != nil {
		fmt.Fprintf(a.stdout, "Saved secret %s (from store %s)\n", pos[0], sec.GetReference().GetStore())
	} else {
		fmt.Fprintf(a.stdout, "Saved secret %s (version %d)\n", pos[0], sec.GetVersion())
	}
	return nil
}

func secretSource(s *farstarv1.Secret) string {
	if r := s.GetReference(); r != nil {
		out := r.GetStore() + ":" + r.GetPath() + "#" + r.GetKey()
		if r.GetVersion() > 0 {
			out += "@" + strconv.Itoa(int(r.GetVersion()))
		}
		return out
	}
	return "v" + strconv.Itoa(int(s.GetVersion()))
}

func runSecretsList(ctx context.Context, a *app, c *command, args []string) error {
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
	resp, err := api.secrets.ListSecrets(ctx, connect.NewRequest(&farstarv1.ListSecretsRequest{}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	rows := make([][]string, 0, len(resp.Msg.GetSecrets()))
	for _, s := range resp.Msg.GetSecrets() {
		rows = append(rows, []string{s.GetName(), orDash(strings.Join(s.GetHosts(), ",")), orDash(s.GetEnv()), secretSource(s), orDash(s.GetPlaceholder()), fmtTime(s.GetUpdatedAt())})
	}
	a.table([]string{"NAME", "HOSTS", "ENV", "VALUE", "PLACEHOLDER", "UPDATED"}, rows)
	return nil
}

func runSecretsRemove(ctx context.Context, a *app, c *command, args []string) error {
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
		_, err := api.secrets.DeleteSecret(ctx, connect.NewRequest(&farstarv1.DeleteSecretRequest{Name: name}))
		return err
	})
}

func runSecretsVersions(ctx context.Context, a *app, c *command, args []string) error {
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
	resp, err := api.secrets.ListSecretVersions(ctx, connect.NewRequest(&farstarv1.ListSecretVersionsRequest{Name: pos[0]}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	rows := make([][]string, 0, len(resp.Msg.GetVersions()))
	for _, v := range resp.Msg.GetVersions() {
		current := ""
		if v.GetCurrent() {
			current = "current"
		}
		rows = append(rows, []string{strconv.Itoa(int(v.GetVersion())), fmtTime(v.GetCreatedAt()), current})
	}
	a.table([]string{"VERSION", "CREATED", ""}, rows)
	return nil
}

// nameAndVersion parses NAME VERSION.
func nameAndVersion(c *command, pos []string) (string, int32, error) {
	if err := exactArgs(c, pos, 2); err != nil {
		return "", 0, err
	}
	n, err := strconv.Atoi(strings.TrimPrefix(pos[1], "v"))
	if err != nil || n <= 0 {
		return "", 0, usagef("VERSION must be a positive number")
	}
	return pos[0], int32(n), nil
}

func runSecretsRollback(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	name, version, err := nameAndVersion(c, pos)
	if err != nil {
		return err
	}
	api, err := a.api()
	if err != nil {
		return err
	}
	resp, err := api.secrets.RollbackSecret(ctx, connect.NewRequest(&farstarv1.RollbackSecretRequest{Name: name, Version: version}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	fmt.Fprintf(a.stdout, "Rolled %s back to the value of version %d (now version %d)\n", name, version, resp.Msg.GetSecret().GetVersion())
	return nil
}

func runSecretsRemoveVersion(ctx context.Context, a *app, c *command, args []string) error {
	pos, _, err := a.parse(c, a.flagSet(c), args, false)
	if err != nil {
		return err
	}
	name, version, err := nameAndVersion(c, pos)
	if err != nil {
		return err
	}
	api, err := a.api()
	if err != nil {
		return err
	}
	if _, err := api.secrets.DeleteSecretVersion(ctx, connect.NewRequest(&farstarv1.DeleteSecretVersionRequest{Name: name, Version: version})); err != nil {
		return err
	}
	if a.json {
		return a.printJSON(map[string]any{"name": name, "version": version, "removed": true})
	}
	fmt.Fprintf(a.stdout, "Removed version %d of %s\n", version, name)
	return nil
}

func poolCommands() []*command {
	return []*command{
		{
			name:  "pools put",
			args:  "NAME",
			short: "Create or replace a warm pool",
			long: `A pool keeps sandboxes created ahead of time on one connection, so
'farstar create --pool NAME' can hand one out immediately.`,
			example: "farstar pools put ci --connection main --image ubuntu:24.04 --size 3",
			run:     runPoolsPut,
		},
		{
			name:    "pools list",
			short:   "List warm pools",
			example: "farstar pools list --json",
			run:     runPoolsList,
		},
		{
			name:    "pools remove",
			args:    "NAME...",
			short:   "Remove warm pools",
			example: "farstar pools remove ci",
			run:     runPoolsRemove,
		},
	}
}

func runPoolsPut(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	connection := fs.String("connection", "", "Connection `name` the pool lives on (required)")
	image := fs.String("image", "", "OCI `image` or provider template")
	var res resourceFlags
	res.register(fs)
	region := fs.String("region", "", "Provider `region`")
	size := fs.Int("size", 1, "How many ready sandboxes to keep")
	maxAge := fs.Duration("max-age", 0, "Replace pooled sandboxes older than this (default: chosen per provider)")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 1); err != nil {
		return err
	}
	if *connection == "" {
		return usagef("--connection is required")
	}
	if *size < 0 || *maxAge < 0 {
		return usagef("--size and --max-age must not be negative")
	}
	resources, err := res.proto()
	if err != nil {
		return err
	}
	req := &farstarv1.PutPoolRequest{
		Name:       pos[0],
		Connection: *connection,
		Image:      *image,
		Resources:  resources,
		Region:     *region,
		Size:       int32(*size),
	}
	if *maxAge > 0 {
		req.MaxAge = durationpb.New(*maxAge)
	}
	api, err := a.api()
	if err != nil {
		return err
	}
	resp, err := api.pools.PutPool(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	fmt.Fprintf(a.stdout, "Saved pool %s (size %d)\n", pos[0], resp.Msg.GetPool().GetSize())
	return nil
}

func runPoolsList(ctx context.Context, a *app, c *command, args []string) error {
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
	resp, err := api.pools.ListPools(ctx, connect.NewRequest(&farstarv1.ListPoolsRequest{}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	rows := make([][]string, 0, len(resp.Msg.GetPools()))
	for _, p := range resp.Msg.GetPools() {
		rows = append(rows, []string{
			p.GetName(),
			orDash(p.GetConnectionId()),
			orDash(p.GetImage()),
			orDash(p.GetRegion()),
			fmt.Sprintf("%d/%d", p.GetReady(), p.GetSize()),
			fmtDuration(p.GetMaxAge()),
		})
	}
	a.table([]string{"NAME", "CONNECTION", "IMAGE", "REGION", "READY", "MAX AGE"}, rows)
	return nil
}

func runPoolsRemove(ctx context.Context, a *app, c *command, args []string) error {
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
		_, err := api.pools.DeletePool(ctx, connect.NewRequest(&farstarv1.DeletePoolRequest{Name: name}))
		return err
	})
}
