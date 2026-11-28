package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// recipePath is where a repository keeps its environment recipe.
const recipePath = ".farstar/environment.toml"

// recipe is a parsed environment recipe. See docs/environments.md.
type recipe struct {
	// Name is the default environment name.
	Name  string
	Image string
	// Setup runs in the checkout, in order, with sh -c.
	Setup []string
	// Tools to install, such as {"opencode": "2.4.1"}.
	Tools map[string]string
	// Ports the environment's services listen on (documentation for
	// clients; nothing is opened).
	Ports []int
	// AutoStop is the default auto-stop of sessions started from it; zero
	// means unset.
	AutoStop time.Duration
	// Env is set for the setup commands and for sessions. Values are
	// stored in the snapshot: no secrets.
	Env map[string]string
	// Secrets are Farstar secret names the build may use through the egress
	// proxy. Only placeholders reach the sandbox.
	Secrets    []string
	AllowHosts []string
	CPU        float64
	MemoryMB   int
	DiskGB     int

	// raw is the file as read, hash its SHA-256.
	raw  string
	hash string
}

// recipeHash is the SHA-256 of a recipe file's bytes.
func recipeHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// loadRecipe reads the repository's recipe. A missing file is reported with
// os.ErrNotExist.
func loadRecipe(root string) (*recipe, error) {
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(recipePath)))
	if err != nil {
		return nil, err
	}
	r, err := parseRecipe(string(raw))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", recipePath, err)
	}
	return r, nil
}

var toolNames = []string{"opencode"}

func parseRecipe(text string) (*recipe, error) {
	doc, err := parseTOML(text)
	if err != nil {
		return nil, err
	}
	r := &recipe{raw: text, hash: recipeHash([]byte(text)), Tools: map[string]string{}, Env: map[string]string{}}
	for table, kv := range doc {
		for key, v := range kv {
			where := key
			if table != "" {
				where = table + "." + key
			}
			var err error
			switch table {
			case "":
				switch key {
				case "name":
					r.Name, err = v.str(where)
				case "image":
					r.Image, err = v.str(where)
				case "setup":
					r.Setup, err = v.strs(where)
				case "ports":
					var ports []int
					if ports, err = v.ints(where); err == nil {
						for _, p := range ports {
							if p < 1 || p > 65535 {
								return nil, fmt.Errorf("%s: %d is not a port number", where, p)
							}
						}
						r.Ports = ports
					}
				case "auto_stop":
					var s string
					if s, err = v.str(where); err == nil {
						if s == "never" || s == "0" {
							r.AutoStop = 0
						} else if r.AutoStop, err = time.ParseDuration(s); err != nil || r.AutoStop < 0 {
							err = fmt.Errorf("%s: %q is not a duration such as \"30m\"", where, s)
						}
					}
				case "secrets":
					r.Secrets, err = v.strs(where)
				case "allow_hosts":
					r.AllowHosts, err = v.strs(where)
				default:
					err = fmt.Errorf("unknown key %q", where)
				}
			case "resources":
				switch key {
				case "cpu":
					r.CPU, err = v.num(where)
				case "memory_mb":
					var n float64
					n, err = v.num(where)
					r.MemoryMB = int(n)
				case "disk_gb":
					var n float64
					n, err = v.num(where)
					r.DiskGB = int(n)
				default:
					err = fmt.Errorf("unknown key %q", where)
				}
			case "tools":
				if !slices.Contains(toolNames, key) {
					err = fmt.Errorf("unknown tool %q (known: %s)", key, strings.Join(toolNames, ", "))
					break
				}
				r.Tools[key], err = v.str(where)
			case "env":
				if !envNameRE.MatchString(key) {
					err = fmt.Errorf("%s: not a valid environment variable name", where)
					break
				}
				r.Env[key], err = v.str(where)
			default:
				err = fmt.Errorf("unknown table [%s]", table)
			}
			if err != nil {
				return nil, err
			}
		}
	}
	if v, ok := r.Tools["opencode"]; ok && v != opencodeVersion {
		return nil, fmt.Errorf("tools.opencode: this Farstar installs opencode %s; pin that version or leave the key out", opencodeVersion)
	}
	return r, nil
}

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ---------------------------------------------------------------------------
// A TOML subset: tables ([name]), key = value, comments, basic, literal and
// multi-line strings, integers, floats, booleans and arrays of those. Enough
// for a recipe; anything else is an error, never silently ignored.
// ---------------------------------------------------------------------------

