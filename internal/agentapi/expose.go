package agentapi

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"github.com/hashicorp/yamux"

	"farstar.sh/farstar/internal/tunnel"
)

// Exposure is a service on this machine made reachable inside a sandbox.
type Exposure struct {
	sess *yamux.Session
}

// Expose asks the sandbox to listen on 127.0.0.1:sandboxPort and send every
// connection made there to this client. It needs the ports scope. The port is
// open in the sandbox once Expose returns; call Serve to answer connections.
func (c *Client) Expose(ctx context.Context, sandboxPort int) (*Exposure, error) {
	u := c.RelayURL + "/v1/sandboxes/" + url.PathEscape(c.Sandbox) + "/reverse?port=" + strconv.Itoa(sandboxPort)
	sess, err := tunnel.Dial(ctx, u, http.Header{"Authorization": {"Bearer " + c.Token}})
	if err != nil {
		return nil, err
	}
	return &Exposure{sess: sess}, nil
}

// Serve forwards each sandbox connection to localAddr, such as
// "127.0.0.1:5432", until the exposure is closed or the relay drops it.
func (e *Exposure) Serve(localAddr string) error {
	for {
		st, err := e.sess.Accept()
		if err != nil {
			return err
		}
		go func() {
			local, err := net.Dial("tcp", localAddr)
			if err != nil {
				st.Close()
				return
			}
			tunnel.Pipe(st, local)
		}()
	}
}

// Close stops the exposure; the sandbox port closes with it.
func (e *Exposure) Close() error { return e.sess.Close() }
