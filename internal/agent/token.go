package agent

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/token"
)

// ReauthPath is the request an agent sends on a stream it opens to the relay
// to re-authenticate a live tunnel with a new token:
//
//	POST /v1/reauth
//	Authorization: Bearer <new agent token>
//
// The relay answers 204 and keeps the tunnel open until the new token
// expires, or 401 and leaves the tunnel as it was.
const ReauthPath = "/v1/reauth"

// reauthTimeout bounds one re-authentication exchange.
const reauthTimeout = 10 * time.Second

// state is what a running agent shares between its relay connections and its
// HTTP API: the token to dial with and the tunnels that are up.
type state struct {
	log *slog.Logger

	mu      sync.Mutex
	token   string
	tunnels map[string]*yamux.Session // class -> live tunnel
	// replacing serializes token replacements.
	replacing sync.Mutex
}

func newState(tok string, log *slog.Logger) *state {
	return &state{log: log, token: tok, tunnels: map[string]*yamux.Session{}}
}

func (s *state) currentToken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

func (s *state) addTunnel(class string, sess *yamux.Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tunnels[class] = sess
}

func (s *state) removeTunnel(class string, sess *yamux.Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tunnels[class] == sess {
		delete(s.tunnels, class)
	}
}

func (s *state) liveTunnels() map[string]*yamux.Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]*yamux.Session, len(s.tunnels))
	for class, sess := range s.tunnels {
		if !sess.IsClosed() {
			out[class] = sess
		}
	}
	return out
}

// unverifiedClaims reads the claims of a token without checking its
// signature. The agent has no key to check with; it only uses the claims to
// refuse a token that is obviously not its own. The relay is what verifies.
func unverifiedClaims(tok string) (token.Claims, error) {
	var c token.Claims
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return c, token.ErrMalformed
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(payload, &c) != nil {
		return c, token.ErrMalformed
	}
	return c, nil
}

// reauthResult is the relay's answer to a re-authentication.
type reauthResult int

const (
	// reauthAccepted: the tunnel now lives until the new token expires.
	reauthAccepted reauthResult = iota
	// reauthRejected: the relay verified the token and refused it.
	reauthRejected
	// reauthUnknown: no answer, for example from a relay that predates
	// re-authentication. The tunnel ends when its old token expires and the
	// agent then reconnects with the new one.
	reauthUnknown
)

// reauth re-authenticates one live tunnel with tok.
func reauth(sess *yamux.Session, tok string) reauthResult {
	st, err := sess.Open()
	if err != nil {
		return reauthUnknown
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(reauthTimeout))
	req, err := http.NewRequest(http.MethodPost, "http://relay"+ReauthPath, nil)
	if err != nil {
		return reauthUnknown
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if err := req.Write(st); err != nil {
		return reauthUnknown
	}
	resp, err := http.ReadResponse(bufio.NewReader(st), req)
	if err != nil {
		return reauthUnknown
	}
	resp.Body.Close()
	switch {
	case resp.StatusCode/100 == 2:
		return reauthAccepted
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return reauthRejected
	}
	return reauthUnknown
}

// errTokenRejected means a relay refused the new token.
var errTokenRejected = errors.New("the relay rejected the new token")

// replace makes tok the agent's token. Every live tunnel is re-authenticated
// with it first, which both keeps the tunnels open past the old token's
// expiry and has the relay verify the token: the agent adopts nothing a
// relay it is connected to refuses.
func (s *state) replace(tok string) (agentapi.TokenResponse, error) {
	var out agentapi.TokenResponse
	next, err := unverifiedClaims(tok)
	if err != nil {
		return out, errors.New("the new token is malformed")
	}
	cur, _ := unverifiedClaims(s.currentToken())
	switch {
	case next.Sandbox == "" || next.Sandbox != cur.Sandbox:
		return out, errors.New("the new token is for another sandbox")
	case !next.Has(token.ScopeAgent):
		return out, errors.New("the new token lacks the agent scope")
	case time.Now().Unix() >= next.Expires:
		return out, errors.New("the new token has expired")
	}

	s.replacing.Lock()
	defer s.replacing.Unlock()
	for class, sess := range s.liveTunnels() {
		switch reauth(sess, tok) {
		case reauthAccepted:
			out.Tunnels++
		case reauthRejected:
			return out, errTokenRejected
		case reauthUnknown:
			s.log.Warn("could not re-authenticate tunnel; it will reconnect with the new token when the old one expires", "class", class)
		}
	}
	s.mu.Lock()
	s.token = tok
	s.mu.Unlock()
	out.ExpiresAt = time.Unix(next.Expires, 0).UTC()
	s.log.Info("agent token replaced", "expires_at", out.ExpiresAt, "tunnels", out.Tunnels)
	return out, nil
}

// replaceToken serves PUT /v1/token. The relay only forwards the request for
// a caller holding an agent-scope token for this sandbox.
func (h *handler) replaceToken(w http.ResponseWriter, r *http.Request) {
	if h.state == nil {
		writeError(w, http.StatusNotImplemented, "this agent has no relay connection to re-authenticate")
		return
	}
	var req agentapi.TokenRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.Token == "" {
		writeError(w, http.StatusBadRequest, "a token is required")
		return
	}
	res, err := h.state.replace(req.Token)
	switch {
	case errors.Is(err, errTokenRejected):
		writeError(w, http.StatusForbidden, err.Error())
	case err != nil:
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		writeJSON(w, http.StatusOK, res)
	}
}
