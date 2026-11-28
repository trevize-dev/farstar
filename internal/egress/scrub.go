package egress

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"io"
	"slices"
	"sort"
	"strings"
)

type replacement struct {
	from []byte
	to   []byte
}

// scrubber is a streaming reader that replaces every secret value with its
// placeholder. A value split across reads is still caught: only a tail that
// could be the start of a value is held back, so streams such as SSE are
// forwarded as soon as their bytes are known to be safe.
type scrubber struct {
	src     io.Reader
	repl    []replacement
	pending []byte // bytes read but not yet released
	out     []byte // released bytes not yet returned
	buf     []byte
	err     error
}

// minScrubLength is the shortest value scrubbed from responses. Shorter
// values would replace ordinary bytes everywhere; real credentials are far
// longer. Such values are still swapped into requests.
const minScrubLength = 8

// scrubValues returns what to scrub for secrets: each secret's current value
// and its retired values (earlier versions still in their grace period),
// all mapped to the secret's placeholder, longest first. A value shared by
// several secrets is scrubbed to the first one's placeholder. lower
// lowercases the values, for matching header names.
func scrubValues(secrets []Secret, lower bool) []replacement {
	seen := map[string]bool{}
	var repl []replacement
	add := func(v, ph string) {
		if lower {
			v = strings.ToLower(v)
		}
		if len(v) < minScrubLength || seen[v] {
			return
		}
		seen[v] = true
		repl = append(repl, replacement{from: []byte(v), to: []byte(ph)})
	}
	for _, s := range secrets {
		add(s.Value, s.Placeholder)
		for _, old := range s.Retired {
			add(old, s.Placeholder)
		}
	}
	sort.SliceStable(repl, func(i, j int) bool { return len(repl[i].from) > len(repl[j].from) })
	return repl
}

// newScrubber wraps src.
func newScrubber(src io.Reader, secrets []Secret) *scrubber {
	return &scrubber{src: src, repl: scrubValues(secrets, false), buf: make([]byte, 32*1024)}
}

// Read implements io.Reader.
func (s *scrubber) Read(p []byte) (int, error) {
	for len(s.out) == 0 {
		if s.err != nil {
			return 0, s.err
		}
		n, err := s.src.Read(s.buf)
		s.pending = append(s.pending, s.buf[:n]...)
		if err != nil {
			if err == io.EOF {
				s.process(true)
			} else {
				// Drop held bytes: they may be the start of a value.
				s.pending = nil
			}
			s.err = err
			continue
		}
		s.process(false)
	}
	n := copy(p, s.out)
	s.out = s.out[n:]
	if len(s.out) == 0 {
		s.out = nil
	}
	return n, nil
}

// process moves every byte of pending that is known to be safe to out.
//
// Values may be prefixes or substrings of one another (two secrets, or a
// secret and its own earlier version), so matching is not "first value
// wins": every occurrence of every value is found, overlapping occurrences
// are merged into one span, and each span is replaced as a whole (see
// replaceSpans). Without that, replacing a shorter value first would cut a
// longer one and leak its remainder.
//
// Before EOF, bytes are held back from cutoff on: the longest tail that is
// a proper prefix of some value, which a later read may complete. A span
// that reaches into that tail is held back whole, because a value starting
// inside the tail could still extend it; otherwise a shorter value matched
// at the end of a read would be released while a longer value it begins
// arrives in the next read.
func (s *scrubber) process(eof bool) {
	data := s.pending
	spans := findSpans(data, s.repl)
	release := len(data)
	if !eof {
		release = len(data) - s.partialSuffix(data)
		for _, sp := range spans {
			if sp.end > release {
				release = min(release, sp.start)
				break
			}
		}
	}
	var kept []span
	for _, sp := range spans {
		if sp.end <= release {
			kept = append(kept, sp)
		}
	}
	s.out = replaceSpans(s.out, data[:release], kept)
	s.pending = append([]byte(nil), data[release:]...)
}

// span is a run of data covered by one or more overlapping value matches.
type span struct {
	start, end int
	// to lists the placeholders of the values matched in the span, in
	// order of their first match, without repeats.
	to [][]byte
}

// findSpans finds every occurrence of every value in data, overlapping ones
// included, and merges overlapping occurrences into spans, in order.
func findSpans(data []byte, repl []replacement) []span {
	type match struct {
		start, end int
		to         []byte
	}
	var ms []match
	for _, r := range repl {
		for off := 0; ; {
			i := bytes.Index(data[off:], r.from)
			if i < 0 {
				break
			}
			ms = append(ms, match{off + i, off + i + len(r.from), r.to})
			off += i + 1
		}
	}
	if len(ms) == 0 {
		return nil
	}
	// By start; on a tie the longest first (repl is longest first and
	// the sort is stable).
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].start < ms[j].start })
	var out []span
	for _, m := range ms {
		// A match inside an earlier one (a value contained in a longer
		// value) adds nothing: the longer value's placeholder covers it.
		if n := len(out); n > 0 && m.end <= out[n-1].end {
			continue
		}
		if n := len(out); n > 0 && m.start < out[n-1].end {
			last := &out[n-1]
			last.end = max(last.end, m.end)
			if !slices.ContainsFunc(last.to, func(t []byte) bool { return bytes.Equal(t, m.to) }) {
				last.to = append(last.to, m.to)
			}
			continue
		}
		out = append(out, span{start: m.start, end: m.end, to: [][]byte{m.to}})
	}
	return out
}

