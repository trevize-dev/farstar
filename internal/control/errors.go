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
// are shown as they are: the account is the caller's own. Any other error (a
// database error on the way to the provider) is returned unchanged, so that
// errorInterceptor logs it and the caller sees only an internal error.
func providerError(err error) error {
	var ce *connect.Error
	if errors.As(err, &ce) || !isProviderError(err) {
		return err
	}
	return connect.NewError(codeForKind(string(provider.KindOf(err))), err)
}

// errInternal is what a caller is shown of a failure inside the control
// plane, such as a database error, where the error is not returned through
// errorInterceptor (a probe step, a message built from several errors).
var errInternal = errors.New("internal error")

// hideInternal logs err and returns errInternal in its place. Driver errors
// pass through unchanged.
func (s *Server) hideInternal(what string, err error) error {
	if err == nil || isProviderError(err) {
		return err
	}
	s.log.Error(what, "error", err)
	return errInternal
}

// isUniqueViolation reports whether err is a Postgres unique violation.
func isUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

// isTextEncodingError reports whether Postgres refused a value it cannot
// store as text or jsonb: a NUL byte (22021) or a \u0000 escape (22P05).
func isTextEncodingError(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && (pg.Code == "22021" || pg.Code == "22P05")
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
			if isTextEncodingError(err) {
				// A NUL byte in some field that no validator caught.
				return nil, invalidArgument("a field of the request contains a NUL byte or text Postgres cannot store")
			}
			s.log.Error("request failed", "procedure", req.Spec().Procedure, "error", err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
		}
	}
}
