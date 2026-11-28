// Package cli is the Farstar command-line client.
//
// It talks to the control plane over ConnectRPC for sandbox lifecycle and to
// a sandbox's relay for everything that happens inside a running sandbox:
// commands, files, terminals and ports.
//
// The client is built to be driven by scripts and AI coding agents as well as
// by people. Every command takes --json, writes only its result to stdout,
// writes errors to stderr with a non-zero exit code, and never prompts unless
// stdin is a terminal.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
)

// Exit codes. exec and shell exit with the remote command's own code, and
// use the 12x codes below for failures of Farstar itself so the two cannot
// be confused.
const (
	exitOK          = 0
	exitError       = 1
	exitUsage       = 2
	exitTimeout     = 124
	exitRemoteSetup = 125
	exitInterrupted = 130
	exitKilled      = 137
)

// app is the state of one CLI invocation.
type app struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer

	// Global flags, accepted before the command name and on every command.
	json bool
	// jsonHint is set when --json appears anywhere before "--". It only
	// decides how an error is printed while flags are still being parsed.
	jsonHint bool
	flagURL  string
	flagKey  string

	http *http.Client

	apiOnce sync.Once
	apiVal  *api
	apiErr  error

	// tokens holds sandbox tokens for the lifetime of this process only.
	// They are never written to disk.
	tokenMu sync.Mutex
	tokens  map[string][]sandboxToken

	// runCtx is the context of this invocation, for work started while
	// resolving the API client (starting the local server).
	runCtx context.Context
	// sshTunnels holds the SSH tunnel of an SSH login, by host.
	sshTunnels map[string]*sshTunnel

	warnMu sync.Mutex
	warned map[string]bool
}

// warnOnce prints a warning to stderr the first time key is seen in this
// process.
func (a *app) warnOnce(key, format string, args ...any) {
	a.warnMu.Lock()
	defer a.warnMu.Unlock()
	if a.warned[key] {
		return
	}
	if a.warned == nil {
		a.warned = map[string]bool{}
	}
	a.warned[key] = true
	fmt.Fprintf(a.stderr, "farstar: warning: "+format+"\n", args...)
}

// command is one leaf command such as "create" or "connections add".
type command struct {
	name    string
	args    string // positional synopsis shown in the usage line
	short   string
	long    string
	example string
	run     func(ctx context.Context, a *app, c *command, args []string) error
}

// groups are command prefixes that take a subcommand.
var groups = map[string]string{
	"connections": "Manage provider connections (your own sandbox-provider accounts)",
	"secrets":     "Manage secrets injected by the egress proxy",
	"stores":      "Manage external secret stores (HashiCorp Vault) that secrets can refer to",
	"pools":       "Manage warm pools of pre-created sandboxes",
	"snapshots":   "List and remove sandbox snapshots",
	"env":         "Build and manage project environments (snapshots with a repository's dependencies)",
	"local":       "Run a Farstar server on this machine (no setup needed)",
	"ports":       "Publish sandbox ports on public hostnames that need no Farstar token",
}

// aliases map alternative spellings to command names.
var aliases = map[string]string{
	"status":             "whoami",
	"ls":                 "list",
	"rm":                 "delete",
	"connections ls":     "connections list",
	"connections rm":     "connections remove",
	"connections delete": "connections remove",
	"secrets ls":         "secrets list",
	"secrets rm":         "secrets remove",
	"secrets delete":     "secrets remove",
	"stores ls":          "stores list",
	"stores rm":          "stores remove",
	"stores delete":      "stores remove",
	"pools ls":           "pools list",
	"pools rm":           "pools remove",
	"pools delete":       "pools remove",
	"snapshots ls":       "snapshots list",
	"snapshots rm":       "snapshots remove",
	"snapshots delete":   "snapshots remove",
	"env ls":             "env list",
	"env rm":             "env remove",
	"env delete":         "env remove",
	"ports ls":           "ports list",
	"ports rm":           "ports unpublish",
}

