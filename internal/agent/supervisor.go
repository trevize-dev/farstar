package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"farstar.sh/farstar/internal/agentapi"
)

// The supervisor runs named long-running processes, such as a coding agent's
// server, independently of the request that started them:
//
//   - a process runs in its own session, so neither the end of the request
//     nor the agent exiting stops it;
//   - it is restarted according to its restart policy, with back-off;
//   - its spec is stored under <state dir>/processes, so an agent that is
//     started again (after its token was renewed by a restart, or after the
//     sandbox was stopped and started) adopts the process when it still runs
//     and starts it again when it does not;
//   - its output goes to <state dir>/processes/NAME.log.

var processNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

const (
	// maxLogBytes is when a process log is rotated, at the next start.
	maxLogBytes = 8 << 20
	// stopGrace is how long a process gets to exit after SIGTERM.
	stopGrace = 10 * time.Second
	// probeTimeout bounds one activity probe.
	probeTimeout = 3 * time.Second
	// probeCacheFor is how long a probe result is reused.
	probeCacheFor = 5 * time.Second
	// cpuBusyShare is the share of wall time a process tree must use in CPU
	// between two samples to count as busy when its probe fails.
	cpuBusyShare = 0.01
)

// Restart back-off.
var (
	restartMin   = time.Second
	restartMax   = 30 * time.Second
	restartReset = time.Minute
	adoptPoll    = time.Second
)

// processRecord is what is stored per process, so a later agent can take
// over.
type processRecord struct {
	Spec agentapi.ProcessSpec `json:"spec"`
	PID  int                  `json:"pid,omitempty"`
	// StartTicks is the process's start time from /proc/PID/stat, which
	// tells a recycled PID from the process that was started.
	StartTicks string `json:"start_ticks,omitempty"`
	// Done is set when the process ended and its policy does not restart
	// it, so it is not started again either.
	Done     bool `json:"done,omitempty"`
	Restarts int  `json:"restarts,omitempty"`
}

type proc struct {
	name string
	spec agentapi.ProcessSpec
	log  string

	// Guarded by supervisor.mu.
	state     string
	pid       int
	ticks     string
	startedAt *time.Time
	exitedAt  *time.Time
	exitCode  *int
	restarts  int
	err       string
	// stop is closed to end supervision; done is closed when it ended.
	stop chan struct{}
	done chan struct{}

	// Probe state, guarded by probeMu.
	probeMu   sync.Mutex
	busy      *bool
	probedAt  time.Time
	cpuTicks  uint64
	cpuAt     time.Time
	cpuSample bool
}

type supervisor struct {
	// dir holds records and logs. persist is false when records are not
	// kept (a test agent without a state directory): processes then end
	// with the agent.
	dir     string
	persist bool
	log     *slog.Logger
	httpc   *http.Client

	mu    sync.Mutex
	procs map[string]*proc
}

// newSupervisor returns a supervisor that keeps its files in stateDir, or in
// a temporary directory and without persistence when stateDir is empty.
func newSupervisor(stateDir string, log *slog.Logger) (*supervisor, error) {
	s := &supervisor{log: log, procs: map[string]*proc{}, httpc: &http.Client{Timeout: probeTimeout, Transport: &http.Transport{Proxy: nil}}}
	if stateDir == "" {
		dir, err := os.MkdirTemp("", "farstar-agent-processes-*")
		if err != nil {
			return nil, err
		}
		s.dir = dir
		return s, nil
	}
	s.dir, s.persist = filepath.Join(stateDir, "processes"), true
	return s, os.MkdirAll(s.dir, 0o700)
}

func (s *supervisor) recordPath(name string) string { return filepath.Join(s.dir, name+".json") }

