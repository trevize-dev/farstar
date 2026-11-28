package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	farstarv1 "farstar.sh/farstar/gen/farstar/v1"
)

type sshLoginResult struct {
	OK         bool   `json:"ok"`
	SSH        string `json:"ssh"`
	APIURL     string `json:"api_url"`
	ConfigPath string `json:"config_path"`
	Verified   bool   `json:"verified"`
}

// loginSSH logs in to the local server of another machine: it reads that
// server's credentials over SSH and saves a login that reaches it through
// the tunnel.
func (a *app) loginSSH(ctx context.Context, target, remoteBin string, noVerify bool) error {
	if err := validSSHTarget(target); err != nil {
		return err
	}
	if remoteBin == "" || strings.ContainsAny(remoteBin, " \t\n'\"`$;&|<>\\") {
		return usagef("--remote-farstar must be a plain command or path, got %q", remoteBin)
	}
	if a.flagURL != "" {
		return usagef("--ssh and --api-url cannot be combined: the API URL is read from the remote server")
	}
	t, err := a.tunnel(target)
	if err != nil {
		return err
	}
	// Non-interactive SSH sessions often lack ~/.local/bin on PATH, which is
	// where the install script puts farstar.
	remote := `exec sh -c 'PATH="$HOME/.local/bin:/usr/local/bin:$PATH"; exec ` + remoteBin + ` local credentials --json'`
	out, err := t.run(ctx, remote)
	if err != nil {
		return &cliError{
			code: "unavailable",
			msg:  fmt.Sprintf("cannot read the Farstar credentials on %s: %v", target, err),
			hint: "set the machine up with 'curl -fsSL https://farstar.sh/install | sh -s -- --serve' (see docs/your-own-machine.md)",
			exit: exitError,
		}
	}
	var creds localCredentials
	if err := json.Unmarshal(out, &creds); err != nil || creds.APIURL == "" || !strings.HasPrefix(creds.APIKey, "fsk_") {
		return failf("error", "%s printed unexpected credentials; is farstar there up to date?", target)
	}
	if err := validateAPIURL(creds.APIURL); err != nil {
		return err
	}
	var through []string
	if creds.RelayURL != "" {
		if err := validateAPIURL(creds.RelayURL); err != nil {
			return failf("error", "%s reported an invalid relay URL %q", target, creds.RelayURL)
		}
		through = append(through, hostPort(creds.RelayURL))
	}
	s := settings{apiURL: creds.APIURL, apiKey: creds.APIKey, urlSource: "config", keySource: "config", ssh: target, tunnel: through}
	if !noVerify {
		if err := a.useTransport(s); err != nil {
			return err
		}
		if _, err := newAPI(a.http, s).connections.ListProviders(ctx, connect.NewRequest(&farstarv1.ListProvidersRequest{})); err != nil {
			ce := classify(err)
			ce.msg = "login failed, nothing was saved: " + ce.msg
			if ce.hint == "" {
				ce.hint = "is the server running there? check with: ssh " + target + " farstar local status"
			}
			return ce
		}
	}
	path, err := saveConfig(fileConfig{APIURL: creds.APIURL, APIKey: creds.APIKey, SSH: target, Tunnel: through})
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(sshLoginResult{OK: true, SSH: target, APIURL: creds.APIURL, ConfigPath: path, Verified: !noVerify})
	}
	fmt.Fprintf(a.stdout, "Logged in to the Farstar server on %s (through SSH)\nSaved to %s\n", target, path)
	return nil
}
