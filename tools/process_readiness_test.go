package tools

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

// Instrumented helpers initialize the imported catalog before entering a test.
// Startup has its own bound; parents arm operation watchdogs before sending go.
const testChildStartupTimeout = 30 * time.Second

const testChildReadyAddress = "SOL_TEST_READY_ADDRESS"

type testChildReadiness struct {
	conn net.Conn
	err  error
}

func listenTestChild(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	return listener
}

func acceptTestChild(ctx context.Context, listener net.Listener) <-chan testChildReadiness {
	ready := make(chan testChildReadiness, 1)
	go func() {
		stop := context.AfterFunc(ctx, func() { listener.Close() })
		defer stop()
		conn, err := listener.Accept()
		if err != nil {
			ready <- testChildReadiness{err: fmt.Errorf("accept child readiness: %w", err)}
			return
		}
		context.AfterFunc(ctx, func() { conn.Close() })
		if deadline, ok := ctx.Deadline(); ok {
			if err := conn.SetDeadline(deadline); err != nil {
				conn.Close()
				ready <- testChildReadiness{err: err}
				return
			}
		}
		var signal [1]byte
		if _, err := io.ReadFull(conn, signal[:]); err != nil {
			conn.Close()
			ready <- testChildReadiness{err: fmt.Errorf("read child readiness: %w", err)}
			return
		}
		if signal[0] != 'R' {
			conn.Close()
			ready <- testChildReadiness{err: fmt.Errorf("invalid child readiness byte %q", signal[0])}
			return
		}
		ready <- testChildReadiness{conn: conn}
	}()
	return ready
}

func awaitTestChildGo(t *testing.T) {
	t.Helper()
	address := os.Getenv(testChildReadyAddress)
	if address == "" {
		t.Fatal("child readiness address is required")
	}
	conn, err := net.DialTimeout("tcp", address, testChildStartupTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(testChildStartupTimeout)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte{'R'}); err != nil {
		t.Fatal(err)
	}
	var signal [1]byte
	if _, err := io.ReadFull(conn, signal[:]); err != nil {
		t.Fatal(err)
	}
	if signal[0] != 'G' {
		t.Fatalf("invalid parent go byte %q", signal[0])
	}
}

func TestChildReadinessRejectsInvalidSignal(t *testing.T) {
	for _, tt := range []struct {
		name   string
		signal []byte
	}{
		{name: "malformed", signal: []byte{'X'}},
		{name: "missing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), testChildStartupTimeout)
			defer cancel()
			listener := listenTestChild(t)
			ready := acceptTestChild(ctx, listener)
			conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Write(tt.signal); err != nil {
				conn.Close()
				t.Fatal(err)
			}
			conn.Close()
			select {
			case result := <-ready:
				if result.err == nil || result.conn != nil {
					t.Fatal("invalid child readiness accepted")
				}
			case <-ctx.Done():
				t.Fatal("invalid readiness did not fail promptly")
			}
		})
	}
}

func TestChildReadinessCancellation(t *testing.T) {
	for _, connected := range []bool{false, true} {
		t.Run(fmt.Sprint(connected), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			listener := listenTestChild(t)
			ready := acceptTestChild(ctx, listener)
			if connected {
				conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
			}
			cancel()
			select {
			case result := <-ready:
				if result.err == nil || result.conn != nil {
					t.Fatal("cancelled readiness accepted")
				}
			case <-time.After(time.Second):
				t.Fatal("cancelled readiness listener did not terminate")
			}
		})
	}
}
