//go:build linux

package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestWorkspaceFileRead(t *testing.T) {
	dir := t.TempDir()
	f := newControllerFixture(t)
	server := httptest.NewServer(f.server.WorkspaceFileReadHandler(dir))
	defer server.Close()
	grant := f.issue("one", 1)
	read := func(path, token string) (string, error) {
		body, size, err := OpenWorkspaceFile(f.ctx, server.Client(), server.URL, token, path)
		if err != nil {
			return "", err
		}
		defer body.Close()
		data, err := io.ReadAll(body)
		if err == nil && int64(len(data)) != size {
			t.Fatal("size mismatch")
		}
		return string(data), err
	}
	path := filepath.Join(dir, "binary")
	if err := os.WriteFile(path, []byte("a\x00\xff"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := read(path, "one"); err == nil {
		t.Fatal("unconnected admission read file")
	}
	conn, err := f.connect("one", grant)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.RequireWorkspaceFileRead(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := read(path, "artifact"); err == nil {
		t.Fatal("artifact token accepted")
	}
	if data, err := read(path, "one"); err != nil || data != "a\x00\xff" {
		t.Fatal(data, err)
	}
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	if data, err := read(path, "one"); err != nil || data != "" {
		t.Fatal(data, err)
	}
	if err := os.Symlink("/etc/passwd", dir+"/link"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", dir+"/dirlink"); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(dir+"/pipe", 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/.bootstrap-input", []byte("internal"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/original", []byte("internal"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(dir+"/original", dir+"/hardlink"); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, workspaceFileLimit+1); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{dir, dir + "/pipe", dir + "/link", dir + "/hardlink", dir + "/dirlink/passwd", path, "/etc/passwd", "relative", "/tmp/../etc/passwd", "/tmp//a", dir + "/.git/config", dir + "/.bootstrap-input", "/tmp/sol-snapshots/x", "/tmp/sol-home/key"} {
		if _, err := read(bad, "one"); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestWorkspaceFileReadInterrupted(t *testing.T) {
	for _, scenario := range []string{"takeover", "cancel", "truncation", "mutation"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "large")
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, 32<<20); err != nil {
				t.Fatal(err)
			}
			f := newControllerFixture(t)
			server := httptest.NewServer(f.server.WorkspaceFileReadHandler(dir))
			defer server.Close()
			conn, err := f.connect("first", f.issue("first", 1))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			body, _, err := OpenWorkspaceFile(ctx, server.Client(), server.URL, "first", path)
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			switch scenario {
			case "takeover":
				next, err := f.connect("next", f.issue("next", 2))
				if err != nil {
					t.Fatal(err)
				}
				defer next.Close()
				if _, _, err := OpenWorkspaceFile(ctx, server.Client(), server.URL, "first", path); err == nil {
					t.Fatal("stale controller read file")
				}
			case "cancel":
				cancel()
			case "truncation":
				if err := os.Truncate(path, 1); err != nil {
					t.Fatal(err)
				}
			case "mutation":
				file, err := os.OpenFile(path, os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				if _, err := file.WriteAt([]byte("changed"), 0); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, time.Unix(1, 0), time.Unix(1, 0)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := io.Copy(io.Discard, body); err == nil {
				t.Fatal("accepted interrupted file")
			}
		})
	}
}

func TestWorkspaceFileReadRequiresCompleteStream(t *testing.T) {
	for _, tc := range []struct{ size, body, complete string }{{"1", "a", ""}, {"0", "", ""}, {"2", "a", "1"}, {"1", "ab", "1"}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(fileSizeHeader, tc.size)
			w.Header().Set("Trailer", fileCompleteTrailer)
			_, _ = io.WriteString(w, tc.body)
			w.Header().Set(fileCompleteTrailer, tc.complete)
		}))
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		stream, _, err := OpenWorkspaceFile(ctx, server.Client(), server.URL, "ticket", "/tmp/file")
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, stream)
		stream.Close()
		cancel()
		server.Close()
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}
