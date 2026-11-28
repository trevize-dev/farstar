package egress

import (
	"bufio"
	"bytes"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
)

// liveSet tracks hijacked client connections (MITM tunnels) so
// shutdown can wait for them and close them.
type liveSet struct {
	mu sync.Mutex
	m  map[*trackedConn]struct{}
}

// track adds c to the set. onClose, if not nil, runs once when c is closed.
func (s *liveSet) track(c net.Conn, onClose func()) *trackedConn {
	tc := &trackedConn{Conn: c, set: s, onClose: onClose}
	s.mu.Lock()
	s.m[tc] = struct{}{}
	s.mu.Unlock()
	return tc
}

func (s *liveSet) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

func (s *liveSet) closeAll() {
	s.mu.Lock()
	conns := make([]*trackedConn, 0, len(s.m))
	for c := range s.m {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// trackedConn removes itself from its set when closed.
type trackedConn struct {
	net.Conn
	set     *liveSet
	onClose func()
	once    sync.Once
}

func (c *trackedConn) Close() error {
	c.once.Do(func() {
		c.set.mu.Lock()
		delete(c.set.m, c)
		c.set.mu.Unlock()
		if c.onClose != nil {
			c.onClose()
		}
	})
	return c.Conn.Close()
}

// CloseWrite half-closes the underlying connection when it supports it.
func (c *trackedConn) CloseWrite() error {
	type closeWriter interface{ CloseWrite() error }
	if cw, ok := c.Conn.(closeWriter); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}

// withBuffered returns c, replaying bytes the HTTP server already buffered
// after the CONNECT request (a client may send its ClientHello at once).
func withBuffered(c net.Conn, br *bufio.Reader) net.Conn {
	n := br.Buffered()
	if n == 0 {
		return c
	}
	prefix, _ := br.Peek(n)
	return &replayConn{Conn: c, r: io.MultiReader(bytes.NewReader(append([]byte(nil), prefix...)), c)}
}

// replayConn is a net.Conn whose first reads return bytes already consumed
// from the underlying connection.
type replayConn struct {
	net.Conn
	r io.Reader
}

func (c *replayConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// CloseWrite half-closes the underlying connection when it supports it.
func (c *replayConn) CloseWrite() error {
	type closeWriter interface{ CloseWrite() error }
	if cw, ok := c.Conn.(closeWriter); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}

// meteredConn tells the proxy's Meter about every byte read and written.
type meteredConn struct {
	net.Conn
	tenant string
	meter  func(tenant string, n int64)
}

// metered wraps c so its traffic is counted, when the proxy has a Meter.
func (p *Proxy) metered(c net.Conn, tenant string) net.Conn {
	if p.cfg.Meter == nil || tenant == "" {
		return c
	}
	return &meteredConn{Conn: c, tenant: tenant, meter: p.cfg.Meter}
}

func (c *meteredConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.meter(c.tenant, int64(n))
	}
	return n, err
}

func (c *meteredConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if n > 0 {
		c.meter(c.tenant, int64(n))
	}
	return n, err
}

// CloseWrite half-closes the underlying connection when it supports it.
func (c *meteredConn) CloseWrite() error {
	type closeWriter interface{ CloseWrite() error }
	if cw, ok := c.Conn.(closeWriter); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}

// chanListener hands already-handshaken MITM connections to http.Server.
type chanListener struct {
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
}

func newChanListener() *chanListener {
	return &chanListener{ch: make(chan net.Conn), done: make(chan struct{})}
}

func (l *chanListener) push(c net.Conn) bool {
	select {
	case l.ch <- c:
		return true
	case <-l.done:
		return false
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return chanAddr{} }

type chanAddr struct{}

func (chanAddr) Network() string { return "mitm" }
func (chanAddr) String() string  { return "mitm" }

// slogWriter routes net/http's internal error log to slog at debug level.
// Those messages carry no header values.
type slogWriter struct{ logger *slog.Logger }

func (w *slogWriter) Write(p []byte) (int, error) {
	w.logger.Debug(strings.TrimSpace(string(p)), "component", "http")
	return len(p), nil
}
