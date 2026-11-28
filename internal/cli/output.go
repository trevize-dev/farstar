package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/term"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"farstar.sh/farstar/internal/agentapi"
)

// protoJSON renders API messages with the field names of the .proto file and
// with every field present, so the shape does not depend on the values.
var protoJSON = protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}

// printJSON writes v to stdout as indented JSON followed by a newline.
// Control-plane messages keep their proto field names.
func (a *app) printJSON(v any) error {
	return writeJSON(a.stdout, v)
}

func writeJSON(w io.Writer, v any) error {
	var raw []byte
	var err error
	if m, ok := v.(proto.Message); ok {
		raw, err = protoJSON.Marshal(m)
	} else {
		raw, err = json.Marshal(v)
	}
	if err != nil {
		return err
	}
	// protojson deliberately varies its whitespace; re-indenting makes the
	// output byte-stable.
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return err
	}
	buf.WriteByte('\n')
	_, err = w.Write(buf.Bytes())
	return err
}

// table writes aligned columns to stdout.
func (a *app) table(header []string, rows [][]string) {
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, strings.Join(header, "\t"))
	for _, r := range rows {
		fmt.Fprintln(tw, strings.Join(r, "\t"))
	}
	_ = tw.Flush()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func fmtTime(ts *timestamppb.Timestamp) string {
	if ts == nil || (ts.GetSeconds() == 0 && ts.GetNanos() == 0) {
		return "-"
	}
	return ts.AsTime().UTC().Format("2006-01-02 15:04Z")
}

func fmtDuration(d *durationpb.Duration) string {
	if d == nil {
		return "-"
	}
	return d.AsDuration().Round(time.Millisecond).String()
}

// enumLabel turns SANDBOX_STATE_RUNNING into "running".
func enumLabel(name, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(name, prefix))
}

// jsonError is the object written to stderr when a command fails under
// --json.
type jsonError struct {
	Error jsonErrorBody `json:"error"`
}

type jsonErrorBody struct {
	// Code is stable: "usage", a ConnectRPC code such as "not_found" or
	// "unauthenticated", or "error".
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

func (a *app) printError(e *cliError) {
	if a.json || a.jsonHint {
		_ = writeJSON(a.stderr, jsonError{Error: jsonErrorBody{Code: e.code, Message: e.msg, Hint: e.hint}})
		return
	}
	fmt.Fprintf(a.stderr, "farstar: %s\n", e.msg)
	if e.hint != "" {
		fmt.Fprintf(a.stderr, "hint: %s\n", e.hint)
	}
}

// classify gives any error a stable code, a message and an exit code.
func classify(err error) *cliError {
	var ce *cliError
	if errors.As(err, &ce) {
		cp := *ce
		return &cp
	}
	var conErr *connect.Error
	if errors.As(err, &conErr) {
		out := &cliError{code: conErr.Code().String(), msg: conErr.Message(), exit: exitError}
		if out.msg == "" {
			out.msg = conErr.Error()
		}
		switch conErr.Code() {
		case connect.CodeUnauthenticated:
			out.hint = "check the API key: run 'farstar login' or set FARSTAR_API_KEY"
		case connect.CodeUnavailable:
			out.msg = "cannot reach the control plane: " + out.msg
			out.hint = "check the API URL: run 'farstar whoami' to see which one is in use"
		}
		return out
	}
	var se *agentapi.StatusError
	if errors.As(err, &se) {
		out := &cliError{code: "relay_error", msg: se.Message, exit: exitError}
		switch se.Code {
		case http.StatusBadRequest:
			out.code = "invalid_argument"
		case http.StatusUnauthorized:
			out.code = "unauthenticated"
		case http.StatusForbidden:
			out.code = "permission_denied"
		case http.StatusNotFound:
			out.code = "not_found"
		case http.StatusBadGateway, http.StatusServiceUnavailable:
			out.code = "unavailable"
		}
		if out.msg == "" {
			out.msg = fmt.Sprintf("relay returned %d %s", se.Code, http.StatusText(se.Code))
		}
		return out
	}
	if errors.Is(err, context.Canceled) {
		return &cliError{code: "interrupted", msg: "interrupted", exit: exitInterrupted}
	}
	return &cliError{code: "error", msg: strings.TrimPrefix(err.Error(), "farstar: "), exit: exitError}
}

// ---------------------------------------------------------------------------
// Terminal and stdin helpers
// ---------------------------------------------------------------------------

// fileDescriptor returns the descriptor behind a stream, if it has one.
func fileDescriptor(v any) (int, bool) {
	f, ok := v.(*os.File)
	if !ok || f == nil {
		return 0, false
	}
	return int(f.Fd()), true
}

// isTerminal reports whether a stream is an interactive terminal. Anything
// that is not an *os.File (a pipe in tests, a buffer) is not.
func isTerminal(v any) bool {
	fd, ok := fileDescriptor(v)
	return ok && term.IsTerminal(fd)
}

// readAllStdin reads stdin to the end, refusing more than limit bytes.
func (a *app) readAllStdin(limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(a.stdin, limit+1))
	if err != nil {
		return nil, fmt.Errorf("reading stdin: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, failf("invalid_argument", "stdin is larger than %d MiB", limit>>20)
	}
	return data, nil
}

// promptSecret asks for a value on the terminal without echoing it. It is
// only called when stdin is a terminal.
func (a *app) promptSecret(label string) (string, error) {
	fd, ok := fileDescriptor(a.stdin)
	if !ok {
		return "", errors.New("stdin is not a terminal")
	}
	fmt.Fprintf(a.stderr, "%s: ", label)
	raw, err := term.ReadPassword(fd)
	fmt.Fprintln(a.stderr)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// trimNewline removes one trailing line ending, as left by editors and echo.
func trimNewline(s string) string {
	s = strings.TrimSuffix(s, "\n")
	return strings.TrimSuffix(s, "\r")
}
