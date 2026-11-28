package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
	"farstar.sh/farstar/gen/farstar/v1/farstarv1connect"
)

// ServeOptions configures Serve. Only Run is required.
type ServeOptions struct {
	Layout Layout
	// Run runs the Farstar server with these FARSTAR_* settings until ctx
	// is done. The farstar binary passes its own "farstar server".
	Run func(ctx context.Context, env map[string]string) error
	// NewPostgres builds the database launcher; nil is the embedded one.
	NewPostgres func(PostgresConfig) Postgres
	// Docker is consulted for the Docker connection and the relay address;
	// nil runs DetectDocker.
	Docker func(ctx context.Context) Docker
	// Agents finds the agent binaries; nil runs FindAgents for this process.
	Agents func(ctx context.Context) (dir, how string, err error)
	// GOOS defaults to runtime.GOOS.
	GOOS string
	Log  *slog.Logger
}

// EnvDetached is set by Start for the background server it spawns.
const EnvDetached = "FARSTAR_LOCAL_DETACHED"

// Serve runs local mode in the foreground until ctx is done: it is what
// "farstar local serve" runs, under "farstar local start" or a systemd unit.
func Serve(ctx context.Context, o ServeOptions) error {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.GOOS == "" {
		o.GOOS = runtime.GOOS
	}
	l := o.Layout
	st, created, err := EnsureState(l)
	if err != nil {
		return err
	}
	unlock, err := lockFile(l.LockPath(), false)
	if errors.Is(err, errLocked) {
		return fmt.Errorf("a local server is already running for %s (pid %d)", l.Root, readPid(l.PidPath()))
	}
	if err != nil {
		return err
	}
	defer unlock()
	_ = os.Remove(l.ReadyPath())
	if err := writeFile0600(l.PidPath(), strconv.Itoa(os.Getpid())+"\n"); err != nil {
		return err
	}
	defer os.Remove(l.PidPath())
	defer os.Remove(l.ReadyPath())
	if created {
		o.Log.Info("generated keys and a bootstrap API key", "state", l.StatePath())
	}

	agents := o.Agents
	if agents == nil {
		agents = func(ctx context.Context) (string, string, error) {
			exe, _ := os.Executable()
			cwd, _ := os.Getwd()
			return FindAgents(ctx, AgentLookup{Env: os.Getenv("FARSTAR_AGENT_DIR"), Executable: exe, Cwd: cwd, StateDir: l.AgentDir()})
		}
	}
	agentDir, how, err := agents(ctx)
	if err != nil {
		return err
	}
	o.Log.Info("agent binaries", "dir", agentDir, "source", how)

	detect := o.Docker
	if detect == nil {
		detect = DetectDocker
	}
	docker := detect(ctx)
	if docker.Available {
		o.Log.Info("docker is available", "bridge", docker.BridgeGateway)
	} else {
		o.Log.Info("docker is not available, no docker connection is added", "reason", docker.Reason)
	}
	plan := planNetwork(o.GOOS, st, docker)
	if plan.rewriteHost != "" {
		installRewrite(plan.rewriteHost)
	}

	newPG := o.NewPostgres
	if newPG == nil {
		newPG = NewEmbeddedPostgres
	}
	pg := newPG(PostgresConfig{
		Dir:      l.PostgresDir(),
		LogPath:  l.PostgresLog(),
		Port:     st.PostgresPort,
		Password: st.PostgresPassword,
		Mirror:   os.Getenv("FARSTAR_POSTGRES_MIRROR"),
	})
	pgStart := time.Now()
	dbURL, err := pg.Start(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err := pg.Stop(); err != nil {
			o.Log.Warn("stopping Postgres failed", "error", err)
		}
	}()
	o.Log.Info("postgres is ready", "took", time.Since(pgStart).Round(time.Millisecond).String())

	env := map[string]string{
		"FARSTAR_MODES":             "control,relay,egress",
		"FARSTAR_CONTROL_ADDR":      strings.Join(plan.controlListen, ","),
		"FARSTAR_RELAY_ADDR":        strings.Join(plan.relayListen, ","),
		"FARSTAR_EGRESS_ADDR":       strings.Join(plan.egressListen, ","),
		"FARSTAR_RELAY_PUBLIC_URL":  plan.relayPublic,
		"FARSTAR_EGRESS_PUBLIC_URL": plan.egressPublic,
		"FARSTAR_DATABASE_URL":      dbURL,
		"FARSTAR_SIGNING_KEY":       st.SigningKey,
		"FARSTAR_ENCRYPTION_KEY":    st.EncryptionKey,
		"FARSTAR_BOOTSTRAP_API_KEY": st.APIKey,
		"FARSTAR_AGENT_DIR":         agentDir,
		// One user, their own machine: the machine-local providers are the point.
		"FARSTAR_MACHINE_PROVIDERS": "docker,host",
	}

	info, _ := json.Marshal(Info{APIURL: st.APIURL(), RelayURL: plan.relayPublic, EgressURL: plan.egressPublic})
	if err := writeFile0600(l.InfoPath(), string(info)+"\n"); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- o.Run(ctx, env) }()

	if err := waitHealthy(ctx, st.APIURL()+"/healthz", errc); err != nil {
		cancel()
		return err
	}
	if docker.Available {
		if err := ensureDockerConnection(ctx, l, &st); err != nil {
			o.Log.Warn("could not add the local docker connection", "error", err)
		}
	}
	if err := writeFile0600(l.ReadyPath(), strconv.Itoa(os.Getpid())+"\n"); err != nil {
		cancel()
		<-errc
		return err
	}
	o.Log.Info("local server is ready", "api", st.APIURL(), "relay", plan.relayPublic, "state", l.Root)
	err = <-errc
	if errors.Is(err, context.Canceled) {
		err = nil
	}
	return err
}

// waitHealthy polls url until it answers 200, the server fails, or ctx ends.
func waitHealthy(ctx context.Context, url string, errc <-chan error) error {
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case err := <-errc:
			if err == nil {
				err = errors.New("the server exited")
			}
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the server did not become healthy at %s within 2 minutes", url)
		}
	}
}

// LocalDockerConnection is the name of the connection added automatically.
const LocalDockerConnection = "local"

func ensureDockerConnection(ctx context.Context, l Layout, st *State) error {
	if st.DockerConnectionAdded {
		return nil
	}
	c := NewConnectionClient(st.APIURL(), st.APIKey)
	list, err := c.ListConnections(ctx, connect.NewRequest(&farstarv1.ListConnectionsRequest{}))
	if err != nil {
		return err
	}
	for _, conn := range list.Msg.GetConnections() {
		if conn.GetName() == LocalDockerConnection {
			return markDockerAdded(l, st)
		}
	}
	if _, err := c.CreateConnection(ctx, connect.NewRequest(&farstarv1.CreateConnectionRequest{
		Name: LocalDockerConnection, Provider: "docker",
	})); err != nil {
		return err
	}
	return markDockerAdded(l, st)
}

func markDockerAdded(l Layout, st *State) error {
	st.DockerConnectionAdded = true
	return SaveState(l, *st)
}

// NewConnectionClient returns a ConnectionService client with an API key.
func NewConnectionClient(apiURL, apiKey string) farstarv1connect.ConnectionServiceClient {
	auth := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("Authorization", "Bearer "+apiKey)
			return next(ctx, req)
		}
	})
	return farstarv1connect.NewConnectionServiceClient(&http.Client{Timeout: 30 * time.Second}, apiURL, connect.WithInterceptors(auth))
}

func writeFile0600(path, content string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readPid(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return pid
}
