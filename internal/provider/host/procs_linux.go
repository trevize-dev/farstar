package host

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// sandboxProcesses lists the processes of this user that belong to the
// sandbox in dir: they carry the marker in their environment, or their
// working directory is inside dir. /proc only lets us read the environment
// of our own user's processes, which is exactly the set the driver can start.
func sandboxProcesses(dir string) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	marker := []byte(MarkerEnv + "=" + dir)
	self := os.Getpid()
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self || pid <= 1 {
			continue
		}
		base := filepath.Join("/proc", e.Name())
		if env, err := os.ReadFile(filepath.Join(base, "environ")); err == nil {
			if hasEntry(env, marker) {
				out = append(out, pid)
				continue
			}
		}
		if cwd, err := os.Readlink(filepath.Join(base, "cwd")); err == nil {
			cwd = strings.TrimSuffix(cwd, " (deleted)")
			if cwd == dir || strings.HasPrefix(cwd, dir+"/") {
				out = append(out, pid)
			}
		}
	}
	return out, nil
}

func hasEntry(env, entry []byte) bool {
	for _, kv := range bytes.Split(env, []byte{0}) {
		if bytes.Equal(kv, entry) {
			return true
		}
	}
	return false
}
