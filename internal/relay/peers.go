package relay

import (
	"context"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"time"

	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/tunnel"
)

// hopHeader marks a request another replica already forwarded, so replicas
// never forward to each other in a loop.
const hopHeader = "Farstar-Relay-Hop"

const peerCacheTTL = 30 * time.Second

type peerEntry struct {
	url     string
	expires time.Time
}

type hopTransport struct{ base http.RoundTripper }

func (t hopTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set(hopHeader, "1")
	return t.base.RoundTrip(req)
}

// peerFor returns the replica holding the sandbox's tunnel, or "" when the
// request should be handled here: the tunnel is local, there are no peers,
// another replica already forwarded the request, or no replica has it.
func (r *Relay) peerFor(req *http.Request, sandbox, tok string) string {
	if r.cfg.Peers == nil || req.Header.Get(hopHeader) != "" || r.Status(sandbox).Connected {
		return ""
	}
	r.peerMu.Lock()
	if e, ok := r.peerCache[sandbox]; ok && r.cfg.Now().Before(e.expires) {
		r.peerMu.Unlock()
		return e.url
	}
	r.peerMu.Unlock()

	peers := r.cfg.Peers(req.Context())
	if len(peers) == 0 {
		return ""
	}
	// Ask every replica at once; the caller's own token authorizes the
	// question, so replicas need no shared secret.
	ctx, cancel := context.WithTimeout(req.Context(), 2*time.Second)
	defer cancel()
	hc := &http.Client{Transport: hopTransport{r.peerTransport}}
	found := make(chan string, len(peers))
	for _, p := range peers {
		go func() {
			c := agentapi.Client{RelayURL: p, Sandbox: sandbox, Token: tok, HTTP: hc}
			if st, err := c.Status(ctx); err == nil && st.Connected {
				found <- p
				return
			}
			found <- ""
		}()
	}
	for range peers {
		if p := <-found; p != "" {
			r.peerMu.Lock()
			r.peerCache[sandbox] = peerEntry{url: p, expires: r.cfg.Now().Add(peerCacheTTL)}
			r.peerMu.Unlock()
			return p
		}
	}
	return ""
}

func (r *Relay) forgetPeer(sandbox string) {
	r.peerMu.Lock()
	delete(r.peerCache, sandbox)
	r.peerMu.Unlock()
}

// forwardToPeer proxies the request unchanged to another replica.
func (r *Relay) forwardToPeer(w http.ResponseWriter, req *http.Request, sandbox, peer string) {
	u, err := url.Parse(peer)
	if err != nil {
		writeError(w, http.StatusBadGateway, "bad relay peer address")
		return
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = u.Scheme
			pr.Out.URL.Host = u.Host
			pr.Out.Host = pr.In.Host // preview routing depends on it
			pr.Out.Header.Set(hopHeader, "1")
			if v := pr.In.Header.Get("X-Forwarded-Proto"); v != "" {
				pr.Out.Header.Set("X-Forwarded-Proto", v)
			} else if pr.In.TLS != nil {
				pr.Out.Header.Set("X-Forwarded-Proto", "https")
			}
		},
		Transport:     r.peerTransport,
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusServiceUnavailable {
				r.forgetPeer(sandbox) // the agent moved; look again next time
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			r.forgetPeer(sandbox)
			writeError(w, http.StatusBadGateway, "relay peer unreachable: "+err.Error())
		},
	}
	rp.ServeHTTP(w, req)
}

// serveReverse lets a client expose a service on its own machine inside the
// sandbox. The agent listens on the sandbox port; each connection made there
// travels agent -> relay -> client, where the client dials its local service.
func (r *Relay) serveReverse(w http.ResponseWriter, req *http.Request, sandbox string) {
	port, err := strconv.Atoi(req.URL.Query().Get("port"))
	if err != nil || port < 1 || port > 65535 {
		writeError(w, http.StatusBadRequest, "port must be 1-65535")
		return
	}
	conn, err := r.upgrade(sandbox, "/v1/listen?port="+strconv.Itoa(port))
	if err != nil {
		code := http.StatusBadGateway
		if ae, ok := err.(*agentError); ok {
			code = ae.code
		} else if err == errNotConnected {
			code = http.StatusServiceUnavailable
		}
		writeError(w, code, err.Error())
		return
	}
	agentSide, err := tunnel.Server(conn)
	if err != nil {
		conn.Close()
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	defer agentSide.Close()
	clientSide, err := tunnel.Accept(w, req)
	if err != nil {
		return
	}
	defer clientSide.Close()
	go func() {
		<-clientSide.CloseChan()
		agentSide.Close() // the agent stops listening when the client leaves
	}()
	for {
		st, err := agentSide.Accept()
		if err != nil {
			return
		}
		out, err := clientSide.Open()
		if err != nil {
			st.Close()
			return
		}
		go tunnel.Pipe(st, out)
	}
}

// Close drops every agent tunnel. Agents reconnect on their own, to another
// replica if this one is going away.
func (r *Relay) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, classes := range r.sessions {
		for _, s := range classes {
			_ = s.Close()
		}
	}
}
