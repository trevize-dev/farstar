package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"farstar.sh/farstar/internal/token"
)

func TestHealthcheckRejectsInvalidModes(t *testing.T) {
	t.Setenv("FARSTAR_MODES", "control,bogus")
	err := healthcheck(context.Background())
	if err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("healthcheck = %v, want an error naming the bad mode", err)
	}
	t.Setenv("FARSTAR_MODES", " , ")
	if err := healthcheck(context.Background()); err == nil {
		t.Fatal("healthcheck with no modes succeeded")
	}
}

func TestCloseServicesReverseOrder(t *testing.T) {
	var order []string
	svc := func(name string) service { return service{name: name, close: func() { order = append(order, name) }} }
	closeServices([]service{svc("relay"), svc("control"), {name: "nothing"}, svc("egress")})
	if !slices.Equal(order, []string{"egress", "control", "relay"}) {
		t.Fatalf("close order = %v", order)
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func relayEnv(t *testing.T, addr string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FARSTAR_MODES", "relay")
	t.Setenv("FARSTAR_SIGNING_KEY", "")
	t.Setenv("FARSTAR_VERIFY_KEY", token.EncodeKey(pub))
	t.Setenv("FARSTAR_DATABASE_URL", "")
	t.Setenv("FARSTAR_RELAY_PEER_DNS", "")
	t.Setenv("FARSTAR_RELAY_ADDR", addr)
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestRunServerReleasesListenersOnBindFailure(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	free := freeAddr(t)
	relayEnv(t, free+","+busy.Addr().String())

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := runServer(ctx, quietLogger()); err == nil {
		t.Fatal("runServer succeeded with an address in use")
	}
	// The listener that was bound before the failure is closed again.
	ln, err := net.Listen("tcp", free)
	if err != nil {
		t.Fatalf("the first address is still held after the failed start: %v", err)
	}
	ln.Close()
}

func TestRunServerServesAndShutsDown(t *testing.T) {
	addr := freeAddr(t)
	relayEnv(t, addr)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runServer(ctx, quietLogger()) }()

	var ok atomic.Bool
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ok.Store(true)
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ok.Load() {
		t.Fatal("relay never became healthy")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServer = %v", err)
		}
	case <-time.After(shutdownTimeout + 5*time.Second):
		t.Fatal("runServer did not return after cancel")
	}
	if _, err := http.Get("http://" + addr + "/healthz"); err == nil {
		t.Fatal("still serving after shutdown")
	}
}

// TestRunServerAllModesShutdown runs control, relay and egress in one process
// on a real Postgres and stops it: the control plane's loops and the egress
// proxy must be done with the shared database before it closes.
func TestRunServerAllModesShutdown(t *testing.T) {
	dbURL := os.Getenv("FARSTAR_TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("FARSTAR_TEST_DATABASE_URL is not set")
	}
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	control, relayAddr, egressAddr := freeAddr(t), freeAddr(t), freeAddr(t)
	t.Setenv("FARSTAR_MODES", "control,relay,egress")
	t.Setenv("FARSTAR_SIGNING_KEY", token.EncodeKey(priv.Seed()))
	t.Setenv("FARSTAR_VERIFY_KEY", "")
	t.Setenv("FARSTAR_DATABASE_URL", dbURL)
	t.Setenv("FARSTAR_ENCRYPTION_KEYS", "k1:"+base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("FARSTAR_ENCRYPTION_KEY", "")
	t.Setenv("FARSTAR_RELAY_PUBLIC_URL", "http://"+relayAddr)
	t.Setenv("FARSTAR_RELAY_PEER_DNS", "")
	t.Setenv("FARSTAR_CONTROL_ADDR", control)
	t.Setenv("FARSTAR_RELAY_ADDR", relayAddr)
	t.Setenv("FARSTAR_EGRESS_ADDR", egressAddr)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runServer(ctx, quietLogger()) }()
	deadline := time.Now().Add(20 * time.Second)
	for _, addr := range []string{control, relayAddr, egressAddr} {
		for {
			resp, err := http.Get("http://" + addr + "/healthz")
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					break
				}
			}
			if time.Now().After(deadline) {
				cancel()
				t.Fatalf("%s never became healthy (%v)", addr, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	// Let the reconciler loops run a pass or two.
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServer = %v", err)
		}
	case <-time.After(shutdownTimeout + 5*time.Second):
		t.Fatal("runServer did not return after cancel")
	}
}
