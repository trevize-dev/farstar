package secretstore

import (
	"context"
	"strconv"
	"sync"
)

// Memory is an in-memory Store for tests: paths hold numbered versions of
// key-value maps, and the store can be made unreachable. Register it under a
// kind with RegisterMemory to open it through Open.
type Memory struct {
	mu       sync.Mutex
	paths    map[string][]map[string]string // versions, oldest first
	down     bool
	reads    int
	testsRun int
}

// NewMemory returns an empty Memory store.
func NewMemory() *Memory { return &Memory{paths: map[string][]map[string]string{}} }

// Put writes a new version of path.
func (m *Memory) Put(path string, data map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := map[string]string{}
	for k, v := range data {
		cp[k] = v
	}
	m.paths[path] = append(m.paths[path], cp)
}

// SetDown makes every call fail as if the store could not be reached.
func (m *Memory) SetDown(down bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.down = down
}

// Reads is how many Read calls reached the store.
func (m *Memory) Reads() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reads
}

// Read implements Store.
func (m *Memory) Read(_ context.Context, ref Ref) (Value, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	if m.down {
		return Value{}, &Error{Code: CodeUnreachable, Msg: "memory: could not be reached"}
	}
	versions := m.paths[ref.Path]
	if len(versions) == 0 {
		return Value{}, &Error{Code: CodeNotFound, Msg: "memory: no secret at " + ref.Path}
	}
	n := len(versions)
	if ref.Version > 0 {
		if ref.Version > len(versions) {
			return Value{}, &Error{Code: CodeNotFound, Msg: "memory: no such version"}
		}
		n = ref.Version
	}
	v, ok := versions[n-1][ref.Key]
	if !ok {
		return Value{}, &Error{Code: CodeNotFound, Msg: "memory: no key " + ref.Key + " at " + ref.Path}
	}
	return Value{Data: v, Version: strconv.Itoa(n)}, nil
}

// Test implements Store.
func (m *Memory) Test(ctx context.Context, ref *Ref) error {
	m.mu.Lock()
	m.testsRun++
	down := m.down
	m.mu.Unlock()
	if down {
		return &Error{Code: CodeUnreachable, Msg: "memory: could not be reached"}
	}
	if ref != nil {
		_, err := m.Read(ctx, *ref)
		return err
	}
	return nil
}

// RegisterMemory registers kind so that Open returns m, whatever the config.
func RegisterMemory(kind string, m *Memory) {
	Register(kind, func(_, _ []byte, _ Options) (Store, error) { return m, nil })
}
