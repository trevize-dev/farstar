// Package provider defines the contract every sandbox provider driver
// implements.
//
// The contract is deliberately small. A driver only has to create a sandbox,
// run one command in it, write one file into it, and delete it. Everything
// else (exec, files, terminals, ports, desktop) is served by the Farstar agent
// that the control plane installs through those primitives. Features that
// cannot be made provider-independent are optional interfaces, advertised
// through Capabilities and never emulated.
package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"sync"
	"time"
)

// Capabilities declares what a provider supports beyond the required contract.
type Capabilities struct {
	// CustomImage means Spec.Image may be any OCI image reference.
	CustomImage bool `json:"custom_image"`
	// Stop means the driver implements Stopper.
	Stop bool `json:"stop"`
	// Snapshot means the driver implements Snapshotter.
	Snapshot bool `json:"snapshot"`
	// MemorySnapshot means snapshots include process memory, not only disk.
	MemorySnapshot bool `json:"memory_snapshot"`
	// Fork means the driver implements Forker.
	Fork bool `json:"fork"`
	// NativeEgressPolicy means the provider can enforce outbound network
	// rules outside the workload, so the sandbox cannot bypass them.
	NativeEgressPolicy bool `json:"native_egress_policy"`
	// GPU means Spec.GPU is honoured.
	GPU bool `json:"gpu"`
	// MaxLifetime is the longest a sandbox may run; zero means unlimited.
	MaxLifetime time.Duration `json:"max_lifetime"`
	// Regions lists the regions Spec.Region accepts; empty means the
	// provider picks.
	Regions []string `json:"regions,omitempty"`
}

// Spec describes the sandbox to create.
type Spec struct {
	// Image is an OCI image reference, or a provider template name when the
	// provider has no CustomImage capability.
	Image string
	// Snapshot, when set, restores from a snapshot taken by the same driver.
	Snapshot string
	CPU      float64
	MemoryMB int
	DiskGB   int
	GPU      string
	Region   string
	Env      map[string]string
	// Labels are attached to the provider resource where supported. Drivers
	// must set at least the Farstar sandbox ID so orphans can be found.
	Labels map[string]string
	// IdempotencyKey makes Create safe to retry: a second call with the same
	// key must return the first sandbox instead of creating another.
	IdempotencyKey string
	// AutoStopAfter asks the provider to stop the sandbox after this much
	// idle time, where supported. Zero leaves the provider default.
	AutoStopAfter time.Duration
	// Lifetime is how long the sandbox must be able to live. Providers with
	// a fixed lifetime set at creation use it; a driver whose provider
	// cannot offer this long returns KindInvalid. Zero leaves the provider
	// default.
	Lifetime time.Duration
}

// State is the provider-side lifecycle state of a sandbox.
type State string

const (
	StateCreating State = "creating"
	StateRunning  State = "running"
	StateStopped  State = "stopped"
	StateError    State = "error"
)

// Sandbox is a provider-side sandbox.
type Sandbox struct {
	// ID is the provider's identifier, not the Farstar sandbox ID.
	ID        string
	State     State
	Region    string
	CreatedAt time.Time
}

// ExecOptions tunes a bootstrap Exec call.
type ExecOptions struct {
	Env map[string]string
	// Detach starts the command and returns without waiting for it to exit.
	// The agent is started this way.
	Detach bool
}

// ExecResult is the outcome of a bootstrap Exec call.
type ExecResult struct {
	ExitCode int
	Stdout   []byte
	Stderr   []byte
}

// Driver is the required contract.
type Driver interface {
	// Name is the stable driver name, such as "daytona" or "e2b".
	Name() string
	Capabilities() Capabilities
	// Create returns once the sandbox can run Exec and WriteFile.
	Create(ctx context.Context, spec Spec) (Sandbox, error)
	Get(ctx context.Context, id string) (Sandbox, error)
	// Delete is idempotent: deleting a missing sandbox is not an error.
	Delete(ctx context.Context, id string) error
	// Exec runs one command. It is used to install and start the agent and
	// by the conformance suite, not for user workloads.
	Exec(ctx context.Context, id string, cmd []string, opts ExecOptions) (ExecResult, error)
	// WriteFile writes data to an absolute path, creating parent directories.
	WriteFile(ctx context.Context, id, path string, data io.Reader, mode fs.FileMode) error
}

// Stopper is implemented by drivers that can stop and restart a sandbox while
// keeping its disk.
type Stopper interface {
	Stop(ctx context.Context, id string) error
	Start(ctx context.Context, id string) error
}

// Snapshotter is implemented by drivers that can snapshot a sandbox. The
// returned reference is only valid as Spec.Snapshot on the same driver.
type Snapshotter interface {
	Snapshot(ctx context.Context, id, name string) (string, error)
	DeleteSnapshot(ctx context.Context, ref string) error
}

// Forker is implemented by drivers that can clone a running sandbox.
type Forker interface {
	Fork(ctx context.Context, id string) (Sandbox, error)
}

// Kind classifies a provider failure so the control plane can decide whether
// to retry, fail over to another provider, or give up.
type Kind string

const (
	// KindNotFound: the sandbox or snapshot does not exist.
	KindNotFound Kind = "not_found"
	// KindCapacity: the provider has no capacity or quota right now. Create
	// should fail over to the next placement candidate.
	KindCapacity Kind = "capacity"
	// KindRateLimited: the provider throttled the call.
	KindRateLimited Kind = "rate_limited"
	// KindAuth: the credentials were rejected.
	KindAuth Kind = "auth"
	// KindInvalid: the request can never succeed as written.
	KindInvalid Kind = "invalid"
	// KindUnsupported: the provider does not offer the feature.
	KindUnsupported Kind = "unsupported"
	// KindUnavailable: the provider failed or timed out.
	KindUnavailable Kind = "unavailable"
)

// Error is the error type drivers return.
type Error struct {
	Kind     Kind
	Provider string
	Op       string
	Err      error
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s: %s: %v", e.Provider, e.Op, e.Kind, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// Failover reports whether a failed Create should be tried on another
// provider.
func (e *Error) Failover() bool {
	switch e.Kind {
	case KindCapacity, KindRateLimited, KindUnavailable, KindAuth:
		return true
	}
	return false
}

// Errorf builds a driver error.
func Errorf(provider, op string, kind Kind, format string, args ...any) *Error {
	return &Error{Kind: kind, Provider: provider, Op: op, Err: fmt.Errorf(format, args...)}
}

// KindOf returns the Kind of err, or KindUnavailable for errors that are not
// driver errors.
func KindOf(err error) Kind {
	var pe *Error
	if errors.As(err, &pe) {
		return pe.Kind
	}
	return KindUnavailable
}

// Credentials are the provider account settings a tenant supplied, such as
// "api_key" or "region". Each driver documents the keys it reads.
type Credentials map[string]string

// Factory builds a driver for one provider account.
type Factory func(creds Credentials) (Driver, error)

var (
	mu        sync.RWMutex
	factories = map[string]Factory{}
)

// Register makes a driver available by name. Drivers call it from init.
func Register(name string, f Factory) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := factories[name]; dup {
		panic("provider: duplicate driver " + name)
	}
	factories[name] = f
}

// New builds the named driver.
func New(name string, creds Credentials) (Driver, error) {
	mu.RLock()
	f, ok := factories[name]
	mu.RUnlock()
	if !ok {
		return nil, Errorf(name, "new", KindInvalid, "unknown provider")
	}
	return f(creds)
}

// Names lists the registered drivers.
func Names() []string {
	mu.RLock()
	defer mu.RUnlock()
	names := make([]string, 0, len(factories))
	for n := range factories {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
