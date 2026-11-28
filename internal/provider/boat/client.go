package boat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"farstar.sh/farstar/internal/provider"
)

// maxResponseBytes bounds how much of a response body is read. Exec output is
// the largest legitimate response; bootstrap commands print little.
const maxResponseBytes = 16 << 20

// apiError is a non-2xx answer from the boat API. It is the wrapped Err of
// the *provider.Error the driver returns, so callers can still reach the
// HTTP status and boat's error code with errors.As.
type apiError struct {
	// Status is the HTTP status code.
	Status int
	// Code is boat's machine-readable error code, such as "limit_reached".
	Code string
	// Message is boat's error message, or a trimmed body.
	Message string
	// Details is error.details from the body, when there is one.
	Details map[string]any
	// RetryAfter is the wait boat asked for (Retry-After, retryAfter or
	// retryAfterSeconds), or zero.
	RetryAfter time.Duration
	// Op is the driver operation, used to name the scope a 403 is about.
	Op string
}

func (e *apiError) Error() string {
	msg := e.Message
	if e.Status == http.StatusForbidden && isScopeCode(e.Code) {
		if s := e.scope(); s != "" {
			msg += "; the access token lacks the boat scope " + strconv.Quote(s)
		}
	}
	if e.Code != "" {
		return fmt.Sprintf("HTTP %d (%s): %s", e.Status, e.Code, msg)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, msg)
}

// scope returns the scope a 403 is about: the one boat names in the error
// details, or else the scope the driver operation needs.
func (e *apiError) scope() string {
	for _, k := range []string{"scope", "requiredScope", "required_scope", "action", "requiredAction", "missingScope"} {
		if v, ok := e.Details[k].(string); ok && v != "" {
			return v
		}
	}
	return opScopes[e.Op]
}

// isScopeCode reports whether a 403 code means the token lacks an action.
func isScopeCode(code string) bool {
	return code == "api_key_action_forbidden"
}

// opScopes is the boat scope each driver operation needs.
var opScopes = map[string]string{
	"create":          "sandbox.create",
	"get":             "sandbox.read",
	"delete":          "sandbox.delete-own",
	"exec":            "exec",
	"write_file":      "file.write",
	"stop":            "sandbox.stop",
	"start":           "sandbox.resume",
	"snapshot":        "snapshot.write",
	"delete_snapshot": "snapshot.write",
}

