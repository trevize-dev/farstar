// Package tunnel carries multiplexed streams between an agent and a relay
// over one outbound WebSocket.
//
// The agent dials out, so the sandbox needs no inbound network access. Once
// connected, the relay opens streams to the agent (it is the HTTP client) and
// the agent serves them (it is the HTTP server).
package tunnel

import (
	"context"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

func config() *yamux.Config {
	c := yamux.DefaultConfig()
	c.EnableKeepAlive = true
	c.KeepAliveInterval = 15 * time.Second
	c.ConnectionWriteTimeout = 20 * time.Second
	c.MaxStreamWindowSize = 1 << 20
	c.LogOutput = io.Discard
	return c
}

// Dial connects to a relay and returns the agent side of the tunnel. The
// returned session is a net.Listener of streams opened by the relay.
func Dial(ctx context.Context, url string, header http.Header) (*yamux.Session, error) {
	c, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		return nil, err
	}
	return yamux.Server(netConn(c), config())
}

// Accept upgrades an HTTP request to the relay side of the tunnel. The caller
// must keep the HTTP handler alive until the session is closed.
func Accept(w http.ResponseWriter, r *http.Request) (*yamux.Session, error) {
	// Agents are not browsers, so there is no origin to check; the caller
	// authenticates the request before upgrading.
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return nil, err
	}
	return yamux.Client(netConn(c), config())
}

// Client wraps an established connection as the stream-opening side of a
// nested tunnel.
func Client(conn io.ReadWriteCloser) (*yamux.Session, error) { return yamux.Client(conn, config()) }

// Server wraps an established connection as the stream-accepting side of a
// nested tunnel.
func Server(conn io.ReadWriteCloser) (*yamux.Session, error) { return yamux.Server(conn, config()) }

func netConn(c *websocket.Conn) net.Conn {
	c.SetReadLimit(-1)
	return websocket.NetConn(context.Background(), c, websocket.MessageBinary)
}

// Pipe copies between a and b until both directions end, then closes both.
// When one side finishes sending (a clean EOF), the other side's write half
// is closed and the opposite direction keeps flowing, so a TCP half-close
// (a client that sends a request and shuts down writing, then reads the
// answer) is carried through. An error in either direction, or a side that
// cannot half-close, ends the whole exchange.
func Pipe(a, b io.ReadWriteCloser) {
	done := make(chan bool, 2)
	cp := func(dst io.ReadWriteCloser, src io.Reader) {
		_, err := io.Copy(dst, src)
		done <- err == nil && CloseWrite(dst)
	}
	go cp(a, b)
	go cp(b, a)
	if halfClosed := <-done; !halfClosed {
		_ = a.Close()
		_ = b.Close()
	}
	<-done
	_ = a.Close()
	_ = b.Close()
}

// CloseWrite closes the write half of c and reports whether it could: c has
// a CloseWrite method (TCP, Unix and TLS connections and wrappers that pass
// it on) or is a tunnel stream, whose Close only ends sending.
func CloseWrite(c io.Closer) bool {
	switch v := c.(type) {
	case interface{ CloseWrite() error }:
		return v.CloseWrite() == nil
	case *yamux.Stream:
		return v.Close() == nil
	}
	return false
}
