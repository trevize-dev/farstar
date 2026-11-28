package tunnel

import (
	"io"
	"net"
	"testing"
	"time"
)

// TestPipeHalfClose sends a request, closes the sending half and still gets
// the answer, through a tunnel stream on one side and TCP on the other.
func TestPipeHalfClose(t *testing.T) {
	// A server that answers once it has read the whole request.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		req, _ := io.ReadAll(c)
		_, _ = c.Write(append([]byte("got "), req...))
	}()

	left, right := net.Pipe()
	client, err := Client(left)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := Server(right)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	go func() {
		st, err := server.Accept()
		if err != nil {
			return
		}
		target, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			st.Close()
			return
		}
		Pipe(st, target)
	}()

	st, err := client.Open()
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := st.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	if !CloseWrite(st) {
		t.Fatal("a stream cannot be half-closed")
	}
	got, err := io.ReadAll(st)
	if err != nil || string(got) != "got ping" {
		t.Fatalf("answer after half-close = %q, %v", got, err)
	}
}
