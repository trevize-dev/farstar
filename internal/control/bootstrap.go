package control

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/provider"
	"farstar.sh/farstar/internal/token"
)

// Where Farstar keeps its files inside a sandbox. The directory is under
// /tmp because that is the one place every image lets any user write to, and
// drivers do not all run as root. The paths are fixed because the
// environment that points at them is set when the provider sandbox is
// created, before anything can be written.
const (
	sandboxDir = "/tmp/.farstar"
	// agentPath is the agent binary.
	agentPath = sandboxDir + "/farstar-agent"
	// caPath is the grant CA certificate on its own, for clients that add
	// it to their built-in roots.
	caPath = sandboxDir + "/egress-ca.pem"
	// bundlePath is the image's system roots plus the grant CA, for clients
	// whose CA setting replaces their roots.
	bundlePath = sandboxDir + "/ca-bundle.pem"
)

// startAgentScript starts the agent, replacing one that is already running
// (after a restart of the sandbox the old process may or may not be alive;
// two agents would keep taking the relay tunnel from each other).
//
// The pid file can be stale: after a restart the recorded pid may belong to
// any process, including this very shell. So the old pid is only killed when
// it is another process that really runs the agent binary. After the binary
// was replaced, the kernel reports the old one as "(deleted)".
const startAgentScript = `d=` + sandboxDir + `
old=$(cat "$d/agent.pid" 2>/dev/null)
if [ -n "$old" ] && [ "$old" != "$$" ]; then
  case "$(readlink "/proc/$old/exe" 2>/dev/null)" in
    "$d/farstar-agent"|"$d/farstar-agent (deleted)") kill "$old" 2>/dev/null || true ;;
  esac
fi
echo $$ > "$d/agent.pid"
exec "$d/farstar-agent" >>"$d/agent.log" 2>&1`

// buildBundleScript writes bundlePath: the first system CA bundle the image
// has, followed by the grant CA. An image without any roots gets a bundle
// with only the grant CA.
const buildBundleScript = `d=` + sandboxDir + `
: > "$d/ca-bundle.pem.tmp" || exit 1
for f in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem /etc/ssl/ca-bundle.pem /etc/ssl/cert.pem; do
  if [ -s "$f" ]; then cat "$f" > "$d/ca-bundle.pem.tmp" || exit 1; break; fi
done
echo >> "$d/ca-bundle.pem.tmp"
cat "$d/egress-ca.pem" >> "$d/ca-bundle.pem.tmp" || exit 1
mv "$d/ca-bundle.pem.tmp" "$d/ca-bundle.pem"`

// bootstrapInput describes one agent installation.
type bootstrapInput struct {
	tenant            string
	sandboxID         string
	providerSandboxID string
	// tokenExpiry bounds the agent token.
	tokenExpiry time.Time
	// caCert is the grant CA certificate to install, or empty.
	caCert string
}

// agentTokenExpiry is when an agent token issued now for the sandbox expires:
// agentTokenTTL from now, but never after the sandbox itself. The reconciler
// replaces the token well before that (see renewTokens and docs/tokens.md).
func (s *Server) agentTokenExpiry(sb *sandboxRow) time.Time {
	exp := time.Now().Add(s.tune.agentTokenTTL)
	if sb.ExpiresAt != nil && sb.ExpiresAt.Before(exp) {
		return *sb.ExpiresAt
	}
	return exp
}

// grantExpiry is when the egress token and the grant CA of a sandbox expire:
// with the sandbox, or after grantTTL when the sandbox has no expiry.
//
// The egress token sits in the sandbox's environment, which cannot be changed
// for processes that are already running, so it is issued once for the whole
// life of the sandbox. What ends its usefulness is the grant: the proxy
// resolves the grant for every request and gets none as soon as the sandbox
// is stopped, failed or deleted.
func (s *Server) grantExpiry(sb *sandboxRow) time.Time {
	if sb.ExpiresAt != nil {
		return *sb.ExpiresAt
	}
	return time.Now().Add(s.tune.grantTTL)
}

// signToken signs a sandbox token.
func (s *Server) signToken(tenant, sandboxID string, expires time.Time, scopes ...string) (string, error) {
	return token.Sign(s.cfg.SigningKey, token.Claims{Sandbox: sandboxID, Tenant: tenant, Scopes: scopes, Expires: expires.Unix()})
}

// agentArch maps `uname -m` output to the GOARCH of an agent binary.
func agentArch(uname string) (string, error) {
	switch m := strings.TrimSpace(uname); m {
	case "x86_64", "amd64":
		return "amd64", nil
	case "aarch64", "arm64":
		return "arm64", nil
	default:
		return "", fmt.Errorf("no agent binary for sandbox architecture %q", m)
	}
}

// mustSucceed turns a non-zero exit into an error that carries stderr.
func mustSucceed(what string, res provider.ExecResult, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%s: exit code %d: %s", what, res.ExitCode, strings.TrimSpace(string(res.Stderr)))
	}
	return nil
}