func (s *supervisor) writeRecord(name string, rec processRecord) {
	if !s.persist {
		return
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	tmp := s.recordPath(name) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err == nil {
		err = os.Rename(tmp, s.recordPath(name))
		if err != nil {
			s.log.Warn("could not store process record", "process", name, "error", err)
		}
	}
}

// load takes over the processes an earlier agent supervised.
func (s *supervisor) load() {
	if !s.persist {
		return
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !processNameRE.MatchString(name) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.dir, e.Name()))
		if err != nil {
			continue
		}
		var rec processRecord
		if json.Unmarshal(raw, &rec) != nil || len(rec.Spec.Cmd) == 0 {
			continue
		}
		p := s.newProc(name, rec.Spec)
		p.restarts = rec.Restarts
		s.mu.Lock()
		s.procs[name] = p
		switch {
		case rec.PID > 0 && processAlive(rec.PID, rec.StartTicks):
			s.log.Info("adopted supervised process", "process", name, "pid", rec.PID)
			p.state, p.pid, p.ticks = agentapi.ProcessRunning, rec.PID, rec.StartTicks
			go s.superviseAdopted(p)
		case rec.Done:
			p.state = agentapi.ProcessExited
			close(p.done)
		default:
			s.log.Info("starting supervised process again", "process", name)
			go s.supervise(p)
		}
		s.mu.Unlock()
	}
}

func (s *supervisor) newProc(name string, spec agentapi.ProcessSpec) *proc {
	if spec.Restart == "" {
		spec.Restart = agentapi.RestartAlways
	}
	return &proc{name: name, spec: spec, log: filepath.Join(s.dir, name+".log"), state: agentapi.ProcessBackoff,
		stop: make(chan struct{}), done: make(chan struct{})}
}

func validateSpec(spec *agentapi.ProcessSpec) error {
	if len(spec.Cmd) == 0 || spec.Cmd[0] == "" {
		return errors.New("cmd is required")
	}
	switch spec.Restart {
	case "", agentapi.RestartAlways, agentapi.RestartOnFailure, agentapi.RestartNever:
	default:
		return fmt.Errorf("restart must be %s, %s or %s", agentapi.RestartAlways, agentapi.RestartOnFailure, agentapi.RestartNever)
	}
	if spec.Cwd != "" && !filepath.IsAbs(spec.Cwd) {
		return errors.New("cwd must be absolute")
	}
	for k := range spec.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return fmt.Errorf("environment variable name %q is not valid", k)
		}
	}
	if a := spec.Activity; a != nil {
		if a.Kind != agentapi.ProbeOpencode && a.Kind != agentapi.ProbeHTTP {
			return fmt.Errorf("activity kind must be %s or %s", agentapi.ProbeOpencode, agentapi.ProbeHTTP)
		}
		if !strings.HasPrefix(a.URL, "http://") && !strings.HasPrefix(a.URL, "https://") {
			return errors.New("activity url must be an http(s) URL")
		}
	}
	return nil
}

// start starts a process, or returns the one that runs with the same spec.
// A different spec replaces it.
func (s *supervisor) start(name string, spec agentapi.ProcessSpec) (agentapi.ProcessStatus, error) {
	if spec.Restart == "" {
		spec.Restart = agentapi.RestartAlways
	}
	s.mu.Lock()
	old := s.procs[name]
	if old != nil && reflect.DeepEqual(old.spec, spec) && (old.state == agentapi.ProcessRunning || old.state == agentapi.ProcessBackoff) {
		st := old.status()
		s.mu.Unlock()
		return st, nil
	}
	s.mu.Unlock()
	if old != nil {
		s.halt(old)
	}
	p := s.newProc(name, spec)
	s.mu.Lock()
	s.procs[name] = p
	s.mu.Unlock()
	started := make(chan struct{})
	go s.supervise(p, started)
	<-started
	s.mu.Lock()
	defer s.mu.Unlock()
	return p.status(), nil
}

// halt ends supervision of p and stops its process.
func (s *supervisor) halt(p *proc) {
	s.mu.Lock()
	select {
	case <-p.stop:
	default:
		close(p.stop)
	}
	s.mu.Unlock()
	<-p.done
}

