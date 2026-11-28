package control

import (
	"context"
	"fmt"
	"log/slog"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"farstar.sh/farstar/internal/keyring"
)

// sealedColumn is one database column that holds sealed values. key is a
// SQL expression that is unique and ordered per row (for keyset batches and
// for the compare-and-swap update); bind is the SQL form of the row's
// binding and must equal what the Go code passes to seal for that row.
type sealedColumn struct {
	table  string
	column string
	key    string
	bind   string
}

// sealedColumns lists every sealed column. A new sealed column must be added
// here, or rekey leaves it under the old key.
var sealedColumns = []sealedColumn{
	{"connections", "credentials", "id", `'connection:' || id`},         // connectionBind
	{"secrets", "value", "id", `'secret:' || tenant_id || ':' || name`}, // secretBind
	{"secret_versions", "value", `secret_id || ':' || lpad(version::text, 10, '0')`, // secretBind
		`(SELECT 'secret:' || s.tenant_id || ':' || s.name FROM secrets s WHERE s.id = secret_versions.secret_id)`},
	{"sandbox_grants", "ca_key", "sandbox_id", `'grant-ca:' || sandbox_id`},                 // grantCABind
	{"secret_stores", "credentials", "id", `'secret-store:' || id`},                         // storeBind
	{"connection_oauth", "tokens", "connection_id", `'connection-oauth:' || connection_id`}, // oauthBind
	{"auth_pending", "verifier", "id", `'auth-pending:' || id`},                             // pendingBind
}

func (c sealedColumn) name() string { return c.table + "." + c.column }

// keyIDSQL extracts the key ID from a sealed value in SQL, without
// decrypting: see internal/keyring for the format.
func keyIDSQL(col string) string {
	return fmt.Sprintf(`CASE
		WHEN get_byte(%[1]s, 0) = 1 THEN '%[2]s'
		WHEN get_byte(%[1]s, 0) = 2 AND length(%[1]s) > 2 + get_byte(%[1]s, 1)
			THEN encode(substring(%[1]s from 3 for get_byte(%[1]s, 1)), 'escape')
		ELSE '(unknown format)' END`, col, keyring.LegacyID)
}

// KeyUsage is how many rows of one column are sealed under one key.
type KeyUsage struct {
	Column string
	KeyID  string
	Rows   int64
}

// KeyUsageReport counts the stored values per key ID, so an operator can
// tell when an old key is no longer referenced and can be removed from
// FARSTAR_ENCRYPTION_KEYS. It only reads, and skips tables a database
// without the latest migrations does not have yet.
func KeyUsageReport(ctx context.Context, databaseURL string) ([]KeyUsage, error) {
	db, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("control: database: %w", err)
	}
	defer db.Close()
	return keyUsage(ctx, db)
}

func keyUsage(ctx context.Context, db *pgxpool.Pool) ([]KeyUsage, error) {
	var out []KeyUsage
	for _, c := range sealedColumns {
		var exists bool
		if err := db.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, c.table).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		rows, err := db.Query(ctx, `SELECT `+keyIDSQL(c.column)+`, count(*) FROM `+c.table+
			` WHERE length(`+c.column+`) > 0 GROUP BY 1`)
		if err != nil {
			return nil, fmt.Errorf("control: count keys of %s: %w", c.name(), err)
		}
		got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (KeyUsage, error) {
			u := KeyUsage{Column: c.name()}
			return u, r.Scan(&u.KeyID, &u.Rows)
		})
		if err != nil {
			return nil, err
		}
		sort.Slice(got, func(i, j int) bool { return got[i].KeyID < got[j].KeyID })
		out = append(out, got...)
	}
	return out, nil
}

// RekeyConfig configures Rekey.
type RekeyConfig struct {
	DatabaseURL string
	Keyring     *keyring.Keyring
	// BatchSize is how many rows are read per query; 500 when zero.
	BatchSize int
	// DryRun counts the rows that would be re-sealed without writing.
	DryRun bool
	Logger *slog.Logger
}

// RekeyResult is what Rekey did to one column.
type RekeyResult struct {
	Column string
	// Resealed rows are now under the primary key.
	Resealed int64
	// Raced rows changed while being re-sealed (a concurrent write, which
	// itself sealed under the primary) and were left alone.
	Raced int64
	// Failed rows did not open with any configured key; their errors
	// are logged by row key, never with values.
	Failed int64
}

// Rekey re-seals every stored value that is not under the primary key. It
// works in batches and each row is replaced with a compare-and-swap on its
// old ciphertext, so it is safe to run while servers are running (their
// writes already use the primary key) and safe to rerun after an
// interruption. Run KeyUsageReport afterwards: a key with no rows left can
// be removed. It applies pending migrations first, under the same lock the
// server uses.
func Rekey(ctx context.Context, cfg RekeyConfig) ([]RekeyResult, error) {
	if cfg.Keyring == nil {
		return nil, fmt.Errorf("control: rekey needs the keyring")
	}
	db, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("control: database: %w", err)
	}
	defer db.Close()
	if err := migrate(ctx, db); err != nil {
		return nil, fmt.Errorf("control: %w", err)
	}
	return rekey(ctx, db, cfg)
}

func rekey(ctx context.Context, db *pgxpool.Pool, cfg RekeyConfig) ([]RekeyResult, error) {
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 500
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	ring := cfg.Keyring
	header := ring.PrimaryHeader()
	var out []RekeyResult
	for _, c := range sealedColumns {
		res := RekeyResult{Column: c.name()}
		cursor := ""
		for {
			rows, err := db.Query(ctx, `SELECT `+c.key+`, `+c.bind+`, `+c.column+` FROM `+c.table+`
				WHERE `+c.key+` > $1 AND length(`+c.column+`) > 0
				AND substring(`+c.column+` from 1 for $2) <> $3
				ORDER BY `+c.key+` LIMIT $4`, cursor, len(header), header, cfg.BatchSize)
			if err != nil {
				return out, fmt.Errorf("control: rekey %s: %w", c.name(), err)
			}
			type item struct {
				key, bind string
				sealed    []byte
			}
			batch, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (item, error) {
				var it item
				var bind *string
				err := r.Scan(&it.key, &bind, &it.sealed)
				if bind != nil {
					it.bind = *bind
				}
				return it, err
			})
			if err != nil {
				return out, fmt.Errorf("control: rekey %s: %w", c.name(), err)
			}
			for _, it := range batch {
				cursor = it.key
				if !ring.NeedsReseal(it.sealed) {
					continue
				}
				plain, err := ring.Open(it.sealed, it.bind)
				if err != nil {
					res.Failed++
					cfg.Logger.Error("rekey: a stored value does not open", "column", c.name(), "row", it.key, "error", err)
					continue
				}
				if cfg.DryRun {
					res.Resealed++
					continue
				}
				resealed, err := ring.Seal(plain, it.bind)
				clear(plain)
				if err != nil {
					return out, err
				}
				tag, err := db.Exec(ctx, `UPDATE `+c.table+` SET `+c.column+` = $1 WHERE `+c.key+` = $2 AND `+c.column+` = $3`,
					resealed, it.key, it.sealed)
				if err != nil {
					return out, fmt.Errorf("control: rekey %s: %w", c.name(), err)
				}
				if tag.RowsAffected() == 1 {
					res.Resealed++
				} else {
					res.Raced++
				}
			}
			if len(batch) < cfg.BatchSize {
				break
			}
		}
		cfg.Logger.Info("rekey: column done", "column", c.name(), "resealed", res.Resealed, "raced", res.Raced, "failed", res.Failed)
		out = append(out, res)
	}
	return out, nil
}