// probeScript reports, in one round trip, everything bootstrap needs to know
// about a sandbox: its architecture, whether it can decompress and checksum,
// and the checksum of an agent binary that is already there.
const probeScript = `# farstar:probe
d=` + sandboxDir + `
echo "arch=$(uname -m)"
if command -v gzip >/dev/null 2>&1; then echo gzip=1; fi
if command -v sha256sum >/dev/null 2>&1; then
  echo sha256sum=1
  if [ -f "$d/farstar-agent" ]; then echo "sha=$(sha256sum "$d/farstar-agent" | cut -d' ' -f1)"; fi
fi
exit 0`

// installScript puts an uploaded agent in place. The upload goes to a staging
// name, "farstar-agent.gz" or "farstar-agent.new", and is moved over the
// final name, so replacing the binary of a running agent never fails with
// "text file busy". It prints the checksum of what it installed when the
// sandbox can compute one.
const installScript = `# farstar:install
d=` + sandboxDir + `
if [ -f "$d/farstar-agent.gz" ]; then
  gzip -dc "$d/farstar-agent.gz" > "$d/farstar-agent.new" || exit 1
  rm -f "$d/farstar-agent.gz"
fi
chmod 755 "$d/farstar-agent.new" || exit 1
mv "$d/farstar-agent.new" "$d/farstar-agent" || exit 1
if command -v sha256sum >/dev/null 2>&1; then echo "sha=$(sha256sum "$d/farstar-agent" | cut -d' ' -f1)"; fi`

// sandboxProbe is the parsed output of probeScript.
type sandboxProbe struct {
	arch      string
	gzip      bool
	sha256sum bool
	// agentSHA is the checksum of the agent already in the sandbox, or "".
	agentSHA string
}

// parseKeyValues reads the "key=value" lines the bootstrap scripts print.
func parseKeyValues(out []byte) map[string]string {
	kv := map[string]string{}
	for line := range strings.Lines(string(out)) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			kv[k] = v
		}
	}
	return kv
}

// agentBinary is the agent for one architecture as found in AgentDir.
type agentBinary struct {
	// plain and gz are the paths of the uncompressed and the gzip-compressed
	// file; either may be empty, not both.
	plain string
	gz    string
	// sha256 is the hex checksum of the uncompressed binary.
	sha256 string
	// stamp identifies the files the checksum was computed from.
	stamp string
}

// agentCache remembers the checksum of each agent binary so it is not
// recomputed for every sandbox. It is only a cache.
type agentCache struct {
	mu     sync.Mutex
	byArch map[string]agentBinary
}

func fileStamp(path string) string {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return ""
	}
	return fmt.Sprintf("%s:%d:%d", path, fi.Size(), fi.ModTime().UnixNano())
}

// agentFor finds the agent binary for an architecture in AgentDir:
// "farstar-agent-linux-<arch>" and, optionally, the same name with ".gz".
func (s *Server) agentFor(arch string) (agentBinary, error) {
	base := filepath.Join(s.cfg.AgentDir, "farstar-agent-linux-"+arch)
	var bin agentBinary
	plainStamp, gzStamp := fileStamp(base), fileStamp(base+".gz")
	if plainStamp != "" {
		bin.plain = base
	}
	if gzStamp != "" {
		bin.gz = base + ".gz"
	}
	if bin.plain == "" && bin.gz == "" {
		return bin, fmt.Errorf("no agent binary for linux/%s in %s", arch, s.cfg.AgentDir)
	}
	bin.stamp = plainStamp + "|" + gzStamp

	s.agents.mu.Lock()
	defer s.agents.mu.Unlock()
	if cached, ok := s.agents.byArch[arch]; ok && cached.stamp == bin.stamp {
		return cached, nil
	}
	// The checksum is always that of the uncompressed binary: it is what
	// ends up in the sandbox whichever file is uploaded.
	sum := sha256.New()
	var src io.Reader
	if bin.plain != "" {
		f, err := os.Open(bin.plain)
		if err != nil {
			return bin, err
		}
		defer f.Close()
		src = f
	} else {
		f, err := os.Open(bin.gz)
		if err != nil {
			return bin, err
		}
		defer f.Close()
		zr, err := gzip.NewReader(f)
		if err != nil {
			return bin, fmt.Errorf("%s: %w", bin.gz, err)
		}
		src = zr
	}
	if _, err := io.Copy(sum, src); err != nil {
		return bin, err
	}
	bin.sha256 = hex.EncodeToString(sum.Sum(nil))
	if s.agents.byArch == nil {
		s.agents.byArch = map[string]agentBinary{}
	}
	s.agents.byArch[arch] = bin
	return bin, nil
}

