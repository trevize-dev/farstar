package local

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Docker is what local mode knows about the Docker daemon on this machine.
type Docker struct {
	Available bool
	// OS is the daemon's OSType, normally "linux".
	OS string
	// BridgeGateway is the address of the host on Docker's default bridge
	// network, when it is an address of this machine (native Docker on
	// Linux). It is empty for Docker Desktop and OrbStack, whose bridge
	// lives in a VM.
	BridgeGateway string
	// Reason says why Docker is not available.
	Reason string
}

// DetectDocker asks the docker CLI, with a short deadline so a hung daemon
// cannot hold up the start.
func DetectDocker(ctx context.Context) Docker {
	if _, err := exec.LookPath("docker"); err != nil {
		return Docker{Reason: "the docker CLI is not on PATH"}
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.OSType}}").Output()
	if err != nil {
		reason := "the Docker daemon is not reachable"
		if ctx.Err() != nil {
			reason = "the Docker daemon did not answer within 8s"
		}
		return Docker{Reason: reason}
	}
	d := Docker{Available: true, OS: strings.TrimSpace(string(out))}
	out, err = exec.CommandContext(ctx, "docker", "network", "inspect", "bridge", "--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}").Output()
	if err == nil {
		for _, gw := range strings.Fields(string(bytes.TrimSpace(out))) {
			if ip := net.ParseIP(gw); ip != nil && ip.To4() != nil && isLocalAddress(ip) {
				d.BridgeGateway = ip.String()
				break
			}
		}
	}
	return d
}

func isLocalAddress(ip net.IP) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// dockerHostName is how a container on Docker Desktop or OrbStack reaches
// the host's loopback. The docker driver adds it to every container
// (--add-host host.docker.internal:host-gateway).
const dockerHostName = "host.docker.internal"

// netPlan is what listens where.
//
// The control plane and Postgres only ever listen on 127.0.0.1. The relay
// and the egress proxy listen on 127.0.0.1 too, plus, with native Docker on
// Linux, on the Docker bridge address (such as 172.17.0.1) so containers can
// reach them. That address is not routed from outside the machine.
type netPlan struct {
	controlListen []string
	relayListen   []string
	egressListen  []string
	relayPublic   string
	egressPublic  string
	// rewriteHost is a host name this machine cannot resolve itself but
	// sandboxes use for it (host.docker.internal); the server process dials
	// it on loopback.
	rewriteHost string
}

func planNetwork(goos string, st State, d Docker) netPlan {
	lo := func(port int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) }
	p := netPlan{
		controlListen: []string{lo(st.ControlPort)},
		relayListen:   []string{lo(st.RelayPort)},
		egressListen:  []string{lo(st.EgressPort)},
	}
	host := "127.0.0.1"
	switch {
	case d.Available && goos == "linux" && d.BridgeGateway != "":
		host = d.BridgeGateway
		p.relayListen = append(p.relayListen, net.JoinHostPort(host, strconv.Itoa(st.RelayPort)))
		p.egressListen = append(p.egressListen, net.JoinHostPort(host, strconv.Itoa(st.EgressPort)))
	case d.Available:
		// Docker Desktop and OrbStack forward host.docker.internal to the
		// host's loopback, so loopback listeners are enough.
		host = dockerHostName
		p.rewriteHost = dockerHostName
	}
	p.relayPublic = "http://" + net.JoinHostPort(host, strconv.Itoa(st.RelayPort))
	p.egressPublic = "http://" + net.JoinHostPort(host, strconv.Itoa(st.EgressPort))
	return p
}

// RewriteDial returns a DialContext that sends connections for host (any
// port) to 127.0.0.1 and everything else to next.
func RewriteDial(host string, next func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if h, port, err := net.SplitHostPort(addr); err == nil && strings.EqualFold(h, host) {
			addr = net.JoinHostPort("127.0.0.1", port)
		}
		return next(ctx, network, addr)
	}
}

// installRewrite makes every client in this process that uses
// http.DefaultTransport (the control plane's relay client among them) reach
// host on loopback.
func installRewrite(host string) {
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok || host == "" {
		return
	}
	next := t.DialContext
	if next == nil {
		next = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	t.DialContext = RewriteDial(host, next)
}
