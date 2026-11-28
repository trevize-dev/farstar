package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"farstar.sh/farstar/internal/control"
	"farstar.sh/farstar/internal/keyring"
	"farstar.sh/farstar/internal/token"
)

// newEncryptionKeyEntry returns a fresh "id:base64key" entry for
// FARSTAR_ENCRYPTION_KEYS. The ID carries the date, so a list of keys reads
// oldest last, plus random characters so two keys made the same day differ.
func newEncryptionKeyEntry() string {
	id := "k" + time.Now().UTC().Format("20060102") + "-" + strings.ToLower(randomSuffix())
	return id + ":" + token.EncodeKey(keyring.NewRawKey())
}

func randomSuffix() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	raw := keyring.NewRawKey()[:4]
	out := make([]byte, len(raw))
	for i, b := range raw {
		out[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(out)
}

// serverCommand runs the operator subcommands of "farstar server".
func serverCommand(ctx context.Context, args []string) error {
	switch args[0] {
	case "rekey":
		return rekeyCommand(ctx, args[1:])
	case "keys":
		return keysCommand(ctx, args[1:])
	case "tenants":
		return tenantsCommand(ctx, args[1:])
	case "takedown":
		return takedownCommand(ctx, args[1:])
	case "audit":
		return auditCommand(ctx, args[1:])
	case "-h", "--help", "help":
		fmt.Println(`usage:
  farstar server            run the server (modes from FARSTAR_MODES)
  farstar server rekey      re-seal every stored value under the primary key
  farstar server keys       count stored values per encryption key ID
  farstar server tenants    list, inspect, limit, suspend and delete tenants
  farstar server takedown   take a public port or a sandbox down (abuse reports)
  farstar server audit      list the audit trail of operator and account actions`)
		return nil
	}
	return fmt.Errorf("server: unknown subcommand %q (try: rekey, keys, tenants, takedown, audit)", args[0])
}

// rekeyCommand re-seals stored values under the primary key of
// FARSTAR_ENCRYPTION_KEYS. It is safe while servers run and safe to rerun.
func rekeyCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("server rekey", flag.ContinueOnError)
	batch := fs.Int("batch", 500, "rows per batch")
	dry := fs.Bool("dry-run", false, "count what would be re-sealed without writing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dbURL, err := requireEnv("FARSTAR_DATABASE_URL")
	if err != nil {
		return err
	}
	ring, err := encryptionKeyring()
	if err != nil {
		return err
	}
	results, err := control.Rekey(ctx, control.RekeyConfig{
		DatabaseURL: dbURL, Keyring: ring, BatchSize: *batch, DryRun: *dry, Logger: newLogger(),
	})
	verb := "resealed"
	if *dry {
		verb = "to reseal"
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "COLUMN\t%s\tRACED\tFAILED\n", strings.ToUpper(verb))
	var failed int64
	for _, r := range results {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\n", r.Column, r.Resealed, r.Raced, r.Failed)
		failed += r.Failed
	}
	_ = tw.Flush()
	if err != nil {
		return err
	}
	fmt.Printf("\nprimary key: %s\n", ring.PrimaryID())
	if err := printKeyUsage(ctx, dbURL, ring); err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("%d stored values did not open with any configured key; see the log for which rows", failed)
	}
	return nil
}

// keysCommand prints how many stored values each key ID still seals.
func keysCommand(ctx context.Context, args []string) error {
	if len(args) > 0 {
		return errors.New("server keys takes no arguments")
	}
	dbURL, err := requireEnv("FARSTAR_DATABASE_URL")
	if err != nil {
		return err
	}
	ring, err := encryptionKeyring()
	if err != nil {
		return err
	}
	return printKeyUsage(ctx, dbURL, ring)
}

func printKeyUsage(ctx context.Context, dbURL string, ring *keyring.Keyring) error {
	usage, err := control.KeyUsageReport(ctx, dbURL)
	if err != nil {
		return err
	}
	totals := map[string]int64{}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "COLUMN\tKEY ID\tROWS")
	for _, u := range usage {
		fmt.Fprintf(tw, "%s\t%s\t%d\n", u.Column, u.KeyID, u.Rows)
		totals[u.KeyID] += u.Rows
	}
	_ = tw.Flush()
	fmt.Println()
	for _, id := range ring.IDs() {
		n := totals[id]
		switch {
		case id == ring.PrimaryID():
			fmt.Printf("%s: %d rows (primary)\n", id, n)
		case n == 0:
			fmt.Printf("%s: no rows; it can be removed from the configuration\n", id)
		default:
			fmt.Printf("%s: %d rows; run \"farstar server rekey\" before removing it\n", id, n)
		}
		delete(totals, id)
	}
	for id, n := range totals {
		fmt.Printf("%s: %d rows sealed under a key that is NOT configured; they cannot be opened\n", id, n)
	}
	return nil
}