// installAgent makes sure the right agent binary is at agentPath.
//
// When the sandbox already has it (same SHA-256), nothing is uploaded: that
// is the case after restoring a snapshot that contains the agent, on an image
// that ships it, and on a restart. Otherwise the gzip-compressed binary is
// uploaded when AgentDir has one and the sandbox has gzip, the plain binary
// if not, and the result is verified against the expected checksum when the
// sandbox has sha256sum.
func (s *Server) installAgent(ctx context.Context, c *connHandle, providerSandboxID string) error {
	res, err := c.exec(ctx, providerSandboxID, []string{"sh", "-c", probeScript}, provider.ExecOptions{})
	if err := mustSucceed("probe sandbox", res, err); err != nil {
		return err
	}
	kv := parseKeyValues(res.Stdout)
	probe := sandboxProbe{arch: kv["arch"], gzip: kv["gzip"] == "1", sha256sum: kv["sha256sum"] == "1", agentSHA: kv["sha"]}
	arch, err := agentArch(probe.arch)
	if err != nil {
		return err
	}
	bin, err := s.agentFor(arch)
	if err != nil {
		return err
	}
	if probe.agentSHA != "" && probe.agentSHA == bin.sha256 {
		s.stats.agentReuses.Add(1)
		return nil
	}

	src, staged := bin.gz, agentPath+".gz"
	if src == "" || !probe.gzip {
		if bin.plain == "" {
			return fmt.Errorf("the sandbox has no gzip and %s holds only a compressed agent for linux/%s", s.cfg.AgentDir, arch)
		}
		src, staged = bin.plain, agentPath+".new"
	}
	err = c.writeFile(ctx, providerSandboxID, staged, func() (io.ReadCloser, error) { return os.Open(src) }, 0o755)
	if err != nil {
		return fmt.Errorf("upload agent: %w", err)
	}
	s.stats.agentUploads.Add(1)
	res, err = c.exec(ctx, providerSandboxID, []string{"sh", "-c", installScript}, provider.ExecOptions{})
	if err := mustSucceed("install agent", res, err); err != nil {
		return err
	}
	if got := parseKeyValues(res.Stdout)["sha"]; got != "" && got != bin.sha256 {
		return fmt.Errorf("the installed agent has SHA-256 %s, expected %s: the upload was corrupted", got, bin.sha256)
	}
	return nil
}

// bootstrap installs and starts the agent in a provider sandbox and waits
// until the relay reports it connected. It only uses the driver's Exec and
// WriteFile, each under its own deadline, and can be run again at any time:
// it replaces a running agent.
func (s *Server) bootstrap(ctx context.Context, c *connHandle, in bootstrapInput) error {
	if err := s.installAgent(ctx, c, in.providerSandboxID); err != nil {
		return err
	}
	if in.caCert != "" {
		err := c.writeFile(ctx, in.providerSandboxID, caPath, func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(in.caCert)), nil
		}, 0o644)
		if err != nil {
			return fmt.Errorf("install egress CA: %w", err)
		}
		res, err := c.exec(ctx, in.providerSandboxID, []string{"sh", "-c", buildBundleScript}, provider.ExecOptions{})
		if err := mustSucceed("build CA bundle", res, err); err != nil {
			return err
		}
	}

	agentToken, err := s.signToken(in.tenant, in.sandboxID, in.tokenExpiry, token.ScopeAgent)
	if err != nil {
		return err
	}
	_, err = c.exec(ctx, in.providerSandboxID, []string{"sh", "-c", startAgentScript}, provider.ExecOptions{
		Detach: true,
		Env:    map[string]string{"FARSTAR_RELAY_URL": s.relayURL.String(), "FARSTAR_TOKEN": agentToken},
	})
	if err != nil {
		return fmt.Errorf("start agent: %w", err)
	}
	return s.waitAgent(ctx, in.tenant, in.sandboxID)
}

// relayClient returns a client that may only ask the relay for the sandbox's
// status: its token carries no scope.
func (s *Server) relayClient(tenant, sandboxID string, ttl time.Duration) (*agentapi.Client, error) {
	tok, err := s.signToken(tenant, sandboxID, time.Now().Add(ttl))
	if err != nil {
		return nil, err
	}
	return &agentapi.Client{RelayURL: s.relayURL.String(), Sandbox: sandboxID, Token: tok, HTTP: s.httpc}, nil
}

// waitAgent polls the relay until the sandbox's agent is connected.
func (s *Server) waitAgent(ctx context.Context, tenant, sandboxID string) error {
	rc, err := s.relayClient(tenant, sandboxID, s.tune.agentWait+time.Minute)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, s.tune.agentWait)
	defer cancel()
	t := time.NewTicker(s.tune.agentPoll)
	defer t.Stop()
	var lastErr error
	for {
		st, err := rc.Status(ctx)
		if err == nil && st.Connected {
			return nil
		}
		if err != nil && ctx.Err() == nil {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("agent did not connect to the relay within %s (relay status: %v)", s.tune.agentWait, lastErr)
			}
			return fmt.Errorf("agent did not connect to the relay within %s", s.tune.agentWait)
		case <-t.C:
		}
	}
}

// agentConnected asks the relay once. The error is non-nil when the relay
// could not be asked, which says nothing about the agent.
func (s *Server) agentConnected(ctx context.Context, tenant, sandboxID string) (bool, error) {
	rc, err := s.relayClient(tenant, sandboxID, time.Minute)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st, err := rc.Status(ctx)
	return st.Connected, err
}

// bootstrapKind classifies a bootstrap failure for the placement attempt.
func bootstrapKind(err error) string {
	var pe *provider.Error
	if errors.As(err, &pe) {
		return string(pe.Kind)
	}
	return kindBootstrap
}