// remove stops a process and forgets it.
func (s *supervisor) remove(name string) bool {
	s.mu.Lock()
	p := s.procs[name]
	s.mu.Unlock()
	if p == nil {
		return false
	}
	s.halt(p)
	s.mu.Lock()
	if s.procs[name] == p {
		delete(s.procs, name)
	}
	s.mu.Unlock()
	_ = os.Remove(s.recordPath(name))
	return true
}

// restart stops a process and starts it with the same spec.
func (s *supervisor) restart(name string) (agentapi.ProcessStatus, bool, error) {
	s.mu.Lock()
	p := s.procs[name]
	s.mu.Unlock()
	if p == nil {
		return agentapi.ProcessStatus{}, false, nil
	}
	s.halt(p)
	st, err := s.start(name, p.spec)
	return st, true, err
}

// shutdown is called when the agent exits. Persisted processes keep running
// for the next agent; the others are stopped.
func (s *supervisor) shutdown() {
	if s.persist {
		return
	}
	s.mu.Lock()
	procs := make([]*proc, 0, len(s.procs))
	for _, p := range s.procs {
		procs = append(procs, p)
	}
	s.mu.Unlock()
	for _, p := range procs {
		s.halt(p)
	}
	_ = os.RemoveAll(s.dir)
}

func (s *supervisor) list() []agentapi.ProcessStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]agentapi.ProcessStatus, 0, len(s.procs))
	for _, p := range s.procs {
		out = append(out, p.status())
	}
	slices.SortFunc(out, func(a, b agentapi.ProcessStatus) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (s *supervisor) get(name string) (agentapi.ProcessStatus, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.procs[name]
	if p == nil {
		return agentapi.ProcessStatus{}, false
	}
	return p.status(), true
}

// status must be called with supervisor.mu held.
func (p *proc) status() agentapi.ProcessStatus {
	st := agentapi.ProcessStatus{
		Name: p.name, State: p.state, PID: p.pid, Cmd: p.spec.Cmd, Cwd: p.spec.Cwd, Restart: p.spec.Restart,
		KeepAwake: p.spec.KeepAwake, Restarts: p.restarts, StartedAt: p.startedAt, ExitedAt: p.exitedAt,
		ExitCode: p.exitCode, Error: p.err, Log: p.log,
	}
	for k := range p.spec.Env {
		st.EnvKeys = append(st.EnvKeys, k)
	}
	slices.Sort(st.EnvKeys)
	p.probeMu.Lock()
	st.Busy = p.busy
	p.probeMu.Unlock()
	return st
}

// openLog opens a process's log for appending, rotating it when it is large.
func openLog(path string) (*os.File, error) {
	if st, err := os.Stat(path); err == nil && st.Size() > maxLogBytes {
		_ = os.Rename(path, path+".1")
	}
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}

// launch starts the process once. It must be called without s.mu held.
func (s *supervisor) launch(p *proc) (*exec.Cmd, error) {
	logf, err := openLog(p.log)
	if err != nil {
		return nil, err
	}
	defer logf.Close()
	fmt.Fprintf(logf, "--- farstar: starting %s at %s\n", strings.Join(p.spec.Cmd, " "), time.Now().UTC().Format(time.RFC3339))
	cmd := exec.Command(p.spec.Cmd[0], p.spec.Cmd[1:]...)
	cmd.Dir = p.spec.Cwd
	cmd.Env = mergeEnv(p.spec.Env)
	cmd.Stdout, cmd.Stderr = logf, logf
	// Its own session: no terminal, no signals meant for the agent.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(logf, "--- farstar: start failed: %v\n", err)
		return nil, err
	}
	return cmd, nil
}

// supervise runs p until it is stopped or its policy lets it end. started,
// if given, is closed after the first start attempt.
func (s *supervisor) supervise(p *proc, started ...chan struct{}) {
	defer close(p.done)
	s.runLoop(p, started)
}