// commands returns every command, in the order help lists them.
func commands() []*command {
	var cmds []*command
	cmds = append(cmds, authCommands()...)
	cmds = append(cmds, connectionCommands()...)
	cmds = append(cmds, sandboxCommands()...)
	cmds = append(cmds, sessionCommands()...)
	cmds = append(cmds, opencodeCommands()...)
	cmds = append(cmds, workSessionCommands()...)
	cmds = append(cmds, envCommands()...)
	cmds = append(cmds, t3Commands()...)
	cmds = append(cmds, portCommands()...)
	cmds = append(cmds, secretCommands()...)
	cmds = append(cmds, storeCommands()...)
	cmds = append(cmds, poolCommands()...)
	cmds = append(cmds, usageCommands()...)
	cmds = append(cmds, localCommands()...)
	return cmds
}

func findCommand(name string) *command {
	if target, ok := aliases[name]; ok {
		name = target
	}
	for _, c := range commands() {
		if c.name == name {
			return c
		}
	}
	return nil
}

// Run executes the Farstar client with args (without the program name) and
// returns the process exit code.
//
// Results go to stdout and errors to stderr. exec and shell return the remote
// command's exit code; other commands return 0 on success, 2 for usage errors
// and 1 for everything else.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	a := &app{
		stdin:  stdin,
		stdout: stdout,
		stderr: stderr,
		http:   &http.Client{Transport: http.DefaultTransport},
		tokens: map[string][]sandboxToken{},
		runCtx: ctx,
	}
	return a.finish(ctx, a.dispatch(ctx, args))
}

func (a *app) dispatch(ctx context.Context, args []string) error {
	// --json decides how errors are printed, so find it before anything can
	// fail. Arguments after "--" belong to a remote command.
	for _, s := range args {
		if s == "--" {
			break
		}
		if s == "--json" || s == "-json" || s == "--json=true" || s == "-json=true" {
			a.jsonHint = true
		}
	}

	root := flag.NewFlagSet("farstar", flag.ContinueOnError)
	root.SetOutput(io.Discard)
	a.globalFlags(root)
	if err := root.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			a.rootHelp(a.stdout)
			return errHelp
		}
		return usagef("%v (see 'farstar --help')", err)
	}
	args = root.Args()
	if len(args) == 0 {
		a.rootHelp(a.stderr)
		return &cliError{code: "usage", exit: exitUsage, quiet: true}
	}
	if args[0] == "help" {
		return a.help(args[1:])
	}

	if len(args) >= 2 {
		if c := findCommand(args[0] + " " + args[1]); c != nil {
			return c.run(ctx, a, c, args[2:])
		}
	}
	if c := findCommand(args[0]); c != nil {
		return c.run(ctx, a, c, args[1:])
	}
	if _, ok := groups[args[0]]; ok {
		if len(args) >= 2 && isHelpFlag(args[1]) {
			a.groupHelp(a.stdout, args[0])
			return errHelp
		}
		if len(args) >= 2 && !strings.HasPrefix(args[1], "-") {
			return usagef("unknown command %q (see 'farstar %s --help')", args[0]+" "+args[1], args[0])
		}
		a.groupHelp(a.stderr, args[0])
		return &cliError{code: "usage", exit: exitUsage, quiet: true}
	}
	return usagef("unknown command %q (see 'farstar --help')", args[0])
}

func isHelpFlag(s string) bool {
	return s == "-h" || s == "--help" || s == "-help"
}

func (a *app) help(args []string) error {
	if len(args) == 0 {
		a.rootHelp(a.stdout)
		return nil
	}
	name := strings.Join(args, " ")
	if c := findCommand(name); c != nil {
		// Running the command with --help registers its flags and prints
		// the same text as "farstar <cmd> --help".
		err := c.run(context.Background(), a, c, []string{"--help"})
		if errors.Is(err, errHelp) {
			return nil
		}
		return err
	}
	if _, ok := groups[args[0]]; ok && len(args) == 1 {
		a.groupHelp(a.stdout, args[0])
		return nil
	}
	return usagef("unknown command %q (see 'farstar --help')", name)
}

