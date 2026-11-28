package desktop

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// listenerOwnedBy reports whether every TCP socket listening on port belongs
// to a process whose environment carries the stack marker. It returns true
// when the kernel's socket tables cannot be read at all, because then there
// is nothing to check against.
func listenerOwnedBy(port int, marker string) (bool, error) {
	inodes, readable := listeningInodes(port)
	if !readable {
		return true, nil
	}
	if len(inodes) == 0 {
		return false, fmt.Errorf("no socket listens on port %d", port)
	}
	owned := map[string]bool{}
	for _, pid := range markedPIDs(marker) {
		fds, err := os.ReadDir(filepath.Join("/proc", pid, "fd"))
		if err != nil {
			continue
		}
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join("/proc", pid, "fd", fd.Name()))
			if err != nil {
				continue
			}
			if inode, ok := strings.CutPrefix(link, "socket:["); ok {
				inode = strings.TrimSuffix(inode, "]")
				if inodes[inode] {
					owned[inode] = true
				}
			}
		}
	}
	for inode := range inodes {
		if !owned[inode] {
			return false, fmt.Errorf("a socket on port %d belongs to a process outside the desktop", port)
		}
	}
	return true, nil
}

// listeningInodes returns the inodes of the TCP sockets listening on port,
// and whether any socket table could be read.
func listeningInodes(port int) (map[string]bool, bool) {
	const listen = "0A"
	want := fmt.Sprintf(":%04X", port)
	inodes := map[string]bool{}
	readable := false
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		f, err := os.Open(table)
		if err != nil {
			continue
		}
		readable = true
		sc := bufio.NewScanner(f)
		sc.Scan() // header
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			// sl local_address rem_address st tx:rx tr:tm retrnsmt uid timeout inode
			if len(fields) < 10 || fields[3] != listen || !strings.HasSuffix(fields[1], want) {
				continue
			}
			inodes[fields[9]] = true
		}
		f.Close()
	}
	return inodes, readable
}

// markedPIDs returns the processes, other than this one, whose environment
// carries the stack marker. Processes of other users cannot be read and are
// never included.
func markedPIDs(marker string) []string {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	needle := []byte(envMarker + "=" + marker)
	self := strconv.Itoa(os.Getpid())
	var out []string
	for _, e := range entries {
		name := e.Name()
		if _, err := strconv.Atoi(name); err != nil || name == self {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", name, "environ"))
		if err != nil {
			continue
		}
		for kv := range bytes.SplitSeq(raw, []byte{0}) {
			if bytes.Equal(kv, needle) {
				out = append(out, name)
				break
			}
		}
	}
	return out
}

// killMarked kills every process that carries the stack marker. It finds
// those that left the stack's process group.
func killMarked(marker string) {
	for _, pid := range markedPIDs(marker) {
		if n, err := strconv.Atoi(pid); err == nil && n > 1 {
			_ = syscall.Kill(n, syscall.SIGKILL)
		}
	}
}