// statusOf returns the HTTP status behind err, or 0.
func statusOf(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

// codeOf returns boat's error code behind err, or "".
func codeOf(err error) string {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

// errorBody is boat's error envelope:
// {ok, type, status, code, message, error: {code, message, status, details}}.
// 429 and 503 answers can also carry the wait at the top level.
type errorBody struct {
	Code              string `json:"code"`
	Message           string `json:"message"`
	RetryAfter        any    `json:"retryAfter"`
	RetryAfterSeconds any    `json:"retryAfterSeconds"`
	Error             *struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

// parseAPIError builds an apiError from a non-2xx response.
func parseAPIError(op string, status int, header http.Header, body []byte) *apiError {
	ae := &apiError{Status: status, Op: op}
	var eb errorBody
	if json.Unmarshal(body, &eb) == nil {
		ae.Code, ae.Message = eb.Code, eb.Message
		if eb.Error != nil {
			if ae.Code == "" {
				ae.Code = eb.Error.Code
			}
			if ae.Message == "" {
				ae.Message = eb.Error.Message
			}
			ae.Details = eb.Error.Details
		}
		ae.RetryAfter = max(seconds(eb.RetryAfter), seconds(eb.RetryAfterSeconds))
	}
	if header != nil {
		if s, err := strconv.Atoi(strings.TrimSpace(header.Get("Retry-After"))); err == nil && s > 0 {
			ae.RetryAfter = max(ae.RetryAfter, time.Duration(s)*time.Second)
		}
	}
	if ae.Message == "" {
		ae.Message = strings.TrimSpace(string(body))
	}
	if len(ae.Message) > 500 {
		ae.Message = ae.Message[:500] + "..."
	}
	if ae.Message == "" {
		ae.Message = http.StatusText(status)
	}
	return ae
}

// seconds reads a JSON number or numeric string as seconds.
func seconds(v any) time.Duration {
	switch x := v.(type) {
	case float64:
		if x > 0 && x < 1e7 {
			return time.Duration(x * float64(time.Second))
		}
	case string:
		if n, err := strconv.Atoi(x); err == nil && n > 0 && n < 1e7 {
			return time.Duration(n) * time.Second
		}
	}
	return 0
}

// detail returns a string field of error.details.
func (e *apiError) detail(key string) string {
	v, _ := e.Details[key].(string)
	return v
}

// retryable reports error.details.retryable.
func (e *apiError) retryable() bool {
	v, _ := e.Details["retryable"].(bool)
	return v
}

// Error codes the driver acts on. The full list is in the boat API overview.
const (
	codeRateLimited        = "rate_limited"
	codeIPRateLimited      = "IP_RATE_LIMIT_EXCEEDED"
	codeLimitReached       = "limit_reached"
	codeMemberLimit        = "member_limit_reached"
	codeTrialCompute       = "trial_compute_limit_reached"
	codeIdemInProgress     = "idempotency_in_progress"
	codeIdemReused         = "idempotency_key_reused"
	codeSandboxStarting    = "sandbox_starting"
	codeLegacyStarting     = "boat_starting"
	codeMachineNotRunning  = "machine_not_running"
	codeSandboxNotReady    = "sandbox_not_ready"
	codeSandboxStopping    = "sandbox_stopping"
	codeDirectFailed       = "sandbox_direct_failed"
	codeLegacyDirectFailed = "boat_direct_failed"
	codeNoReadyMachine     = "no_ready_machine"
	codeTrialAutoStop      = "trial_auto_stop_required"
	codeSnapshotExpired    = "snapshot_data_expired"
	codeSaveInProgress     = "save_in_progress"
	codeFileTooLarge       = "file_too_large"
)

// throttled reports a 429 that only says "slow down": the start windows and
// the per-IP limit. The concurrency and compute caps are quota.
func throttled(ae *apiError) bool {
	return ae.Status == http.StatusTooManyRequests &&
		(ae.Code == codeRateLimited || ae.Code == codeIPRateLimited || ae.Code == "")
}

// classify maps a boat error answer to a provider.Kind.
func classify(ae *apiError) provider.Kind {
	switch ae.Code {
	case codeLimitReached, codeMemberLimit, codeTrialCompute, codeNoReadyMachine,
		"trial_machine_class_not_allowed", "machine_class_plan_required", "org_suspended",
		"billing_required", "team_member_cap_reached", "credit_required":
		// Quota and plan limits: another provider may have room.
		return provider.KindCapacity
	case codeRateLimited, codeIPRateLimited:
		return provider.KindRateLimited
	case codeSandboxStarting, codeLegacyStarting, codeMachineNotRunning, codeSandboxNotReady,
		codeSandboxStopping, "sandbox_resuming", "sandbox_securing", codeIdemInProgress,
		codeSaveInProgress, "account_not_ready", codeDirectFailed, codeLegacyDirectFailed:
		return provider.KindUnavailable
	case codeSnapshotExpired, "snapshot_not_found":
		return provider.KindNotFound
	case "snapshots_disabled":
		return provider.KindUnsupported
	case codeIdemReused:
		return provider.KindInvalid
	}
	switch ae.Status {
	case http.StatusTooManyRequests:
		return provider.KindRateLimited
	case http.StatusPaymentRequired:
		return provider.KindCapacity
	case http.StatusUnauthorized, http.StatusForbidden:
		return provider.KindAuth
	case http.StatusNotFound, http.StatusGone:
		return provider.KindNotFound
	case http.StatusConflict, http.StatusRequestTimeout, http.StatusTooEarly:
		return provider.KindUnavailable
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return provider.KindUnsupported
	}
	if ae.Status >= 500 {
		return provider.KindUnavailable
	}
	if ae.Status >= 400 {
		return provider.KindInvalid
	}
	return provider.KindUnavailable
}

// wrap turns any error into a *provider.Error for op. Driver errors (also
// those a TokenSource returns) pass through with their kind; API errors are
// classified; everything else (network failures, timeouts, cancellation) is
// KindUnavailable.
func wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	var pe *provider.Error
	if errors.As(err, &pe) {
		return err
	}
	kind := provider.KindUnavailable
	var ae *apiError
	if errors.As(err, &ae) {
		kind = classify(ae)
	}
	return &provider.Error{Kind: kind, Provider: Name, Op: op, Err: err}
}

// errf builds a driver error of the given kind.
func errf(op string, kind provider.Kind, format string, args ...any) error {
	return provider.Errorf(Name, op, kind, format, args...)
}

// request describes one call to the boat API.
type request struct {
	// op is the driver operation, for scope messages.
	op     string
	method string
	// path is relative to the API base URL, such as "/sandboxes".
	path  string
	query url.Values
	// json, when not nil, is sent as the JSON body.
	json any
	// header holds extra request headers.
	header http.Header
	// out, when not nil, receives the decoded JSON response.
	out any
	// timeout bounds the call, body included; zero means the default.
	timeout time.Duration
	// noThrottleRetry turns off the wait-and-retry on a throttling 429.
	noThrottleRetry bool
}

// do performs one API call with a fresh access token. A 401 asks the token
// source once more, with the rejected token, and the call is sent once more
// with what it returns. A throttling 429 is waited out (up to maxRateWait per
// wait, maxRateRetries times) when ctx allows it. It returns an *apiError for
// a non-2xx answer; callers pass the result through wrap.
func (d *Driver) do(ctx context.Context, r request) error {
	tok, err := d.token(ctx, "")
	if err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		err = d.send(ctx, r, tok)
		if statusOf(err) == http.StatusUnauthorized && d.refreshable {
			fresh, terr := d.token(ctx, tok)
			if terr != nil {
				return terr
			}
			if fresh == tok {
				return err
			}
			tok = fresh
			err = d.send(ctx, r, tok)
		}
		var ae *apiError
		if r.noThrottleRetry || attempt >= d.maxRateRetries || !errors.As(err, &ae) || !throttled(ae) {
			return err
		}
		wait := ae.RetryAfter
		if wait <= 0 {
			wait = d.pollInterval << attempt
		}
		if wait > d.maxRateWait {
			// An hour or day window: retrying here does not help.
			return err
		}
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait {
			return err
		}
		if serr := sleep(ctx, wait); serr != nil {
			return err
		}
	}
}

// token returns an access token. rejected is the token boat just refused.
func (d *Driver) token(ctx context.Context, rejected string) (string, error) {
	tok, err := d.tokens(ctx, rejected)
	if err != nil {
		var pe *provider.Error
		if errors.As(err, &pe) {
			return "", err
		}
		return "", errf("token", provider.KindAuth, "token source: %v", err)
	}
	if tok == "" {
		return "", errf("token", provider.KindAuth, "token source returned no token")
	}
	return tok, nil
}

// send performs one HTTP call with tok.
func (d *Driver) send(ctx context.Context, r request, tok string) error {
	timeout := r.timeout
	if timeout <= 0 {
		timeout = d.callTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	target := d.apiURL + r.path
	if len(r.query) > 0 {
		target += "?" + r.query.Encode()
	}
	var body io.Reader
	if r.json != nil {
		raw, err := json.Marshal(r.json)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, target, body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	for k, vs := range r.header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "farstar-boat-driver")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if d.org != "" {
		req.Header.Set("X-Boat-Org", d.org)
	}

	resp, err := d.http.Do(req)
	if err != nil {
		// Never include the request (and so the token) in the error.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("%s %s: %w", r.method, r.path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("%s %s: read response: %w", r.method, r.path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return parseAPIError(r.op, resp.StatusCode, resp.Header, raw)
	}
	if r.out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, r.out); err != nil {
			return fmt.Errorf("%s %s: decode response: %w", r.method, r.path, err)
		}
	}
	return nil
}

// sleep waits for dur or until ctx ends.
func sleep(ctx context.Context, dur time.Duration) error {
	t := time.NewTimer(dur)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// withDefaultTimeout bounds ctx by d only when the caller set no deadline,
// so a caller that allows longer is not cut short.
func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

// untilDeadline is the time left on ctx, for a call that should run as long
// as its caller allows.
func untilDeadline(ctx context.Context) time.Duration {
	dl, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	if left := time.Until(dl); left > 0 {
		return left
	}
	return time.Nanosecond
}
