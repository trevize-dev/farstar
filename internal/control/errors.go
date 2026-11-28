package control

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgconn"

	"farstar.sh/farstar/internal/provider"
)

// errNotFound is returned by the store when a row does not exist for the
// tenant. It never distinguishes "missing" from "someone else's".
var errNotFound = errors.New("not found")

// Failure kinds recorded on sandboxes and placement attempts in addition to
// the provider kinds.
const (
	// kindBootstrap: the provider sandbox existed but the agent could not
	// be installed or did not reach the relay.
	kindBootstrap = "bootstrap"
	// kindTimeout: creation did not finish in time.
	kindTimeout = "timeout"
	// kindLost: the provider sandbox disappeared.
	kindLost = "lost"
	// kindNoPlacement: there was no connection to try.
	kindNoPlacement = "no_placement"
	// kindShutdown: the control plane stopped while creating.
	kindShutdown = "shutdown"
)

func invalidArgument(format string, args ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, args...))
}

func notFound(format string, args ...any) error {
	return connect.NewError(connect.CodeNotFound, fmt.Errorf(format, args...))
}

func failedPrecondition(format string, args ...any) error {
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(format, args...))
}

func alreadyExists(format string, args ...any) error {
	return connect.NewError(connect.CodeAlreadyExists, fmt.Errorf(format, args...))
}

func unavailable(format string, args ...any) error {
	return connect.NewError(connect.CodeUnavailable, fmt.Errorf(format, args...))
}

func aborted(format string, args ...any) error {
	return connect.NewError(connect.CodeAborted, fmt.Errorf(format, args...))
}

// codeForKind maps a failure kind to the Connect code a caller sees.
func codeForKind(kind string) connect.Code {
	switch kind {
	case string(provider.KindNotFound):
		return connect.CodeNotFound
	case string(provider.KindCapacity), string(provider.KindRateLimited):
		return connect.CodeResourceExhausted
	case string(provider.KindAuth), string(provider.KindUnsupported), kindNoPlacement:
		return connect.CodeFailedPrecondition
	case string(provider.KindInvalid):
		return connect.CodeInvalidArgument
	case kindTimeout:
		return connect.CodeDeadlineExceeded
	default:
		return connect.CodeUnavailable
	}
}

// providerError turns a driver error into a Connect error. Provider messages
// are shown as they are: the account is the caller's own.
func providerError(err error) error {
	return connect.NewError(codeForKind(string(provider.KindOf(err))), err)
}

// isUniqueViolation reports whether err is a Postgres unique violation.
func isUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

// isForeignKeyViolation reports whether err is a Postgres foreign-key
// violation.
func isForeignKeyViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23503"
}

// errorInterceptor makes sure only deliberate errors reach callers: Connect
// errors pass through, context errors keep their meaning, and anything else
// is logged and reported as an opaque internal error.
func (s *Server) errorInterceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			res, err := next(ctx, req)
			if err == nil {
				return res, nil
			}
			var ce *connect.Error
			switch {
			case errors.As(err, &ce):
				return nil, err
			case errors.Is(err, context.Canceled):
				return nil, connect.NewError(connect.CodeCanceled, err)
			case errors.Is(err, context.DeadlineExceeded):
				return nil, connect.NewError(connect.CodeDeadlineExceeded, err)
			}
			s.log.Error("request failed", "procedure", req.Spec().Procedure, "error", err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
		}
	}
}
