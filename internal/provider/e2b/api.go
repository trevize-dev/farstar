package e2b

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

const (
	// apiTimeout bounds one control API call. E2B's own SDKs use 60 seconds.
	apiTimeout = 60 * time.Second
	// maxSessions caps the envd sessions the driver remembers. A forgotten
	// one is fetched again from the control API.
	maxSessions = 4096
	// maxAPIBody bounds how much of a control API response is read.
	maxAPIBody = 16 << 20
	// listPageLimit is the page size asked of GET /v2/sandboxes.
	listPageLimit = 100
	// maxListPages bounds the pages followed when looking up a sandbox by
	// its idempotency key; the metadata filter makes more than one unlikely.
	maxListPages = 10
)

// apiSandbox is the "Sandbox" schema returned by create and connect.
type apiSandbox struct {
	SandboxID       string `json:"sandboxID"`
	TemplateID      string `json:"templateID"`
	EnvdVersion     string `json:"envdVersion"`
	EnvdAccessToken string `json:"envdAccessToken"`
	Domain          string `json:"domain"`
}

// apiSandboxDetail covers the "SandboxDetail" and "ListedSandbox" schemas.
type apiSandboxDetail struct {
	SandboxID       string            `json:"sandboxID"`
	TemplateID      string            `json:"templateID"`
	StartedAt       time.Time         `json:"startedAt"`
	EndAt           time.Time         `json:"endAt"`
	State           string            `json:"state"`
	Metadata        map[string]string `json:"metadata"`
	EnvdVersion     string            `json:"envdVersion"`
	EnvdAccessToken string            `json:"envdAccessToken"`
	Domain          string            `json:"domain"`
}

// apiNewSandbox is the "NewSandboxV2" request body.
type apiNewSandbox struct {
	TemplateID string            `json:"templateID"`
	Timeout    int32             `json:"timeout"`
	CPUCount   int32             `json:"cpuCount,omitempty"`
	MemoryMB   int32             `json:"memoryMB,omitempty"`
	AutoPause  bool              `json:"autoPause"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	EnvVars    map[string]string `json:"envVars,omitempty"`
}

// apiConnect is the "ConnectSandboxV2" request body.
type apiConnect struct {
	Timeout int32 `json:"timeout"`
}

// apiSnapshotRequest is the "SandboxSnapshotRequest" body.
type apiSnapshotRequest struct {
	Name   string `json:"name,omitempty"`
	Memory bool   `json:"memory"`
}

// apiSnapshotInfo is the "SnapshotInfo" schema.
type apiSnapshotInfo struct {
	SnapshotID string `json:"snapshotID"`
}

// statusError is a non-2xx answer from the control API, envd, or the proxy in
// front of envd. It is the Err inside the *provider.Error the driver returns,
// so callers can still reach the status with errors.As.
type statusError struct {
	// Status is the HTTP status code.
	Status int
	// Code is E2B's machine-readable error_code, when the body carried one.
	Code string
	// Message is the server's message, or the raw body when it was not JSON.
	Message string
}

func (e *statusError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	if e.Code != "" {
		return fmt.Sprintf("http %d (%s): %s", e.Status, e.Code, msg)
	}
	return fmt.Sprintf("http %d: %s", e.Status, msg)
}

// parseStatusError builds a statusError from a response body. E2B answers
// with {"code": <int>, "error_code": "...", "message": "..."}; Connect
// answers with {"code": "<string>", "message": "..."}. Anything else is kept
// as the raw text.
func parseStatusError(status int, body []byte) *statusError {
	se := &statusError{Status: status}
	var parsed struct {
		Code      json.RawMessage `json:"code"`
		ErrorCode string          `json:"error_code"`
		Message   string          `json:"message"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil && (parsed.Message != "" || parsed.ErrorCode != "" || len(parsed.Code) > 0) {
		se.Message = parsed.Message
		se.Code = parsed.ErrorCode
		if se.Code == "" {
			// A Connect error carries its code as a JSON string.
			var s string
			if json.Unmarshal(parsed.Code, &s) == nil {
				se.Code = s
			}
		}
		return se
	}
	se.Message = strings.TrimSpace(string(body))
	if len(se.Message) > 512 {
		se.Message = se.Message[:512]
	}
	return se
}

// capacityCodes are the E2B error_code values that mean the provider could
// not place the sandbox right now.
var capacityCodes = map[string]bool{
	"sandbox_capacity_unavailable": true,
	"sandbox_placement_timeout":    true,
	"sandbox_no_compatible_node":   true,
}