func (a *app) rootHelp(w io.Writer) {
	fmt.Fprint(w, `Farstar is the session layer for any sandbox.

Usage: farstar <command> [flags]

`)
	sections := []struct {
		title string
		names []string
	}{
		{"Setup", []string{"login", "logout", "whoami", "providers"}},
		{"Sandboxes", []string{"create", "list", "get", "start", "stop", "delete", "snapshot"}},
		{"Inside a sandbox", []string{"exec", "shell", "cp", "forward", "expose", "preview"}},
		{"Coding agents", []string{"opencode", "t3"}},
		{"Account", []string{"usage"}},
	}
	for _, s := range sections {
		fmt.Fprintf(w, "%s:\n", s.title)
		for _, n := range s.names {
			if c := findCommand(n); c != nil {
				fmt.Fprintf(w, "  %-12s %s\n", c.name, c.short)
			}
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w, "Command groups:")
	names := make([]string, 0, len(groups))
	for g := range groups {
		names = append(names, g)
	}
	sort.Strings(names)
	for _, g := range names {
		fmt.Fprintf(w, "  %-12s %s\n", g, groups[g])
	}
	fmt.Fprint(w, `
Global flags:
  --json             Print machine-readable JSON on stdout; errors become a JSON object on stderr
  --api-url string   Control-plane URL (overrides FARSTAR_API_URL and the saved config)
  --api-key string   API key (overrides FARSTAR_API_KEY and the saved config)

Run 'farstar <command> --help' for a command's flags and an example.

Example:
  farstar login --api-url https://api.example.com
  id=$(farstar create --image ubuntu:24.04 --lifetime 2h)
  farstar exec "$id" -- uname -a
`)
}

func (a *app) groupHelp(w io.Writer, group string) {
	fmt.Fprintf(w, "%s.\n\nUsage: farstar %s <command> [flags]\n\nCommands:\n", groups[group], group)
	var example string
	for _, c := range commands() {
		if strings.HasPrefix(c.name, group+" ") {
			fmt.Fprintf(w, "  %-10s %s\n", strings.TrimPrefix(c.name, group+" "), c.short)
			if example == "" {
				example = c.example
			}
		}
	}
	fmt.Fprintf(w, "\nRun 'farstar %s <command> --help' for flags.\n\nExample:\n%s\n", group, indent(example))
}

func indent(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i, l := range lines {
		lines[i] = "  " + strings.TrimSpace(l)
	}
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------------------
// Flags
// ---------------------------------------------------------------------------

func (a *app) globalFlags(fs *flag.FlagSet) {
	fs.BoolVar(&a.json, "json", a.json, "Print machine-readable JSON on stdout")
	fs.StringVar(&a.flagURL, "api-url", a.flagURL, "Control-plane `URL` (overrides FARSTAR_API_URL and the saved config)")
	fs.StringVar(&a.flagKey, "api-key", a.flagKey, "API `key` (overrides FARSTAR_API_KEY and the saved config)")
}

// flagSet returns a flag set for c with the global flags registered.
func (a *app) flagSet(c *command) *flag.FlagSet {
	fs := flag.NewFlagSet(c.name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	a.globalFlags(fs)
	return fs
}

// parse parses args for c. Flags may appear before, between and after
// positional arguments. Everything after "--" is returned as rest.
//
// With commandTail set (exec, shell), a command line without "--" ends flag
// parsing at the first positional argument, so "farstar exec ID ls -la"
// passes "-la" to ls instead of failing on an unknown flag.
func (a *app) parse(c *command, fs *flag.FlagSet, args []string, commandTail bool) (pos, rest []string, err error) {
	sawDashDash := false
	for i, s := range args {
		if s == "--" {
			rest = args[i+1:]
			args = args[:i]
			sawDashDash = true
			break
		}
	}
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				a.commandHelp(a.stdout, c, fs)
				return nil, nil, errHelp
			}
			return nil, nil, usagef("%v (see 'farstar %s --help')", err, c.name)
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
		if commandTail && !sawDashDash {
			rest = args
			break
		}
	}
	// Parsing is done: from here on only a --json that was really parsed as
	// a flag counts, not one that belongs to a remote command.
	a.jsonHint = false
	return pos, rest, nil
}

func (a *app) commandHelp(w io.Writer, c *command, fs *flag.FlagSet) {
	usage := "farstar " + c.name
	if c.args != "" {
		usage += " " + c.args
	}
	fmt.Fprintf(w, "%s.\n\nUsage: %s [flags]\n", c.short, usage)
	if c.long != "" {
		fmt.Fprintf(w, "\n%s\n", strings.TrimSpace(c.long))
	}
	fmt.Fprintln(w, "\nFlags:")
	fs.VisitAll(func(f *flag.Flag) {
		typ, text := flag.UnquoteUsage(f)
		name := "--" + f.Name
		if typ != "" {
			name += " " + typ
		}
		if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" && f.DefValue != "0s" && !isSecretFlag(f.Name) {
			text += fmt.Sprintf(" (default %s)", f.DefValue)
		}
		fmt.Fprintf(w, "  %-28s %s\n", name, text)
	})
	fmt.Fprintf(w, "\nExample:\n%s\n", indent(c.example))
}

