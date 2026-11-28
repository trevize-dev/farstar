package control

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"
)

type tenantKey struct{}

// tenantFrom returns the tenant the request was authenticated as. Every
// handler runs behind authInterceptor, so the value is always present there.
func tenantFrom(ctx context.Context) string {
	id, _ := ctx.Value(tenantKey{}).(string)
	return id
}

// bearerToken extracts the credential of an "Authorization: Bearer" header.
func bearerToken(header string) string {
	const p = "Bearer "
	if len(header) > len(p) && strings.EqualFold(header[:len(p)], p) {
		return strings.TrimSpace(header[len(p):])
	}
	return ""
}

// authInterceptor resolves "Authorization: Bearer fsk_..." to a tenant and
// rejects everything else with CodeUnauthenticated. A suspended tenant, or
// one being deleted, is refused with CodePermissionDenied, and a tenant over
// its API rate limit with CodeResourceExhausted.
func (s *Server) authInterceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			key := bearerToken(req.Header().Get("Authorization"))
			if !strings.HasPrefix(key, apiKeyPrefix) {
				return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("an API key is required: send \"Authorization: Bearer fsk_...\""))
			}
			acct, err := s.accountByKeyHash(ctx, hashAPIKey(key))
			if errors.Is(err, errNotFound) {
				return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("the API key is not valid"))
			}
			if err != nil {
				return nil, err
			}
			if msg := acct.refusal(); msg != "" {
				return nil, connect.NewError(connect.CodePermissionDenied, errors.New(msg))
			}
			s.noteRateLimits(acct.Tenant, acct.Limits)
			if rate, burst := acct.Limits[LimitAPIRate], acct.Limits[LimitAPIBurst]; !s.rates.allow(acct.Tenant, rate, burst) {
				return nil, rateLimited(rate, burst)
			}
			return next(context.WithValue(ctx, tenantKey{}, acct.Tenant), req)
		}
	}
}
