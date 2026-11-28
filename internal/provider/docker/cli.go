package docker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"time"

	"farstar.sh/farstar/internal/provider"
)

// maxOutput caps how much of each output stream of one docker call is kept.
// Bootstrap commands print little; the cap only stops a runaway command from
// exhausting memory. Output beyond it is dropped.
const maxOutput = 8 << 20

// result is the outcome of a docker CLI call that ran to completion.
type result struct {
	stdout []byte
	stderr []byte
	exit   int
}

// capBuffer keeps the first max bytes written to it and discards the rest.
type capBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *capBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := b.max - b.buf.Len(); room > 0 {
		if len(p) > room {
			p = p[:room]
		}
		b.buf.Write(p)
	}
	return n, nil
}

// docker runs the docker CLI. A non-zero exit is not an error: it is reported
// in result.exit so callers can tell a failing docker call from a command
// that exited non-zero inside the container. The error is non-nil only when
// the CLI could not be run to completion (missing binary, ctx done, killed).
func (d *Driver) docker(ctx context.Context, stdin io.Reader, args ...string) (result, error) {
	cmd := exec.CommandContext(ctx, d.bin, args...)
	cmd.Env = d.env
	cmd.Stdin = stdin
	stdout := &capBuffer{max: maxOutput}
	stderr := &capBuffer{max: maxOutput}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// Do not wait forever on output pipes held open by a child of the CLI
	// after the CLI itself was killed.
	cmd.WaitDelay = 5 * time.Second

	err := cmd.Run()
	res := result{stdout: stdout.buf.Bytes(), stderr: stderr.buf.Bytes()}
	if err == nil {
		// The CLI finished even if ctx ran out just after: report what it did,
		// or a container it created would be lost.
		return res, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return res, ctxErr
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
		res.exit = exitErr.ExitCode()
		return res, nil
	}
	return res, err
}

// runErr maps an error from docker (the CLI did not complete) to a driver
// error. These are always KindUnavailable: the binary is missing, or the call
// ran out of time or was cancelled.
func runErr(op string, err error) *provider.Error {
	if errors.Is(err, exec.ErrNotFound) {
		return provider.Errorf(Name, op, provider.KindUnavailable, "docker CLI not found: %w", err)
	}
	return provider.Errorf(Name, op, provider.KindUnavailable, "docker CLI did not complete: %w", err)
}

// cliErr maps a docker call that exited non-zero to a driver error, using the
// CLI's stderr to pick the kind.
func cliErr(op string, res result) *provider.Error {
	msg := strings.TrimSpace(string(res.stderr))
	if msg == "" {
		msg = strings.TrimSpace(string(res.stdout))
	}
	return provider.Errorf(Name, op, classify(msg), "docker exited %d: %s", res.exit, msg)
}

var (
	unavailableMarks = []string{
		"cannot connect to the docker daemon",
		"failed to connect to the docker api",
		"error during connect",
		"is the docker daemon running",
		"docker daemon is not running",
		"connection refused",
	}
	notFoundMarks = []string{
		"no such container",
		"no such object",
		"no such image",
	}
	invalidMarks = []string{
		// Image cannot be pulled or parsed.
		"pull access denied",
		"repository does not exist",
		"manifest unknown",
		"no matching manifest",
		"invalid reference format",
		// Bad options.
		"minimum memory limit",
		"invalid argument",
		// Wrong state for the operation.
		"is not running",
		"is paused",
		"conflict",
	}
)

// classify picks the error kind for a docker CLI error message. Anything it
// does not recognise is KindUnavailable, the kind the control plane retries.
func classify(msg string) provider.Kind {
	l := strings.ToLower(msg)
	contains := func(marks []string) bool {
		for _, m := range marks {
			if strings.Contains(l, m) {
				return true
			}
		}
		return false
	}
	switch {
	case contains(unavailableMarks):
		return provider.KindUnavailable
	case strings.Contains(l, "toomanyrequests"):
		return provider.KindRateLimited
	// Checked before not-found: a failed pull also says "unable to find image".
	case contains(invalidMarks):
		return provider.KindInvalid
	case contains(notFoundMarks):
		return provider.KindNotFound
	case strings.Contains(l, "network ") && strings.Contains(l, " not found"):
		return provider.KindInvalid
	}
	return provider.KindUnavailable
}

// daemonPrefixes start the messages the docker CLI itself prints when it
// cannot run an exec at all.
var daemonPrefixes = []string{
	"error response from daemon:",
	"cannot connect to the docker daemon",
	"failed to connect to the docker api",
	"error during connect",
}

// isDaemonError reports whether a failed docker exec was rejected by docker
// itself, as opposed to the command running and exiting non-zero. docker exec
// uses the same exit status for both, so the CLI's own error prefixes are the
// only signal. Only the start of stderr counts: a command in the container
// that prints "connection refused" (curl, nc, a database client) is an
// ordinary failed command.
func isDaemonError(stderr []byte) bool {
	l := strings.ToLower(strings.TrimSpace(string(stderr)))
	for _, p := range daemonPrefixes {
		if strings.HasPrefix(l, p) {
			return true
		}
	}
	return false
}