// apiKind classifies a control API failure.
func apiKind(se *statusError) provider.Kind {
	if capacityCodes[se.Code] {
		return provider.KindCapacity
	}
	switch se.Status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return provider.KindInvalid
	case http.StatusUnauthorized, http.StatusForbidden:
		return provider.KindAuth
	case http.StatusNotFound:
		return provider.KindNotFound
	case http.StatusTooManyRequests:
		if isQuotaMessage(se.Message) {
			return provider.KindCapacity
		}
		return provider.KindRateLimited
	case http.StatusNotImplemented:
		return provider.KindUnsupported
	}
	return provider.KindUnavailable
}

// isQuotaMessage reports whether a 429 is an account limit rather than
// request throttling. E2B answers 429 with "you have reached the maximum
// number of concurrent E2B sandboxes (N)" when the team's concurrency limit
// is hit.
func isQuotaMessage(msg string) bool {
	m := strings.ToLower(msg)
	if strings.Contains(m, "rate limit") {
		return false
	}
	for _, marker := range []string{"maximum number", "concurrent", "quota", "limit reached", "reached the limit", "exceeded the limit"} {
		if strings.Contains(m, marker) {
			return true
		}
	}
	return false
}

// withDefaultTimeout bounds ctx by d only when it has no deadline yet.
func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

// errf builds a driver error.
func errf(op string, kind provider.Kind, format string, args ...any) *provider.Error {
	return provider.Errorf(driverName, op, kind, format, args...)
}

// transportErr maps a failed HTTP round trip. Both a dead provider and an
// expired or cancelled context are "unavailable"; the cause stays reachable
// through errors.Is.
func transportErr(op string, err error) *provider.Error {
	return &provider.Error{Kind: provider.KindUnavailable, Provider: driverName, Op: op, Err: err}
}

// statusOf returns the HTTP status inside a driver error, or 0.
func statusOf(err error) int {
	var se *statusError
	if errors.As(err, &se) {
		return se.Status
	}
	return 0
}

// call performs one control API request. body, when non-nil, is sent as JSON;
// out, when non-nil, receives the decoded 2xx response. Every failure is a
// *provider.Error; a non-2xx answer wraps a *statusError.
func (d *Driver) call(ctx context.Context, op, method, path string, query url.Values, body, out any) (http.Header, error) {
	// The default bound only applies when the caller set none, so a caller
	// that allows longer (a large snapshot) is not cut short.
	ctx, cancel := withDefaultTimeout(ctx, apiTimeout)
	defer cancel()

	u := d.apiURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var reqBody io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, errf(op, provider.KindInvalid, "encode request: %w", err)
		}
		reqBody = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reqBody)
	if err != nil {
		return nil, errf(op, provider.KindInvalid, "build request: %w", err)
	}
	req.Header.Set("X-API-Key", d.apiKey)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := d.http.Do(req)
	if err != nil {
		return nil, transportErr(op, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIBody))
	if err != nil {
		return nil, transportErr(op, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		se := parseStatusError(resp.StatusCode, raw)
		return resp.Header, &provider.Error{Kind: apiKind(se), Provider: driverName, Op: op, Err: se}
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.Header, errf(op, provider.KindUnavailable, "decode response: %w", err)
		}
	}
	return resp.Header, nil
}

// sandboxPath is the control API path of one sandbox, with an optional
// trailing segment such as "/pause".
func sandboxPath(id, suffix string) string {
	return "/sandboxes/" + url.PathEscape(id) + suffix
}

// getDetail fetches one sandbox.
func (d *Driver) getDetail(ctx context.Context, op, id string) (apiSandboxDetail, error) {
	var detail apiSandboxDetail
	if _, err := d.call(ctx, op, http.MethodGet, sandboxPath(id, ""), nil, nil, &detail); err != nil {
		return apiSandboxDetail{}, err
	}
	if detail.SandboxID == "" {
		detail.SandboxID = id
	}
	return detail, nil
}

// listByKey returns the running and paused sandboxes carrying the given
// idempotency metadata value.
func (d *Driver) listByKey(ctx context.Context, op, keyValue string) ([]apiSandboxDetail, error) {
	var found []apiSandboxDetail
	token := ""
	for page := 0; page < maxListPages; page++ {
		q := url.Values{}
		// The filter is itself a query string. keyValue only holds
		// characters that need no escaping (see idempotencyValue), so the
		// layers of encoding E2B's SDKs apply are all the identity here.
		q.Set("metadata", metaIdempotencyKey+"="+keyValue)
		q.Set("state", "running,paused")
		q.Set("limit", fmt.Sprint(listPageLimit))
		if token != "" {
			q.Set("nextToken", token)
		}
		var items []apiSandboxDetail
		hdr, err := d.call(ctx, op, http.MethodGet, "/v2/sandboxes", q, nil, &items)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			// Do not trust the server-side filter alone.
			if it.Metadata[metaIdempotencyKey] == keyValue {
				found = append(found, it)
			}
		}
		token = hdr.Get("X-Next-Token")
		if token == "" {
			break
		}
	}
	return found, nil
}