// isSecretFlag keeps secret flag values out of help text: a flag's default
// is whatever was parsed so far when help is printed.
func isSecretFlag(name string) bool {
	return name == "api-key" || name == "value"
}

// stringList is a repeatable string flag.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

// Set appends one value.
func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// keyValues is a repeatable KEY=VALUE flag.
type keyValues struct {
	m     map[string]string
	order []string
}

func (k *keyValues) String() string { return "" }

// Set parses one KEY=VALUE pair.
func (k *keyValues) Set(v string) error {
	key, val, ok := strings.Cut(v, "=")
	if !ok || key == "" {
		return fmt.Errorf("expected KEY=VALUE, got %q", v)
	}
	if k.m == nil {
		k.m = map[string]string{}
	}
	if _, dup := k.m[key]; !dup {
		k.order = append(k.order, key)
	}
	k.m[key] = val
	return nil
}

// ---------------------------------------------------------------------------
// Errors
// ---------------------------------------------------------------------------

// errHelp reports that help was printed; the command succeeded.
var errHelp = errors.New("help requested")

// cliError is an error with a stable machine-readable code and an exit code.
type cliError struct {
	code  string
	msg   string
	hint  string
	exit  int
	quiet bool // nothing to print: the output already explains the failure
}

func (e *cliError) Error() string { return e.msg }

func usagef(format string, args ...any) error {
	return &cliError{code: "usage", msg: fmt.Sprintf(format, args...), exit: exitUsage}
}

func failf(code, format string, args ...any) error {
	return &cliError{code: code, msg: fmt.Sprintf(format, args...), exit: exitError}
}

// remoteExit carries a remote command's exit code out of exec and shell.
type remoteExit struct{ code int }

func (e *remoteExit) Error() string { return fmt.Sprintf("remote command exited with code %d", e.code) }

// exitWith overrides the exit code an error would otherwise produce.
type exitWith struct {
	err  error
	code int
}

func (e *exitWith) Error() string { return e.err.Error() }
func (e *exitWith) Unwrap() error { return e.err }

// finish prints err and turns it into an exit code.
func (a *app) finish(ctx context.Context, err error) int {
	if err == nil || errors.Is(err, errHelp) {
		return exitOK
	}
	var re *remoteExit
	if errors.As(err, &re) {
		return re.code
	}
	ce := classify(err)
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		ce = &cliError{code: "interrupted", msg: "interrupted", exit: exitInterrupted}
	}
	var ew *exitWith
	if errors.As(err, &ew) && ce.exit != exitUsage && ce.exit != exitInterrupted {
		ce.exit = ew.code
	}
	if !ce.quiet {
		a.printError(ce)
	}
	return ce.exit
}
