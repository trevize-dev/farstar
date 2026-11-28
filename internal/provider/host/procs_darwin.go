package host

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// macOS does not let a non-root process read another process's environment,
// so the marker cannot be seen from outside. Instead every command the
// driver starts leads its own session, and the session ID is recorded in
// <dir>/sessions together with the leader's start time. A sandbox's
// processes are the members of those sessions plus all their descendants.
//
// A session ID cannot be handed to a new process while any member of the
// session is alive, so a recorded ID with live members is always ours. Once
// the session is empty its ID may be reused: the recorded start time tells
// the original leader apart from a newcomer with the same PID.
//
// What escapes this on macOS: a process that starts its own session and is
// reparented to launchd (its parent exited) before Delete runs. Linux has no
// such gap; see procs_linux.go. The host driver is meant for Linux servers;
// macOS support is for development.

func sessionsFile(dir string) string { return filepath.Join(dir, "sessions") }

func startTime(pid int) (string, bool) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || kp.Proc.P_pid != int32(pid) {
		return "", false
	}
	return fmt.Sprintf("%d.%06d", kp.Proc.P_starttime.Sec, kp.Proc.P_starttime.Usec), true
}

// recordSession remembers the session led by pid.
func recordSession(dir string, pid int) error {
	st, ok := startTime(pid)
	if !ok {
		// The leader already exited; its session may live on in its
		// children. "-" means: ours as long as no process has this PID.
		st = "-"
	}
	f, err := os.OpenFile(sessionsFile(dir), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "%d %s\n", pid, st)
	return errorsJoin(err, f.Close())
}

func readSessions(dir string) map[int]string {
	out := map[int]string{}
	f, err := os.Open(sessionsFile(dir))
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		pidText, st, ok := strings.Cut(strings.TrimSpace(sc.Text()), " ")
		if pid, err := strconv.Atoi(pidText); ok && err == nil && pid > 1 {
			out[pid] = st
		}
	}
	return out
}

func sandboxProcesses(dir string) ([]int, error) {
	sessions := readSessions(dir)
	if len(sessions) == 0 {
		return nil, nil
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	uid := uint32(os.Getuid())
	self := os.Getpid()
	children := map[int][]int{}
	var mine []int
	for _, p := range procs {
		pid := int(p.Proc.P_pid)
		if pid <= 1 || pid == self || p.Eproc.Ucred.Uid != uid {
			continue
		}
		mine = append(mine, pid)
		children[int(p.Eproc.Ppid)] = append(children[int(p.Eproc.Ppid)], pid)
	}
	// A recorded session whose leader PID now belongs to a newer process
	// was reused: it is not ours.
	valid := map[int]bool{}
	for sid, st := range sessions {
		if cur, ok := startTime(sid); ok && (st == "-" || cur != st) {
			continue
		}
		valid[sid] = true
	}
	found := map[int]bool{}
	var queue []int
	for _, pid := range mine {
		if sid, err := unix.Getsid(pid); err == nil && valid[sid] {
			found[pid] = true
			queue = append(queue, pid)
		}
	}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		for _, c := range children[pid] {
			if !found[c] {
				found[c] = true
				queue = append(queue, c)
			}
		}
	}
	out := make([]int, 0, len(found))
	for pid := range found {
		out = append(out, pid)
	}
	return out, nil
}
