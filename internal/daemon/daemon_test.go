package daemon

import (
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"lanatt/internal/claims"
)

type chanListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newChanListener() *chanListener {
	return &chanListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return &net.UnixAddr{Name: "test", Net: "unix"} }

func TestServeWaitsForInFlightConnections(t *testing.T) {
	s := reserveServer(t)
	s.conns = make(chan struct{}, 1)
	ln := newChanListener()

	done := make(chan error, 1)
	go func() { done <- s.Serve(ln) }()

	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	ln.conns <- serverConn
	_ = ln.Close()

	// The synchronous pipe blocks serveConn on writing its response until the client reads.
	select {
	case err := <-done:
		t.Fatalf("Serve returned while connection was still in flight: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	if _, err := io.ReadAll(clientConn); err != nil {
		t.Fatalf("read response: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Serve did not return after in-flight connection finished")
	}
}

func TestDetachCleansUpAfterDirSyncError(t *testing.T) {
	s, _, removed := heldServer(t, heldClaim("c1", "tok1"))
	s.saveState = func(string, claims.State) error {
		return fmt.Errorf("%w: injected", claims.ErrDirSync)
	}
	if err := s.detach(1000, "c1"); err != nil {
		t.Fatalf("detach returned error on post-rename dir sync failure: %v", err)
	}
	if len(s.state.Claims) != 0 {
		t.Fatalf("claims not updated in memory: %v", s.state.Claims)
	}
	if !s.degraded {
		t.Fatal("server not marked degraded after dir sync failure")
	}
	if !slices.Equal(*removed, []string{"tok1"}) || s.held[1] != nil {
		t.Fatalf("removed=%v held=%v", *removed, s.held)
	}
}

func TestDetachKeepsStateOnPreRenameSaveError(t *testing.T) {
	s, _, removed := heldServer(t, heldClaim("c1", "tok1"))
	s.saveState = func(string, claims.State) error {
		return errors.New("disk full")
	}
	if err := s.detach(1000, "c1"); err == nil {
		t.Fatal("detach succeeded despite pre-rename save error")
	}
	if len(s.state.Claims) != 1 {
		t.Fatalf("claims dropped despite failed save: %v", s.state.Claims)
	}
	if len(*removed) != 0 || s.held[1] == nil {
		t.Fatalf("device cleaned up despite failed save: removed=%v held=%v", *removed, s.held)
	}
}