// runLoop starts p and restarts it according to its policy.
func (s *supervisor) runLoop(p *proc, started []chan struct{}) {
	signalStarted := func() {
		for _, c := range started {
			close(c)
		}
		started = nil
	}
	defer signalStarted()
	backoff := restartMin
	for {
		cmd, err := s.launch(p)
		now := time.Now()
		s.mu.Lock()
		if err != nil {
			p.state, p.err = agentapi.ProcessFailed, err.Error()
			s.mu.Unlock()
			s.writeRecord(p.name, processRecord{Spec: p.spec, Done: true, Restarts: p.restarts})
			return
		}
		p.state, p.pid, p.startedAt, p.exitedAt, p.exitCode, p.err = agentapi.ProcessRunning, cmd.Process.Pid, &now, nil, nil, ""
		p.ticks = startTicks(p.pid)
		rec := processRecord{Spec: p.spec, PID: p.pid, StartTicks: p.ticks, Restarts: p.restarts}
		s.mu.Unlock()
		s.writeRecord(p.name, rec)
		signalStarted()

		waited := make(chan error, 1)
		go func() { waited <- cmd.Wait() }()
		var werr error
		select {
		case werr = <-waited:
		case <-p.stop:
			terminate(cmd.Process.Pid, waited)
			s.markStopped(p)
			return
		}
		code := exitCode(cmd, werr)
		if s.afterExit(p, &code, time.Since(now), &backoff) {
			return
		}
	}
}

// superviseAdopted watches a process started by an earlier agent. Its exit
// code cannot be seen, so an exit counts as a failure.
func (s *supervisor) superviseAdopted(p *proc) {
	defer close(p.done)
	t := time.NewTicker(adoptPoll)
	defer t.Stop()
	for {
		select {
		case <-p.stop:
			terminate(p.pid, nil)
			s.markStopped(p)
			return
		case <-t.C:
		}
		if processAlive(p.pid, p.ticks) {
			continue
		}
		backoff := restartMin
		if s.afterExit(p, nil, restartReset, &backoff) {
			return
		}
		// Continue under normal supervision.
		s.runLoop(p, nil)
		return
	}
}

func (s *supervisor) markStopped(p *proc) {
	now := time.Now()
	s.mu.Lock()
	p.state, p.exitedAt = agentapi.ProcessStopped, &now
	s.mu.Unlock()
}

// afterExit records an exit and decides about a restart. It returns true
// when supervision ends. code is nil when the exit code is unknown.
func (s *supervisor) afterExit(p *proc, code *int, ran time.Duration, backoff *time.Duration) bool {
	now := time.Now()
	restart := false
	switch p.spec.Restart {
	case agentapi.RestartAlways:
		restart = true
	case agentapi.RestartOnFailure:
		restart = code == nil || *code != 0
	}
	if ran >= restartReset {
		*backoff = restartMin
	}
	s.mu.Lock()
	p.exitedAt, p.exitCode, p.pid = &now, code, 0
	if !restart {
		p.state = agentapi.ProcessExited
		rec := processRecord{Spec: p.spec, Done: true, Restarts: p.restarts}
		s.mu.Unlock()
		s.writeRecord(p.name, rec)
		return true
	}
	p.state = agentapi.ProcessBackoff
	p.restarts++
	s.mu.Unlock()
	s.log.Warn("supervised process exited; restarting", "process", p.name, "in", *backoff)
	select {
	case <-p.stop:
		s.markStopped(p)
		return true
	case <-time.After(*backoff):
	}
	*backoff = min(*backoff*2, restartMax)
	return false
}

func exitCode(cmd *exec.Cmd, err error) int {
	if cmd.ProcessState != nil {
		return cmd.ProcessState.ExitCode()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// terminate stops a process group: SIGTERM, then SIGKILL after stopGrace.
// waited, when not nil, delivers the process's exit.
func terminate(pid int, waited <-chan error) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	_ = syscall.Kill(pid, syscall.SIGTERM)
	deadline := time.After(stopGrace)
	if waited != nil {
		select {
		case <-waited:
			_ = syscall.Kill(-pid, syscall.SIGKILL) // children left behind
			return
		case <-deadline:
		}
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = syscall.Kill(pid, syscall.SIGKILL)
		<-waited
		return
	}
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		if syscall.Kill(pid, 0) != nil {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			return
		}
		select {
		case <-deadline:
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = syscall.Kill(pid, syscall.SIGKILL)
			return
		case <-t.C:
		}
	}
}

