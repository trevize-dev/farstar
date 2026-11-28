package daytona

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"farstar.sh/farstar/internal/provider"
)

// maxResponseBytes bounds how much of a response body is read. Exec output is
// the largest legitimate response; bootstrap commands print little.
const maxResponseBytes = 16 << 20

// apiError is a non-2xx response from the control API or the toolbox. It is
// the wrapped Err of the *provider.Error the driver returns, so callers can
// still reach the HTTP status with errors.As.
type apiError struct {
	// Status is the HTTP status code.
	Status int
	// Code is Daytona's machine-readable error code, when the body has one.
	Code string
	// Message is Daytona's error message, or a trimmed body.
	Message string
}

func (e *apiError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("HTTP %d (%s): %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
}

// statusOf returns the HTTP status behind err, or 0 when err did not come
// from an HTTP response.
func statusOf(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

// errorBody is the error shape of both APIs. The control API (NestJS) sends
// {statusCode, message, error}, where message is a string or, for validation
// failures, a list of strings. The toolbox adds code and source.
type errorBody struct {
	Message json.RawMessage `json:"message"`
	Error   string          `json:"error"`
	Code    string          `json:"code"`
}

// parseAPIError builds an apiError from a non-2xx response body.
func parseAPIError(status int, body []byte) *apiError {
	ae := &apiError{Status: status}
	var eb errorBody
	if json.Unmarshal(body, &eb) == nil {
		ae.Code = eb.Code
		var one string
		var many []string
		switch {
		case json.Unmarshal(eb.Message, &one) == nil:
			ae.Message = one
		case json.Unmarshal(eb.Message, &many) == nil:
			ae.Message = strings.Join(many, "; ")
		}
		if ae.Message == "" {
			ae.Message = eb.Error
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

// capacityPhrases are fragments of Daytona messages that mean "no room right
// now": an organization quota is used up or no runner can take the sandbox.
// Daytona does not document the exact texts or one status code for them, so
// the message decides. "limit exceeded" also appears in rate-limit errors;
// those are always HTTP 429 and classified before this list is consulted.
var capacityPhrases = []string{
	"quota",
	"capacity",
	"limit exceeded",
	"limit reached",
	"no available runner",
	"no runner available",
	"no runners available",
	"insufficient",
	"placement_unavailable",
	"out of resources",
}

// looksLikeCapacity reports whether text reads as a quota or capacity failure.
func looksLikeCapacity(text string) bool {
	t := strings.ToLower(text)
	for _, p := range capacityPhrases {
		if strings.Contains(t, p) {
			return true
		}
	}
	return false
}

// notRunningPhrases mark a request that failed only because the sandbox is
// stopped or still changing state. Daytona answers those with 400
// (SANDBOX_NOT_RUNNING on the classic API) or 409, neither of which means the
// request itself is wrong.
var notRunningPhrases = []string{
	"not running",
	"not started",
	"not_running",
	"is not ready",
	"state change in progress",
}

func looksNotRunning(text string) bool {
	t := strings.ToLower(text)
	for _, p := range notRunningPhrases {
		if strings.Contains(t, p) {
			return true
		}
	}
	return false
}

// classify maps a Daytona error response to a provider.Kind.
func classify(ae *apiError) provider.Kind {
	text := ae.Code + " " + ae.Message
	// Throttling first: "Rate limit exceeded" must not read as a quota error.
	if ae.Status == http.StatusTooManyRequests {
		return provider.KindRateLimited
	}
	// Capacity next, whatever the status: Daytona reports exhausted quotas
	// with a generic 4xx (403 or 400), and this kind drives failover.
	if ae.Status == http.StatusPaymentRequired || looksLikeCapacity(text) {
		return provider.KindCapacity
	}
	switch ae.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return provider.KindAuth
	case http.StatusNotFound, http.StatusGone:
		return provider.KindNotFound
	case http.StatusConflict, http.StatusRequestTimeout, http.StatusTooEarly:
		return provider.KindUnavailable
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return provider.KindUnsupported
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		if looksNotRunning(text) {
			return provider.KindUnavailable
		}
		// Fork and pause answer 422 "not supported for this sandbox" on the
		// container sandbox class.
		if strings.Contains(strings.ToLower(text), "not supported") {
			return provider.KindUnsupported
		}
		return provider.KindInvalid
	}
	if ae.Status >= 500 {
		return provider.KindUnavailable
	}
	if ae.Status >= 400 {
		return provider.KindInvalid
	}
	return provider.KindUnavailable
}

// wrap turns any error into a *provider.Error for op. Driver errors pass
// through with their kind; API errors are classified; everything else
// (network failures, timeouts, cancellation) is KindUnavailable.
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

// request describes one HTTP call.
type request struct {
	method string
	// url is the absolute URL without the query string.
	url   string
	query url.Values
	// json, when not nil, is sent as the JSON body.
	json any
	// body and contentType send a raw body instead; body is streamed.
	body        io.Reader
	contentType string
	// out, when not nil, receives the decoded JSON response.
	out any
	// timeout bounds the whole call, body included.
	timeout time.Duration
}

// do performs one HTTP call. Every call is bounded by r.timeout and by ctx,
// whichever ends first. It returns an *apiError for non-2xx responses and the
// transport error otherwise; callers pass the result through wrap.
func (d *Driver) do(ctx context.Context, r request) error {
	timeout := r.timeout
	if timeout <= 0 {
		timeout = d.callTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	target := r.url
	if len(r.query) > 0 {
		target += "?" + r.query.Encode()
	}
	body := r.body
	contentType := r.contentType
	if r.json != nil {
		raw, err := json.Marshal(r.json)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(raw)
		contentType = "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, r.method, target, body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+d.apiKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "farstar-daytona-driver")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if d.organizationID != "" {
		req.Header.Set("X-Daytona-Organization-ID", d.organizationID)
	}

	resp, err := d.http.Do(req)
	if err != nil {
		// Never include the request (and so the bearer token) in the error.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("%s %s: %w", r.method, redact(r.url), err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("%s %s: read response: %w", r.method, redact(r.url), err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return parseAPIError(resp.StatusCode, raw)
	}
	if r.out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, r.out); err != nil {
			return fmt.Errorf("%s %s: decode response: %w", r.method, redact(r.url), err)
		}
	}
	return nil
}

// redact strips userinfo from a URL before it is put in an error message.
func redact(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<url>"
	}
	u.User = nil
	u.RawQuery = ""
	return u.String()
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
