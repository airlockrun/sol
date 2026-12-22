package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	WorkspaceFileReadCapability = "workspace-file-read.v1"
	WorkspaceFileReadRoute      = "/workspace/file"
	workspaceFileLimit          = 1 << 30
	fileSizeHeader              = "X-Sol-File-Size"
	fileCompleteTrailer         = "X-Sol-File-Complete"
)

func (t *WSTransport) RequireWorkspaceFileRead(ctx context.Context) error {
	msg, err := t.roundTrip(ctx, message{Type: "tools", ID: t.allocID()})
	if err != nil {
		return err
	}
	if !slices.Contains(msg.Capabilities, WorkspaceFileReadCapability) {
		return errors.New("developer toolserver requires rebuild: missing workspace-file-read.v1 capability")
	}
	return nil
}

func workspaceFileAllowed(workspace, path string) bool {
	if !utf8.ValidString(path) || len(path) > 4096 || filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\r\n\\") ||
		!(strings.HasPrefix(path, workspace+"/") || strings.HasPrefix(path, "/tmp/")) {
		return false
	}
	for _, root := range []string{"/tmp/sol-snapshots", "/tmp/sol-home", "/tmp/go-mod", "/tmp/go-cache"} {
		if path == root || strings.HasPrefix(path, root+"/") {
			return false
		}
	}
	for _, part := range strings.Split(path, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

// WorkspaceFileReadHandler enables the controlled HTTP route before serving.
// The request body is a single absolute path; only a verified end-of-stream
// trailer commits the response, including for a zero-byte file.
func (s *ToolServer) WorkspaceFileReadHandler(workspace string) http.Handler {
	if s.controller == nil || !filepath.IsAbs(workspace) || filepath.Clean(workspace) != workspace || workspace == "/" {
		panic("executor: workspace file reads require a controlled server and canonical workspace")
	}
	s.fileReads = runtime.GOOS == "linux"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		c := s.controller
		grant, err := c.validate(r.Context(), r.Header.Get(ControllerCredentialHeader))
		if err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		rc := http.NewResponseController(w)
		if err := rc.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4097))
		_ = rc.SetReadDeadline(time.Time{})
		path := string(raw)
		if err != nil || !workspaceFileAllowed(workspace, path) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		conn := c.active
		if c.closed || conn == nil || !conn.ready || !sameAdmission(conn.grant, grant) || conn.ctx.Err() != nil || !grant.ValidUntil.After(time.Now()) {
			c.mu.Unlock()
			w.WriteHeader(http.StatusForbidden)
			return
		}
		conn.reads.Add(1)
		c.mu.Unlock()
		defer conn.reads.Done()
		ctx, cancel := context.WithTimeout(conn.ctx, 10*time.Minute)
		defer cancel()
		stop := context.AfterFunc(r.Context(), cancel)
		defer stop()
		interrupted := make(chan struct{})
		interrupt := context.AfterFunc(ctx, func() {
			_ = rc.SetWriteDeadline(time.Now())
			close(interrupted)
		})
		defer func() {
			if !interrupt() {
				<-interrupted
			}
		}()
		file, unchanged, err := openWorkspaceFile(path)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !unchanged() || ctx.Err() != nil {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if info.Size() > workspaceFileLimit {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set(fileSizeHeader, strconv.FormatInt(info.Size(), 10))
		w.Header().Set("Trailer", fileCompleteTrailer)
		w.WriteHeader(http.StatusOK)
		if _, err := io.CopyN(w, file, info.Size()); err != nil || !unchanged() || ctx.Err() != nil || c.checkDispatch(conn) != nil {
			return
		}
		w.Header().Set(fileCompleteTrailer, "1")
	})
}

// OpenWorkspaceFile uses a trusted resource client with redirects disabled.
// The caller bounds request lifetime and must consume through EOF before use.
func OpenWorkspaceFile(ctx context.Context, client *http.Client, endpoint, credential, path string) (io.ReadCloser, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+WorkspaceFileReadRoute, strings.NewReader(path))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set(ControllerCredentialHeader, credential)
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	size, err := strconv.ParseInt(resp.Header.Get(fileSizeHeader), 10, 64)
	if resp.StatusCode != http.StatusOK || err != nil || size < 0 || size > workspaceFileLimit || resp.Header.Get("Content-Encoding") != "" {
		resp.Body.Close()
		return nil, 0, errors.New("workspace file unavailable: require a readable regular file under /tmp or the workspace, at most 1 GiB")
	}
	return &workspaceFileStream{ReadCloser: resp.Body, trailer: resp.Trailer, remaining: size}, size, nil
}

type workspaceFileStream struct {
	io.ReadCloser
	trailer   http.Header
	remaining int64
}

func (s *workspaceFileStream) Read(b []byte) (int, error) {
	n, err := s.ReadCloser.Read(b)
	s.remaining -= int64(n)
	if s.remaining < 0 || (err == io.EOF && (s.remaining != 0 || s.trailer.Get(fileCompleteTrailer) != "1")) {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}