// startTicks returns field 22 of /proc/PID/stat, the process's start time,
// or "" where there is no /proc.
func startTicks(pid int) string {
	fields := procStat(pid)
	if len(fields) < 20 {
		return ""
	}
	return fields[19]
}

// procStat returns the fields of /proc/PID/stat after the command name, so
// index 0 is field 3 (state).
func procStat(pid int) []string {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return nil
	}
	i := bytes.LastIndexByte(raw, ')')
	if i < 0 {
		return nil
	}
	return strings.Fields(string(raw[i+1:]))
}

// processAlive reports whether pid runs and, when ticks is known, is the
// process that was started then.
func processAlive(pid int, ticks string) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	if fields := procStat(pid); len(fields) > 0 && fields[0] == "Z" {
		return false
	}
	if ticks == "" {
		return true
	}
	return startTicks(pid) == ticks
}

// ---------------------------------------------------------------------------
// Activity
// ---------------------------------------------------------------------------

// busy lists the supervised processes that make the sandbox busy now.
func (s *supervisor) busy() []string {
	s.mu.Lock()
	var candidates []*proc
	pids := map[*proc]int{}
	for _, p := range s.procs {
		if p.state != agentapi.ProcessRunning {
			continue
		}
		if p.spec.KeepAwake || p.spec.Activity != nil {
			candidates = append(candidates, p)
			pids[p] = p.pid
		}
	}
	s.mu.Unlock()
	var out []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range candidates {
		wg.Go(func() {
			if p.spec.KeepAwake || s.probe(p, pids[p]) {
				mu.Lock()
				out = append(out, p.name)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	slices.Sort(out)
	return out
}

// probe asks a process's activity probe, falling back to its CPU use when
// the probe cannot be answered. Results are cached for probeCacheFor.
func (s *supervisor) probe(p *proc, pid int) bool {
	p.probeMu.Lock()
	defer p.probeMu.Unlock()
	now := time.Now()
	if p.busy != nil && now.Sub(p.probedAt) < probeCacheFor {
		return *p.busy
	}
	busy, err := s.ask(p.spec.Activity)
	if err != nil {
		busy = p.cpuBusy(pid, now)
		s.log.Debug("activity probe failed; using CPU time", "process", p.name, "busy", busy, "error", err)
	} else {
		// Keep the CPU baseline current for when the probe fails later.
		p.cpuBusy(pid, now)
	}
	p.busy, p.probedAt = &busy, now
	return busy
}

func (s *supervisor) ask(a *agentapi.ProcessActivity) (bool, error) {
	u := a.URL
	if a.Kind == agentapi.ProbeOpencode {
		u = strings.TrimRight(u, "/") + "/api/session/active"
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, err
	}
	if a.Username != "" || a.Password != "" {
		req.SetBasicAuth(a.Username, a.Password)
	}
	resp, err := s.httpc.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("probe answered %s", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false, err
	}
	switch a.Kind {
	case agentapi.ProbeOpencode:
		// opencode 2.4: {"data": {"ses_...": {"type": "running"}}}; sessions
		// that are not listed are not running.
		var body struct {
			Data *map[string]json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &body); err != nil || body.Data == nil {
			return false, errors.New("unexpected answer from opencode's /api/session/active")
		}
		return len(*body.Data) > 0, nil
	default:
		var body struct {
			Busy *bool `json:"busy"`
		}
		if err := json.Unmarshal(raw, &body); err != nil || body.Busy == nil {
			return false, errors.New(`the probe must answer {"busy": true|false}`)
		}
		return *body.Busy, nil
	}
}

// cpuBusy samples the CPU time of the process tree rooted at pid. It reports
// busy when the tree used more than cpuBusyShare of the time since the last
// sample, and also when that cannot be told (no /proc, first sample).
func (p *proc) cpuBusy(pid int, now time.Time) bool {
	ticks, ok := treeCPUTicks(pid)
	if !ok {
		p.cpuSample = false
		return true
	}
	prev, prevAt, had := p.cpuTicks, p.cpuAt, p.cpuSample
	p.cpuTicks, p.cpuAt, p.cpuSample = ticks, now, true
	if !had || ticks < prev {
		return true
	}
	elapsed := now.Sub(prevAt).Seconds()
	if elapsed <= 0 {
		return true
	}
	// USER_HZ is 100 on every Linux architecture Farstar runs on.
	used := float64(ticks-prev) / 100
	return used/elapsed > cpuBusyShare
}

// treeCPUTicks sums utime and stime of pid and all its descendants.
func treeCPUTicks(root int) (uint64, bool) {
	entries, err := os.ReadDir("/proc")
	if err != nil || root <= 0 {
		return 0, false
	}
	children := map[int][]int{}
	cpu := map[int]uint64{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		f := procStat(pid)
		if len(f) < 13 {
			continue
		}
		ppid, _ := strconv.Atoi(f[1])
		ut, _ := strconv.ParseUint(f[11], 10, 64)
		st, _ := strconv.ParseUint(f[12], 10, 64)
		children[ppid] = append(children[ppid], pid)
		cpu[pid] = ut + st
	}
	if _, ok := cpu[root]; !ok {
		return 0, false
	}
	var total uint64
	stack := []int{root}
	seen := map[int]bool{}
	for len(stack) > 0 {
		pid := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		total += cpu[pid]
		stack = append(stack, children[pid]...)
	}
	return total, true
}

// ---------------------------------------------------------------------------
// HTTP
// ---------------------------------------------------------------------------

func (s *supervisor) processName(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := r.PathValue("name")
	if !processNameRE.MatchString(name) {
		writeError(w, http.StatusBadRequest, "a process name is 1-63 characters of a-z, A-Z, 0-9, '.', '_' or '-'")
		return "", false
	}
	return name, true
}

func (s *supervisor) serveList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.list())
}

func (s *supervisor) serveGet(w http.ResponseWriter, r *http.Request) {
	name, ok := s.processName(w, r)
	if !ok {
		return
	}
	st, found := s.get(name)
	if !found {
		writeError(w, http.StatusNotFound, "no process named "+name)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *supervisor) servePut(w http.ResponseWriter, r *http.Request) {
	name, ok := s.processName(w, r)
	if !ok {
		return
	}
	var spec agentapi.ProcessSpec
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&spec); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if err := validateSpec(&spec); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	st, err := s.start(name, spec)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *supervisor) serveDelete(w http.ResponseWriter, r *http.Request) {
	name, ok := s.processName(w, r)
	if !ok {
		return
	}
	if !s.remove(name) {
		writeError(w, http.StatusNotFound, "no process named "+name)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *supervisor) serveRestart(w http.ResponseWriter, r *http.Request) {
	name, ok := s.processName(w, r)
	if !ok {
		return
	}
	st, found, err := s.restart(name)
	switch {
	case !found:
		writeError(w, http.StatusNotFound, "no process named "+name)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
	default:
		writeJSON(w, http.StatusOK, st)
	}
}

func (s *supervisor) serveLogs(w http.ResponseWriter, r *http.Request) {
	name, ok := s.processName(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	p := s.procs[name]
	s.mu.Unlock()
	if p == nil {
		writeError(w, http.StatusNotFound, "no process named "+name)
		return
	}
	n := 200
	if v := r.URL.Query().Get("tail"); v != "" {
		var err error
		if n, err = strconv.Atoi(v); err != nil || n < 1 || n > 10000 {
			writeError(w, http.StatusBadRequest, "tail must be 1-10000")
			return
		}
	}
	out, err := tailFile(p.log, n)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fileError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(out)
}

// tailFile returns the last n lines of a file, reading at most 1 MiB.
func tailFile(path string, n int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	const window = 1 << 20
	off := max(st.Size()-window, 0)
	buf := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	lines := bytes.SplitAfter(buf, []byte("\n"))
	if len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return bytes.Join(lines, nil), nil
}