type tomlKind int

const (
	tomlString tomlKind = iota
	tomlNumber
	tomlBool
	tomlArray
)

type tomlValue struct {
	kind tomlKind
	s    string
	n    float64
	b    bool
	arr  []tomlValue
}

func (v tomlValue) str(where string) (string, error) {
	if v.kind != tomlString {
		return "", fmt.Errorf("%s must be a string", where)
	}
	return v.s, nil
}

func (v tomlValue) num(where string) (float64, error) {
	if v.kind != tomlNumber {
		return 0, fmt.Errorf("%s must be a number", where)
	}
	return v.n, nil
}

func (v tomlValue) strs(where string) ([]string, error) {
	if v.kind != tomlArray {
		return nil, fmt.Errorf("%s must be an array of strings", where)
	}
	out := make([]string, 0, len(v.arr))
	for _, e := range v.arr {
		if e.kind != tomlString {
			return nil, fmt.Errorf("%s must be an array of strings", where)
		}
		out = append(out, e.s)
	}
	return out, nil
}

func (v tomlValue) ints(where string) ([]int, error) {
	if v.kind != tomlArray {
		return nil, fmt.Errorf("%s must be an array of integers", where)
	}
	out := make([]int, 0, len(v.arr))
	for _, e := range v.arr {
		if e.kind != tomlNumber || e.n != float64(int(e.n)) {
			return nil, fmt.Errorf("%s must be an array of integers", where)
		}
		out = append(out, int(e.n))
	}
	return out, nil
}

type tomlParser struct {
	src  string
	pos  int
	line int
}

func (p *tomlParser) errorf(format string, args ...any) error {
	return fmt.Errorf("line %d: %s", p.line, fmt.Sprintf(format, args...))
}

func (p *tomlParser) eof() bool { return p.pos >= len(p.src) }
func (p *tomlParser) peek() byte {
	if p.eof() {
		return 0
	}
	return p.src[p.pos]
}

// skip skips spaces and tabs, and with newlines also newlines and comments.
func (p *tomlParser) skip(newlines bool) {
	for !p.eof() {
		switch c := p.peek(); {
		case c == ' ' || c == '\t' || c == '\r':
			p.pos++
		case c == '#':
			for !p.eof() && p.peek() != '\n' {
				p.pos++
			}
		case c == '\n' && newlines:
			p.pos++
			p.line++
		default:
			return
		}
	}
}

func parseTOML(src string) (map[string]map[string]tomlValue, error) {
	p := &tomlParser{src: src, line: 1}
	doc := map[string]map[string]tomlValue{"": {}}
	table := ""
	for {
		p.skip(true)
		if p.eof() {
			return doc, nil
		}
		if p.peek() == '[' {
			p.pos++
			if p.peek() == '[' {
				return nil, p.errorf("arrays of tables are not supported")
			}
			end := strings.IndexByte(p.src[p.pos:], ']')
			if end < 0 {
				return nil, p.errorf("unterminated table header")
			}
			table = strings.TrimSpace(p.src[p.pos : p.pos+end])
			if !bareKeyRE.MatchString(table) {
				return nil, p.errorf("table name %q is not supported", table)
			}
			p.pos += end + 1
			if _, dup := doc[table]; dup {
				return nil, p.errorf("table [%s] is defined twice", table)
			}
			doc[table] = map[string]tomlValue{}
		} else {
			key, err := p.key()
			if err != nil {
				return nil, err
			}
			p.skip(false)
			if p.peek() != '=' {
				return nil, p.errorf("expected = after %q", key)
			}
			p.pos++
			p.skip(false)
			v, err := p.value()
			if err != nil {
				return nil, err
			}
			if _, dup := doc[table][key]; dup {
				return nil, p.errorf("key %q is defined twice", key)
			}
			doc[table][key] = v
		}
		p.skip(false)
		if !p.eof() && p.peek() != '\n' {
			return nil, p.errorf("unexpected %q at the end of the line", p.src[p.pos:min(len(p.src), p.pos+10)])
		}
	}
}

var bareKeyRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func (p *tomlParser) key() (string, error) {
	if c := p.peek(); c == '"' || c == '\'' {
		v, err := p.value()
		if err != nil {
			return "", err
		}
		return v.s, nil
	}
	start := p.pos
	for !p.eof() {
		c := p.peek()
		if c == '_' || c == '-' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			p.pos++
			continue
		}
		break
	}
	if p.pos == start {
		return "", p.errorf("expected a key")
	}
	if p.peek() == '.' {
		return "", p.errorf("dotted keys are not supported; use a [table]")
	}
	return p.src[start:p.pos], nil
}

func (p *tomlParser) value() (tomlValue, error) {
	switch {
	case strings.HasPrefix(p.src[p.pos:], `"""`):
		return p.multiline(`"""`, true)
	case strings.HasPrefix(p.src[p.pos:], `'''`):
		return p.multiline(`'''`, false)
	case p.peek() == '"':
		p.pos++
		var b strings.Builder
		for {
			if p.eof() || p.peek() == '\n' {
				return tomlValue{}, p.errorf("unterminated string")
			}
			c := p.peek()
			p.pos++
			if c == '"' {
				return tomlValue{kind: tomlString, s: b.String()}, nil
			}
			if c == '\\' {
				if err := p.escape(&b); err != nil {
					return tomlValue{}, err
				}
				continue
			}
			b.WriteByte(c)
		}
	case p.peek() == '\'':
		p.pos++
		end := strings.IndexAny(p.src[p.pos:], "'\n")
		if end < 0 || p.src[p.pos+end] != '\'' {
			return tomlValue{}, p.errorf("unterminated string")
		}
		s := p.src[p.pos : p.pos+end]
		p.pos += end + 1
		return tomlValue{kind: tomlString, s: s}, nil
	case p.peek() == '[':
		p.pos++
		out := tomlValue{kind: tomlArray}
		for {
			p.skip(true)
			if p.peek() == ']' {
				p.pos++
				return out, nil
			}
			v, err := p.value()
			if err != nil {
				return tomlValue{}, err
			}
			if v.kind == tomlArray {
				return tomlValue{}, p.errorf("nested arrays are not supported")
			}
			out.arr = append(out.arr, v)
			p.skip(true)
			switch p.peek() {
			case ',':
				p.pos++
			case ']':
			default:
				return tomlValue{}, p.errorf("expected , or ] in an array")
			}
		}
	}
	start := p.pos
	for !p.eof() {
		c := p.peek()
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '#' || c == ',' || c == ']' {
			break
		}
		p.pos++
	}
	word := p.src[start:p.pos]
	switch word {
	case "true", "false":
		return tomlValue{kind: tomlBool, b: word == "true"}, nil
	}
	n, err := strconv.ParseFloat(strings.ReplaceAll(word, "_", ""), 64)
	if err != nil || word == "" {
		return tomlValue{}, p.errorf("value %q is not supported: use a string, number, boolean or array", word)
	}
	return tomlValue{kind: tomlNumber, n: n}, nil
}

func (p *tomlParser) escape(b *strings.Builder) error {
	if p.eof() {
		return p.errorf("unterminated escape")
	}
	c := p.peek()
	p.pos++
	switch c {
	case 'n':
		b.WriteByte('\n')
	case 't':
		b.WriteByte('\t')
	case 'r':
		b.WriteByte('\r')
	case '"', '\\':
		b.WriteByte(c)
	default:
		return p.errorf("unsupported escape \\%c", c)
	}
	return nil
}

// multiline reads a """ or ”' string. A newline right after the opening
// quotes is dropped, as in TOML.
func (p *tomlParser) multiline(delim string, escapes bool) (tomlValue, error) {
	p.pos += 3
	if strings.HasPrefix(p.src[p.pos:], "\r\n") {
		p.pos += 2
		p.line++
	} else if p.peek() == '\n' {
		p.pos++
		p.line++
	}
	var b strings.Builder
	for {
		if p.eof() {
			return tomlValue{}, p.errorf("unterminated multi-line string")
		}
		if strings.HasPrefix(p.src[p.pos:], delim) {
			p.pos += 3
			return tomlValue{kind: tomlString, s: b.String()}, nil
		}
		c := p.peek()
		p.pos++
		if c == '\n' {
			p.line++
		}
		if c == '\\' && escapes {
			if err := p.escape(&b); err != nil {
				return tomlValue{}, err
			}
			continue
		}
		b.WriteByte(c)
	}
}

// sortedKeys returns a map's keys in order.
func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
