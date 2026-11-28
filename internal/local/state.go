// Package local runs a complete Farstar server on this machine with no setup:
// "farstar local start" generates keys, fetches and runs an embedded
// Postgres, finds or builds the agent binaries, and starts the control plane,
// relay and egress proxy as one background process. See docs/local.md.
package local

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"farstar.sh/farstar/internal/datadir"
	"farstar.sh/farstar/internal/token"
)

// Layout is where local mode keeps its files.
type Layout struct {
	Root string
}

// DefaultLayout uses the Farstar state directory (see internal/datadir).
func DefaultLayout() (Layout, error) {
	dir, err := datadir.Dir()
	if err != nil {
		return Layout{}, err
	}
	return Layout{Root: dir}, nil
}

func (l Layout) StatePath() string   { return filepath.Join(l.Root, "state.json") }
func (l Layout) PostgresDir() string { return filepath.Join(l.Root, "postgres") }
func (l Layout) LogDir() string      { return filepath.Join(l.Root, "logs") }
func (l Layout) ServerLog() string   { return filepath.Join(l.LogDir(), "server.log") }
func (l Layout) PostgresLog() string { return filepath.Join(l.LogDir(), "postgres.log") }
func (l Layout) PidPath() string     { return filepath.Join(l.Root, "server.pid") }
func (l Layout) ReadyPath() string   { return filepath.Join(l.Root, "server.ready") }
func (l Layout) LockPath() string    { return filepath.Join(l.Root, "server.lock") }
func (l Layout) AgentDir() string    { return filepath.Join(l.Root, "agents") }
func (l Layout) SandboxDir() string  { return filepath.Join(l.Root, "sandboxes") }
func (l Layout) InfoPath() string    { return filepath.Join(l.Root, "server.json") }

// Info is server.json: the addresses the running server chose. It holds no
// secrets.
type Info struct {
	APIURL    string `json:"api_url"`
	RelayURL  string `json:"relay_url"`
	EgressURL string `json:"egress_url"`
}

// LoadInfo reads server.json, written on every start.
func LoadInfo(l Layout) (Info, error) {
	var in Info
	raw, err := os.ReadFile(l.InfoPath())
	if err != nil {
		return in, err
	}
	return in, json.Unmarshal(raw, &in)
}

// State is state.json: the generated keys and ports. It is written once,
// with mode 0600, and holds secrets: the signing and encryption keys, the
// bootstrap API key and the database password.
type State struct {
	SigningKey       string    `json:"signing_key"`
	EncryptionKey    string    `json:"encryption_key"`
	APIKey           string    `json:"api_key"`
	PostgresPassword string    `json:"postgres_password"`
	ControlPort      int       `json:"control_port"`
	RelayPort        int       `json:"relay_port"`
	EgressPort       int       `json:"egress_port"`
	PostgresPort     int       `json:"postgres_port"`
	CreatedAt        time.Time `json:"created_at"`
	// DockerConnectionAdded records that the "local" Docker connection was
	// added once, so a connection the user removed is not added again.
	DockerConnectionAdded bool `json:"docker_connection_added,omitempty"`
}

// APIURL is the control plane on loopback.
func (s State) APIURL() string { return "http://127.0.0.1:" + strconv.Itoa(s.ControlPort) }

// Default ports. They are only defaults: a port that is taken at first start
// is replaced by a free one, and the choice is kept in state.json.
const (
	defaultControlPort  = 47080
	defaultRelayPort    = 47081
	defaultEgressPort   = 47082
	defaultPostgresPort = 47083
)

// LoadState reads state.json. It fails with fs.ErrNotExist before the first
// start.
func LoadState(l Layout) (State, error) {
	var st State
	raw, err := os.ReadFile(l.StatePath())
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return st, fmt.Errorf("%s: %w", l.StatePath(), err)
	}
	if st.SigningKey == "" || st.APIKey == "" || st.ControlPort == 0 {
		return st, fmt.Errorf("%s is incomplete; remove it to start over", l.StatePath())
	}
	return st, nil
}

// SaveState writes state.json atomically with mode 0600.
func SaveState(l Layout, st State) error {
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(l.Root, ".state-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := errors.Join(tmp.Chmod(0o600), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), l.StatePath())
}

// EnsureState loads state.json, creating the state directory and fresh keys
// on first use. created reports whether it was made now.
func EnsureState(l Layout) (st State, created bool, err error) {
	if err := os.MkdirAll(l.Root, 0o700); err != nil {
		return st, false, err
	}
	// The directory holds keys: keep it private even if it existed.
	if err := os.Chmod(l.Root, 0o700); err != nil {
		return st, false, err
	}
	unlock, err := lockFile(filepath.Join(l.Root, "state.lock"), true)
	if err != nil {
		return st, false, err
	}
	defer unlock()
	st, err = LoadState(l)
	if err == nil {
		return st, false, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return st, false, err
	}
	st, err = newState()
	if err != nil {
		return st, false, err
	}
	if err := SaveState(l, st); err != nil {
		return st, false, err
	}
	return st, true, nil
}

func newState() (State, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return State{}, err
	}
	enc := make([]byte, 32)
	if _, err := rand.Read(enc); err != nil {
		return State{}, err
	}
	st := State{
		SigningKey:       token.EncodeKey(priv.Seed()),
		EncryptionKey:    token.EncodeKey(enc),
		APIKey:           "fsk_" + randomText(32),
		PostgresPassword: randomText(32),
		CreatedAt:        time.Now().UTC(),
	}
	used := map[int]bool{}
	for _, p := range []struct {
		dst *int
		def int
	}{
		{&st.ControlPort, defaultControlPort},
		{&st.RelayPort, defaultRelayPort},
		{&st.EgressPort, defaultEgressPort},
		{&st.PostgresPort, defaultPostgresPort},
	} {
		port, err := pickPort(p.def, used)
		if err != nil {
			return State{}, err
		}
		*p.dst = port
		used[port] = true
	}
	return st, nil
}

// pickPort returns def when it is free on loopback, else a free port.
func pickPort(def int, used map[int]bool) (int, error) {
	if !used[def] && portFree(def) {
		return def, nil
	}
	for range 20 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		port := ln.Addr().(*net.TCPAddr).Port
		ln.Close()
		if !used[port] {
			return port, nil
		}
	}
	return 0, errors.New("no free port on 127.0.0.1")
}

func portFree(port int) bool {
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

func randomText(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return strings.ToLower(b32.EncodeToString(b))[:n]
}
