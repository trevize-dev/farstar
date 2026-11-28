package cli

import (
	"context"
	"fmt"
	"os"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
)

func storeCommands() []*command {
	return []*command{
		{
			name:  "stores put",
			args:  "NAME",
			short: "Create or replace an external secret store (HashiCorp Vault, KV v2)",
			long: `A secret store keeps secret values outside Farstar. A secret created with
'farstar secrets put --ref STORE:PATH#KEY' is read from it when a sandbox
needs it, cached in memory for --cache-ttl (default 60s), and never written
to Farstar's database.

Authentication is a token (--token-file, or stdin) or an AppRole
(--role-id with --secret-id-file). When replacing a store, omit the
credentials to keep the stored ones. Credentials are stored encrypted and
never shown again.

The server refuses store addresses on private, loopback and link-local
networks unless the operator set FARSTAR_SECRET_STORE_ALLOW_PRIVATE=true.`,
			example: `farstar stores put vault --address https://vault.example.com:8200 --token-file ~/.vault-token
farstar stores put vault --address https://vault.example.com:8200 --auth approle --role-id 1234 --secret-id-file sid.txt`,
			run: runStoresPut,
		},
		{
			name:    "stores list",
			short:   "List secret stores (never credentials)",
			example: "farstar stores list --json",
			run:     runStoresList,
		},
		{
			name:    "stores test",
			args:    "NAME",
			short:   "Check that a store is reachable and accepts the credentials",
			long:    "With --path and --key it also reads that value, and discards it; the value is never shown.",
			example: "farstar stores test vault --path ci/github --key token",
			run:     runStoresTest,
		},
		{
			name:    "stores remove",
			args:    "NAME...",
			short:   "Remove secret stores no secret refers to",
			example: "farstar stores remove vault",
			run:     runStoresRemove,
		},
	}
}

// readCredential reads one credential from a file, or from stdin ("-").
func (a *app) readCredential(path string) (string, error) {
	if path == "-" {
		raw, err := a.readAllStdin(64 << 10)
		return trimNewline(string(raw)), err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", failf("invalid_argument", "%v", err)
	}
	return trimNewline(string(raw)), nil
}

func runStoresPut(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	address := fs.String("address", "", "Vault `URL`, such as https://vault.example.com:8200 (required)")
	mount := fs.String("mount", "", "KV v2 mount `path` (default secret)")
	namespace := fs.String("namespace", "", "Vault Enterprise `namespace`")
	caFile := fs.String("ca-file", "", "PEM `file` of CA certificates for Vault's certificate")
	auth := fs.String("auth", "token", "Auth `method`: token or approle")
	approleMount := fs.String("approle-mount", "", "AppRole auth mount `path` (default approle)")
	tokenFile := fs.String("token-file", "", "Read the Vault token from this `file`; - means stdin")
	roleID := fs.String("role-id", "", "AppRole role `ID`")
	secretIDFile := fs.String("secret-id-file", "", "Read the AppRole secret ID from this `file`; - means stdin")
	ttl := fs.Duration("cache-ttl", 0, "How long a value is cached in memory (default 60s)")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 1); err != nil {
		return err
	}
	if *address == "" {
		return usagef("--address is required")
	}
	cfg := &farstarv1.VaultStoreConfig{Address: *address, Mount: *mount, Namespace: *namespace, AuthMethod: *auth, ApproleMount: *approleMount}
	if *caFile != "" {
		raw, err := os.ReadFile(*caFile)
		if err != nil {
			return failf("invalid_argument", "%v", err)
		}
		cfg.CaCert = string(raw)
	}
	req := &farstarv1.PutSecretStoreRequest{Name: pos[0], Config: &farstarv1.PutSecretStoreRequest_Vault{Vault: cfg}}
	if *ttl > 0 {
		req.CacheTtl = durationpb.New(*ttl)
	}
	var creds *farstarv1.VaultCredentials
	switch *auth {
	case "token":
		if *roleID != "" || *secretIDFile != "" {
			return usagef("--role-id and --secret-id-file need --auth approle")
		}
		if *tokenFile != "" {
			tok, err := a.readCredential(*tokenFile)
			if err != nil {
				return err
			}
			creds = &farstarv1.VaultCredentials{Token: tok}
		}
	case "approle":
		if *tokenFile != "" {
			return usagef("--token-file needs --auth token")
		}
		if (*roleID == "") != (*secretIDFile == "") {
			return usagef("--auth approle needs both --role-id and --secret-id-file")
		}
		if *roleID != "" {
			sid, err := a.readCredential(*secretIDFile)
			if err != nil {
				return err
			}
			creds = &farstarv1.VaultCredentials{RoleId: *roleID, SecretId: sid}
		}
	default:
		return usagef("--auth must be token or approle")
	}
	if creds != nil {
		req.Credentials = &farstarv1.PutSecretStoreRequest_VaultCredentials{VaultCredentials: creds}
	}
	api, err := a.api()
	if err != nil {
		return err
	}
	resp, err := api.stores.PutSecretStore(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	fmt.Fprintf(a.stdout, "Saved secret store %s\n", pos[0])
	return nil
}

func runStoresList(ctx context.Context, a *app, c *command, args []string) error {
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
	resp, err := api.stores.ListSecretStores(ctx, connect.NewRequest(&farstarv1.ListSecretStoresRequest{}))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(resp.Msg)
	}
	rows := make([][]string, 0, len(resp.Msg.GetStores()))
	for _, s := range resp.Msg.GetStores() {
		v := s.GetVault()
		ttl := "60s"
		if s.GetCacheTtl() != nil {
			ttl = fmtDuration(s.GetCacheTtl())
		}
		rows = append(rows, []string{s.GetName(), s.GetKind(), orDash(v.GetAddress()), orDash(v.GetMount()), orDash(v.GetAuthMethod()), ttl})
	}
	a.table([]string{"NAME", "KIND", "ADDRESS", "MOUNT", "AUTH", "CACHE TTL"}, rows)
	return nil
}

func runStoresTest(ctx context.Context, a *app, c *command, args []string) error {
	fs := a.flagSet(c)
	path := fs.String("path", "", "Also read the secret at this `path`")
	key := fs.String("key", "", "Field of the secret to read (with --path)")
	pos, _, err := a.parse(c, fs, args, false)
	if err != nil {
		return err
	}
	if err := exactArgs(c, pos, 1); err != nil {
		return err
	}
	if (*path == "") != (*key == "") {
		return usagef("--path and --key go together")
	}
	api, err := a.api()
	if err != nil {
		return err
	}
	resp, err := api.stores.TestSecretStore(ctx, connect.NewRequest(&farstarv1.TestSecretStoreRequest{Name: pos[0], Path: *path, Key: *key}))
	if err != nil {
		return err
	}
	if a.json {
		if err := a.printJSON(resp.Msg); err != nil {
			return err
		}
	} else if resp.Msg.GetOk() {
		what := "reachable, credentials accepted"
		if *path != "" {
			what += ", " + strings.TrimSpace(*path) + "#" + *key + " readable"
		}
		fmt.Fprintf(a.stdout, "%s: %s\n", pos[0], what)
	}
	if !resp.Msg.GetOk() {
		return failf("store_test_failed", "%s: %s", pos[0], resp.Msg.GetError())
	}
	return nil
}

func runStoresRemove(ctx context.Context, a *app, c *command, args []string) error {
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
		_, err := api.stores.DeleteSecretStore(ctx, connect.NewRequest(&farstarv1.DeleteSecretStoreRequest{Name: name}))
		return err
	})
}