// replaceSpans appends data to dst with each span replaced by its
// placeholders. Spans must lie within data.
func replaceSpans(dst, data []byte, spans []span) []byte {
	pos := 0
	for _, sp := range spans {
		dst = append(dst, data[pos:sp.start]...)
		for _, t := range sp.to {
			dst = append(dst, t...)
		}
		pos = sp.end
	}
	return append(dst, data[pos:]...)
}

// scrubText replaces every value in v (see process for how overlapping
// values are handled).
func scrubText(v string, repl []replacement) string {
	if len(repl) == 0 {
		return v
	}
	data := []byte(v)
	spans := findSpans(data, repl)
	if len(spans) == 0 {
		return v
	}
	return string(replaceSpans(nil, data, spans))
}

// partialSuffix returns the length of the longest suffix of data that is a
// proper prefix of some value.
func (s *scrubber) partialSuffix(data []byte) int {
	longest := 0
	for _, r := range s.repl {
		maxL := min(len(r.from)-1, len(data))
		first := r.from[0]
		for start := len(data) - maxL; start < len(data); start++ {
			if data[start] != first {
				continue
			}
			if bytes.HasPrefix(r.from, data[start:]) {
				if l := len(data) - start; l > longest {
					longest = l
				}
				break // earliest start is the longest suffix for this value
			}
		}
	}
	return longest
}

// scrubBody chooses how to scrub a response body with the given
// Content-Encoding. It returns the new body, whether the body was decoded
// (so Content-Encoding must be dropped) and, when the coding is not
// supported, that coding: such bodies are passed through unscrubbed.
//
// contentEncodings are all Content-Encoding header lines: a response may
// carry several, and a client applies every one, so deciding by the first
// line alone would let "identity" + "gzip" slip a compressed value past the
// scrubber. Empty and identity entries are dropped; exactly one gzip,
// x-gzip or deflate is decoded; none is scanned as-is; anything else,
// including several codings, is unsupported.
func scrubBody(body io.ReadCloser, contentEncodings []string, secrets []Secret) (io.ReadCloser, bool, string) {
	codings := effectiveCodings(contentEncodings)
	switch {
	case len(codings) == 0:
		return readCloser{newScrubber(body, secrets), body}, false, ""
	case len(codings) == 1 && (codings[0] == "gzip" || codings[0] == "x-gzip" || codings[0] == "deflate"):
		dec := &lazyDecoder{src: body, coding: codings[0]}
		return readCloser{newScrubber(dec, secrets), body}, true, ""
	default:
		return body, false, strings.Join(codings, ", ")
	}
}

// effectiveCodings flattens Content-Encoding lines into lowercase codings,
// without empty and identity entries.
func effectiveCodings(lines []string) []string {
	var out []string
	for _, line := range lines {
		for _, part := range strings.Split(line, ",") {
			c := strings.ToLower(strings.TrimSpace(part))
			if c != "" && c != "identity" {
				out = append(out, c)
			}
		}
	}
	return out
}

type readCloser struct {
	io.Reader
	io.Closer
}

// lazyDecoder builds the decompressor on the first Read, so that setting up
// the response does not block on the first body bytes.
type lazyDecoder struct {
	src    io.Reader
	coding string
	r      io.Reader
	err    error
}

func (d *lazyDecoder) Read(p []byte) (int, error) {
	if d.err != nil {
		return 0, d.err
	}
	if d.r == nil {
		switch d.coding {
		case "gzip", "x-gzip":
			zr, err := gzip.NewReader(d.src)
			if err != nil {
				d.err = err
				return 0, err
			}
			d.r = zr
		default:
			// HTTP "deflate" is zlib-wrapped, but some servers send raw
			// DEFLATE. Peek at the zlib header to tell them apart.
			br := bufio.NewReader(d.src)
			head, err := br.Peek(2)
			if err != nil && len(head) < 2 {
				d.err = err
				return 0, err
			}
			if head[0]&0x0f == 8 && (uint16(head[0])<<8|uint16(head[1]))%31 == 0 {
				zr, err := zlib.NewReader(br)
				if err != nil {
					d.err = err
					return 0, err
				}
				d.r = zr
			} else {
				d.r = flate.NewReader(br)
			}
		}
	}
	n, err := d.r.Read(p)
	if err != nil {
		d.err = err
	}
	return n, err
}
