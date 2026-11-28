package control

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/internal/egress"
	"farstar.sh/farstar/internal/secretstore"
	"farstar.sh/farstar/internal/secretstore/vault"
)

// ---------------------------------------------------------------------------
// Secrets
// ---------------------------------------------------------------------------

// secretAPI implements farstar.v1.SecretService.
type secretAPI struct{ s *Server }

const (
	maxSecretValue       = 64 << 10
	maxSecretHosts       = 20
	maxSecretDescription = 1024
	maxRefPath           = 512
	maxRefKey            = 256
)

// secretNameRE is wider than other names: secrets are often named after
// environment variables or keys of other systems, up to 255 characters.
var secretNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,255}$`)

var headerFormats = map[farstarv1.HeaderFormat]string{
	farstarv1.HeaderFormat_HEADER_FORMAT_BEARER: string(egress.HeaderBearer),
	farstarv1.HeaderFormat_HEADER_FORMAT_BASIC:  string(egress.HeaderBasic),
	farstarv1.HeaderFormat_HEADER_FORMAT_RAW:    string(egress.HeaderRaw),
}

func headerFormatProto(f string) farstarv1.HeaderFormat {
	for k, v := range headerFormats {
		if v == f {
			return k
		}
	}
	return farstarv1.HeaderFormat_HEADER_FORMAT_UNSPECIFIED
}

func secretProto(sec *secretRow) *farstarv1.Secret {
	out := &farstarv1.Secret{
		Name: sec.Name, Hosts: sec.Hosts, Env: sec.Env, Placeholder: sec.Placeholder, UpdatedAt: timestamppb.New(sec.UpdatedAt),
		Description: sec.Description, HeaderName: sec.HeaderName, HeaderFormat: headerFormatProto(sec.HeaderFormat),
		Version: sec.Version,
	}
	if sec.isRef() {
		out.Version = 0
		out.Reference = &farstarv1.SecretReference{Store: sec.StoreName, Path: sec.RefPath, Key: sec.RefKey, Version: sec.RefVersion}
	}
	return out
}

// headerRule returns the egress rule of a stored secret, or nil.
func headerRule(sec *secretRow) *egress.HeaderRule {
	if sec.HeaderFormat == "" {
		return nil
	}
	return &egress.HeaderRule{Name: sec.HeaderName, Format: egress.HeaderFormat(sec.HeaderFormat)}
}

// checkSecretValue applies the rules every value must meet: it travels in
// a request header.
func checkSecretValue(value string) error {
	switch {
	case value == "":
		return invalidArgument("the secret value is required")
	case len(value) > maxSecretValue:
		return invalidArgument("the secret value is longer than %d bytes", maxSecretValue)
	case strings.ContainsAny(value, "\r\n\x00"):
		return invalidArgument("the secret value must not contain CR, LF or NUL: it is sent in an HTTP header")
	}
	return nil
}

// validRefPath accepts a store path: segments without traversal.
func validRefPath(p string) bool {
	if p == "" || len(p) > maxRefPath || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "?#%\\\x00\r\n") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return vault.ValidSecretPath(p)
}

// PutSecret implements farstar.v1.SecretService. An inline value is
// encrypted before it is stored and is never part of a response; a
// referenced value is never stored at all.
func (a secretAPI) PutSecret(ctx context.Context, req *connect.Request[farstarv1.PutSecretRequest]) (*connect.Response[farstarv1.PutSecretResponse], error) {
	s, tenant, m := a.s, tenantFrom(ctx), req.Msg
	if !secretNameRE.MatchString(m.GetName()) {
		return nil, invalidArgument("the secret name must be 1-255 characters of a-z, A-Z, 0-9, '.', '_' or '-'")
	}
	if err := s.checkLimit(ctx, s.store.db, tenant, LimitSecrets, m.GetName()); err != nil {
		return nil, err
	}
	w := secretWrite{TenantID: tenant, Name: m.GetName(), Env: m.GetEnv(), Description: m.GetDescription()}
	if len(w.Description) > maxSecretDescription || strings.ContainsRune(w.Description, 0) {
		return nil, invalidArgument("the description is longer than %d bytes", maxSecretDescription)
	}
	if w.Env != "" && !envKeyRE.MatchString(w.Env) {
		return nil, invalidArgument("env %q is not a valid environment variable name", w.Env)
	}
	if slices.Contains(egressEnvNames, w.Env) {
		return nil, invalidArgument("env %s is managed for the egress proxy", w.Env)
	}
	if len(m.GetHosts()) == 0 {
		return nil, invalidArgument("at least one host is required: a secret without hosts is never sent anywhere")
	}
	// Bound the list before the de-duplicating loop below looks at it.
	if len(m.GetHosts()) > maxSecretHosts {
		return nil, invalidArgument("a secret may have at most %d hosts", maxSecretHosts)
	}
	for _, h := range m.GetHosts() {
		h = strings.ToLower(strings.TrimSpace(h))
		if err := egress.ValidateHostPattern(h); err != nil {
			return nil, invalidArgument("host %q %v", h, err)
		}
		if !slices.Contains(w.Hosts, h) {
			w.Hosts = append(w.Hosts, h)
		}
	}
	if len(w.Hosts) > maxSecretHosts {
		return nil, invalidArgument("a secret may have at most %d hosts", maxSecretHosts)
	}

	// Header rule: optional; a format alone means the Authorization header.
	if f := m.GetHeaderFormat(); f != farstarv1.HeaderFormat_HEADER_FORMAT_UNSPECIFIED {
		format, ok := headerFormats[f]
		if !ok {
			return nil, invalidArgument("unknown header_format")
		}
		w.HeaderName, w.HeaderFormat = strings.TrimSpace(m.GetHeaderName()), format
		if w.HeaderName == "" {
			w.HeaderName = "Authorization"
		}
		if err := (&egress.HeaderRule{Name: w.HeaderName, Format: egress.HeaderFormat(format)}).Validate(); err != nil {
			return nil, invalidArgument("header rule: %v", err)
		}
	} else if m.GetHeaderName() != "" {
		return nil, invalidArgument("header_name needs a header_format (bearer, basic or raw)")
	}

	sources := 0
	for _, set := range []bool{m.GetValue() != "", m.GetReference() != nil} {
		if set {
			sources++
		}
	}
	if sources != 1 {
		return nil, invalidArgument("exactly one of value and reference is required")
	}
	bind := secretBind(tenant, m.GetName())
	switch {
	case m.GetReference() != nil:
		ref := m.GetReference()
		st, err := s.store.storeByName(ctx, tenant, ref.GetStore())
		if errors.Is(err, errNotFound) {
			return nil, notFound("secret store %q not found", ref.GetStore())
		}
		if err != nil {
			return nil, err
		}
		if !validRefPath(ref.GetPath()) {
			return nil, invalidArgument("reference path must be a path such as app/github, without '..' or a leading '/'")
		}
		if ref.GetKey() == "" || len(ref.GetKey()) > maxRefKey || strings.ContainsAny(ref.GetKey(), "\r\n\x00") {
			return nil, invalidArgument("reference key must be 1-%d characters", maxRefKey)
		}
		if ref.GetVersion() < 0 {
			return nil, invalidArgument("reference version must not be negative")
		}
		w.StoreID, w.RefPath, w.RefKey, w.RefVersion = st.ID, ref.GetPath(), ref.GetKey(), ref.GetVersion()
	default:
		value := m.GetValue()
		if err := checkSecretValue(value); err != nil {
			return nil, err
		}
		sealed, err := s.box.seal([]byte(value), bind)
		if err != nil {
			return nil, err
		}
		w.Value = sealed
		w.Unchanged = func(stored []byte) bool {
			old, err := s.box.open(stored, bind)
			return err == nil && subtle.ConstantTimeCompare(old, []byte(value)) == 1
		}
	}
	row, err := s.store.putSecret(ctx, w)
	if err != nil {
		return nil, err
	}
	s.notifyGrants()
	return connect.NewResponse(&farstarv1.PutSecretResponse{Secret: secretProto(&row)}), nil
}

// ListSecrets implements farstar.v1.SecretService.
func (a secretAPI) ListSecrets(ctx context.Context, _ *connect.Request[farstarv1.ListSecretsRequest]) (*connect.Response[farstarv1.ListSecretsResponse], error) {
	rows, err := a.s.store.listSecrets(ctx, tenantFrom(ctx))
	if err != nil {
		return nil, err
	}
	out := &farstarv1.ListSecretsResponse{}
	for i := range rows {
		out.Secrets = append(out.Secrets, secretProto(&rows[i]))
	}
	return connect.NewResponse(out), nil
}

// DeleteSecret implements farstar.v1.SecretService. Deleting a secret also
// withdraws it from every sandbox it was granted to.
func (a secretAPI) DeleteSecret(ctx context.Context, req *connect.Request[farstarv1.DeleteSecretRequest]) (*connect.Response[farstarv1.DeleteSecretResponse], error) {
	name := req.Msg.GetName()
	if err := a.s.store.deleteSecret(ctx, tenantFrom(ctx), name); err != nil {
		if errors.Is(err, errNotFound) {
			return nil, notFound("secret %q not found", name)
		}
		return nil, err
	}
	a.s.notifyGrants()
	return connect.NewResponse(&farstarv1.DeleteSecretResponse{}), nil
}

// ListSecretVersions implements farstar.v1.SecretService.
func (a secretAPI) ListSecretVersions(ctx context.Context, req *connect.Request[farstarv1.ListSecretVersionsRequest]) (*connect.Response[farstarv1.ListSecretVersionsResponse], error) {
	sec, versions, err := a.s.store.secretVersions(ctx, tenantFrom(ctx), req.Msg.GetName())
	if errors.Is(err, errNotFound) {
		return nil, notFound("secret %q not found", req.Msg.GetName())
	}
	if err != nil {
		return nil, err
	}
	out := &farstarv1.ListSecretVersionsResponse{}
	for _, v := range versions {
		out.Versions = append(out.Versions, &farstarv1.SecretVersion{
			Version: v.Version, CreatedAt: timestamppb.New(v.CreatedAt), Current: v.Version == sec.Version && !sec.isRef(),
		})
	}
	return connect.NewResponse(out), nil
}

// RollbackSecret implements farstar.v1.SecretService.
func (a secretAPI) RollbackSecret(ctx context.Context, req *connect.Request[farstarv1.RollbackSecretRequest]) (*connect.Response[farstarv1.RollbackSecretResponse], error) {
	s, tenant, m := a.s, tenantFrom(ctx), req.Msg
	if m.GetVersion() <= 0 {
		return nil, invalidArgument("version must be positive")
	}
	bind := secretBind(tenant, m.GetName())
	row, err := s.store.rollbackSecret(ctx, tenant, m.GetName(), m.GetVersion(), func(sealed []byte) ([]byte, error) {
		plain, err := s.box.open(sealed, bind)
		if err != nil {
			return nil, err
		}
		return s.box.seal(plain, bind)
	})
	if errors.Is(err, errNotFound) {
		return nil, notFound("secret %q has no version %d", m.GetName(), m.GetVersion())
	}
	if err != nil {
		return nil, err
	}
	s.notifyGrants()
	return connect.NewResponse(&farstarv1.RollbackSecretResponse{Secret: secretProto(&row)}), nil
}

// DeleteSecretVersion implements farstar.v1.SecretService.
func (a secretAPI) DeleteSecretVersion(ctx context.Context, req *connect.Request[farstarv1.DeleteSecretVersionRequest]) (*connect.Response[farstarv1.DeleteSecretVersionResponse], error) {
	m := req.Msg
	switch err := a.s.store.deleteSecretVersion(ctx, tenantFrom(ctx), m.GetName(), m.GetVersion()); {
	case errors.Is(err, errNotFound):
		return nil, notFound("secret %q has no version %d", m.GetName(), m.GetVersion())
	case errors.Is(err, errVersionCurrent):
		return nil, failedPrecondition("version %d is the current version of %s; put a new value or roll back first", m.GetVersion(), m.GetName())
	case err != nil:
		return nil, err
	}
	a.s.notifyGrants()
	return connect.NewResponse(&farstarv1.DeleteSecretVersionResponse{}), nil
}

// OnGrantsChanged registers fn to be called whenever a secret value, a
// secret or a secret store changes, so that an egress grant cache in the
// same process (egress.CachedResolver.ForgetAll) picks the change up at the
// next request instead of after its TTL. Call it before serving.
func (s *Server) OnGrantsChanged(fn func()) { s.grantsChanged = fn }

func (s *Server) notifyGrants() {
	if s.grantsChanged != nil {
		s.grantsChanged()
	}
}

// ---------------------------------------------------------------------------
// Secret stores
// ---------------------------------------------------------------------------

// storeAPI implements farstar.v1.SecretStoreService.
type storeAPI struct{ s *Server }

func storeProto(r *storeRow) *farstarv1.SecretStore {
	out := &farstarv1.SecretStore{
		Name: r.Name, Kind: r.Kind, CreatedAt: timestamppb.New(r.CreatedAt), UpdatedAt: timestamppb.New(r.UpdatedAt),
	}
	if r.CacheTTL > 0 {
		out.CacheTtl = durationpb.New(r.CacheTTL)
	}
	if r.Kind == vault.Kind {
		var c vault.Config
		if json.Unmarshal(r.Config, &c) == nil {
			out.Config = &farstarv1.SecretStore_Vault{Vault: &farstarv1.VaultStoreConfig{
				Address: c.Address, Mount: c.Mount, Namespace: c.Namespace, CaCert: c.CACert,
				AuthMethod: c.AuthMethod, ApproleMount: c.AppRoleMount,
			}}
		}
	}
	return out
}

// PutSecretStore implements farstar.v1.SecretStoreService.
func (a storeAPI) PutSecretStore(ctx context.Context, req *connect.Request[farstarv1.PutSecretStoreRequest]) (*connect.Response[farstarv1.PutSecretStoreResponse], error) {
	s, tenant, m := a.s, tenantFrom(ctx), req.Msg
	if !validName(m.GetName()) {
		return nil, invalidArgument("the store name must be 1-63 characters of a-z, A-Z, 0-9, '.', '_' or '-'")
	}
	if err := s.checkLimit(ctx, s.store.db, tenant, LimitSecretStores, m.GetName()); err != nil {
		return nil, err
	}
	var ttl time.Duration
	if m.GetCacheTtl() != nil {
		var err error
		if ttl, err = validateDuration("cache_ttl", m.GetCacheTtl()); err != nil {
			return nil, err
		}
		if ttl != 0 && (ttl < time.Second || ttl > maxRefTTL) {
			return nil, invalidArgument("cache_ttl must be between 1s and %s", maxRefTTL)
		}
	}
	vc := m.GetVault()
	if vc == nil {
		return nil, invalidArgument("a store configuration is required; supported kinds: vault")
	}
	cfg := vault.Config{
		Address: strings.TrimSpace(vc.GetAddress()), Mount: strings.Trim(vc.GetMount(), "/"), Namespace: strings.Trim(vc.GetNamespace(), "/"),
		CACert: vc.GetCaCert(), AuthMethod: vc.GetAuthMethod(), AppRoleMount: strings.Trim(vc.GetApproleMount(), "/"),
	}
	var newCreds *vault.Credentials
	if c := m.GetVaultCredentials(); c != nil {
		newCreds = &vault.Credentials{Token: c.GetToken(), RoleID: c.GetRoleId(), SecretID: c.GetSecretId()}
	}
	var cfgErr error
	row, err := s.store.putStore(ctx, tenant, m.GetName(), vault.Kind, ttl, func(id string, existing bool) ([]byte, []byte, error) {
		creds := newCreds
		if creds == nil {
			if !existing {
				cfgErr = invalidArgument("credentials are required when creating a store")
				return nil, nil, cfgErr
			}
			cur, err := s.store.storeByName(ctx, tenant, m.GetName())
			if err != nil {
				return nil, nil, err
			}
			plain, err := s.box.open(cur.Credentials, storeBind(cur.ID))
			if err != nil {
				return nil, nil, err
			}
			var old vault.Credentials
			if err := json.Unmarshal(plain, &old); err != nil {
				return nil, nil, err
			}
			creds = &old
		}
		// Validate fills in the defaults (mount, approle_mount).
		if err := cfg.Validate(*creds, s.cfg.SecretStores); err != nil {
			cfgErr = invalidArgument("%s", secretstore.Message(err))
			return nil, nil, cfgErr
		}
		config, err := json.Marshal(cfg)
		if err != nil || newCreds == nil {
			return config, nil, err
		}
		raw, err := json.Marshal(creds)
		if err != nil {
			return nil, nil, err
		}
		sealed, err := s.box.seal(raw, storeBind(id))
		return config, sealed, err
	})
	if cfgErr != nil {
		return nil, cfgErr
	}
	if err != nil {
		return nil, err
	}
	s.refs.forgetStore(row.ID)
	s.notifyGrants()
	return connect.NewResponse(&farstarv1.PutSecretStoreResponse{Store: storeProto(&row)}), nil
}

// ListSecretStores implements farstar.v1.SecretStoreService.
func (a storeAPI) ListSecretStores(ctx context.Context, _ *connect.Request[farstarv1.ListSecretStoresRequest]) (*connect.Response[farstarv1.ListSecretStoresResponse], error) {
	rows, err := a.s.store.listStores(ctx, tenantFrom(ctx))
	if err != nil {
		return nil, err
	}
	out := &farstarv1.ListSecretStoresResponse{}
	for i := range rows {
		out.Stores = append(out.Stores, storeProto(&rows[i]))
	}
	return connect.NewResponse(out), nil
}

// DeleteSecretStore implements farstar.v1.SecretStoreService.
func (a storeAPI) DeleteSecretStore(ctx context.Context, req *connect.Request[farstarv1.DeleteSecretStoreRequest]) (*connect.Response[farstarv1.DeleteSecretStoreResponse], error) {
	s, tenant, name := a.s, tenantFrom(ctx), req.Msg.GetName()
	row, err := s.store.storeByName(ctx, tenant, name)
	if err == nil {
		err = s.store.deleteStore(ctx, tenant, name)
	}
	switch {
	case errors.Is(err, errNotFound):
		return nil, notFound("secret store %q not found", name)
	case errors.Is(err, errInUse):
		return nil, failedPrecondition("secrets still refer to store %s; delete or change them first", name)
	case err != nil:
		return nil, err
	}
	s.refs.forgetStore(row.ID)
	s.notifyGrants()
	return connect.NewResponse(&farstarv1.DeleteSecretStoreResponse{}), nil
}

// TestSecretStore implements farstar.v1.SecretStoreService. A failure is
// reported in the response, not as an RPC error, with the driver's
// sanitized message only.
func (a storeAPI) TestSecretStore(ctx context.Context, req *connect.Request[farstarv1.TestSecretStoreRequest]) (*connect.Response[farstarv1.TestSecretStoreResponse], error) {
	s, tenant, m := a.s, tenantFrom(ctx), req.Msg
	row, err := s.store.storeByName(ctx, tenant, m.GetName())
	if errors.Is(err, errNotFound) {
		return nil, notFound("secret store %q not found", m.GetName())
	}
	if err != nil {
		return nil, err
	}
	var ref *secretstore.Ref
	if m.GetPath() != "" || m.GetKey() != "" {
		if !validRefPath(m.GetPath()) || m.GetKey() == "" {
			return nil, invalidArgument("a test read needs a valid path and a key")
		}
		ref = &secretstore.Ref{Path: m.GetPath(), Key: m.GetKey()}
	}
	st, err := s.openStore(row)
	if err == nil {
		tctx, cancel := context.WithTimeout(ctx, 2*refFetchTimeout)
		err = st.Test(tctx, ref)
		cancel()
	}
	if err != nil {
		return connect.NewResponse(&farstarv1.TestSecretStoreResponse{Ok: false, Error: secretstore.Message(err)}), nil
	}
	return connect.NewResponse(&farstarv1.TestSecretStoreResponse{Ok: true}), nil
}

// openStore returns the opened store of a row, from the ref cache.
func (s *Server) openStore(row storeRow) (secretstore.Store, error) {
	return s.refs.storeFor(row, func() ([]byte, error) { return s.box.open(row.Credentials, storeBind(row.ID)) })
}
