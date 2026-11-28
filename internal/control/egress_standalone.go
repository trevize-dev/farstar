package control

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"farstar.sh/farstar/internal/egress"
	"farstar.sh/farstar/internal/keyring"
	"farstar.sh/farstar/internal/secretstore"
)

// EgressResolverConfig configures NewEgressResolver.
type EgressResolverConfig struct {
	DatabaseURL string
	// Keyring opens stored values. It needs every key still in use, not
	// only the primary: this process never writes.
	Keyring *keyring.Keyring
	// SecretStores is the operator's policy for external secret stores;
	// it must match the control plane's.
	SecretStores secretstore.Options
	Logger       *slog.Logger
	// Gate, when set, refuses suspended tenants and tenants over their
	// egress traffic allowance (see TenantGate).
	Gate *TenantGate
}

// NewEgressResolver returns the grant resolver for an egress proxy that runs
// in its own process, without a control plane beside it. It only reads the
// database: it applies no migrations and needs no signing key. Values of
// referenced secrets are read from their stores by this process and cached
// in its memory. Call the returned function to close the database pool.
func NewEgressResolver(ctx context.Context, cfg EgressResolverConfig) (egress.GrantResolver, func(), error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Keyring == nil {
		return nil, nil, fmt.Errorf("control: an egress resolver needs the keyring")
	}
	db, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, nil, fmt.Errorf("control: database: %w", err)
	}
	s := &Server{log: cfg.Logger, store: &store{db: db}, box: &sealer{ring: cfg.Keyring}, refs: newRefCache(cfg.SecretStores), gate: cfg.Gate}
	s.authorities.entries = map[string]cachedAuthority{}
	return grantResolver{s}, db.Close, nil
}
