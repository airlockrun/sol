package executor

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/airlockrun/goai/tool"
)

// GitSnapshotTool is an executor-private, ordered callback. It is not exposed in
// the model tool catalogue. The embedding controller uses it to obtain immutable
// source without running host Git against a transferred mutable directory.
const GitSnapshotTool = "_executor_git_snapshot"
const GitSnapshotCapability = "git-snapshot.v2"

type GitSnapshot struct {
	Version      string            `json:"version"`
	ID           string            `json:"id"`
	Head         string            `json:"head"`
	HeadRef      string            `json:"head_ref"`
	IndexTree    string            `json:"index_tree"`
	WorktreeTree string            `json:"worktree_tree"`
	Refs         map[string]string `json:"refs"`
	SHA256       string            `json:"sha256"`
	Size         int64             `json:"size"`
}

type GitSnapshotExecutor struct {
	inner                tool.Executor
	workspace, artifacts string
}

func NewGitSnapshotExecutor(inner tool.Executor, workspace, artifacts string) *GitSnapshotExecutor {
	if inner == nil || !filepath.IsAbs(workspace) || !filepath.IsAbs(artifacts) {
		panic("executor: snapshot executor requires absolute workspace/artifact paths and executor")
	}
	return &GitSnapshotExecutor{inner: inner, workspace: workspace, artifacts: artifacts}
}
func (e *GitSnapshotExecutor) Tools() []tool.Info { return e.inner.Tools() }
func (e *GitSnapshotExecutor) Execute(ctx context.Context, request tool.Request) (tool.Response, error) {
	if request.ToolName != GitSnapshotTool {
		return e.inner.Execute(ctx, request)
	}
	snapshot, err := e.capture(ctx)
	if err != nil {
		return tool.Response{}, err
	}
	data, err := json.Marshal(snapshot)
	return tool.Response{Output: string(data)}, err
}

// snapshotGitEnv keeps transport and global configuration while removing Git's
// repository-local environment. Hooks export these coordinates for their own
// repository; independent workspace commands must resolve from their cwd.
func snapshotGitEnv() []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_CONFIG", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT",
			"GIT_OBJECT_DIRECTORY", "GIT_DIR", "GIT_WORK_TREE", "GIT_IMPLICIT_WORK_TREE",
			"GIT_GRAFT_FILE", "GIT_INDEX_FILE", "GIT_NO_REPLACE_OBJECTS", "GIT_REPLACE_REF_BASE",
			"GIT_PREFIX", "GIT_INTERNAL_SUPER_PREFIX", "GIT_SHALLOW_FILE", "GIT_COMMON_DIR":
			continue
		}
		if strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
			continue
		}
		env = append(env, entry)
	}
	return env
}

// Walk each component from a pinned parent. Never create descendants of a
// symlink or the workspace, including when a parent is replaced mid-walk.
func (e *GitSnapshotExecutor) artifactRoot(create bool) (*os.Root, error) {
	workspace, err := os.Stat(e.workspace)
	if err != nil {
		return nil, err
	}
	path := filepath.Clean(e.artifacts)
	volume := filepath.VolumeName(path) + string(filepath.Separator)
	root, err := os.OpenRoot(volume)
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(strings.TrimPrefix(path, volume), string(filepath.Separator)) {
		info, err := root.Stat(".")
		if err != nil || os.SameFile(info, workspace) || name == "" {
			root.Close()
			return nil, errors.New("invalid snapshot artifact directory")
		}
		entry, err := root.Lstat(name)
		if create && errors.Is(err, os.ErrNotExist) {
			if err := root.Mkdir(name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
				root.Close()
				return nil, err
			}
			entry, err = root.Lstat(name)
		}
		if err != nil || !entry.IsDir() || os.SameFile(entry, workspace) {
			root.Close()
			return nil, errors.New("snapshot artifacts require a directory outside the workspace without symlinks")
		}
		next, err := root.OpenRoot(name)
		root.Close()
		if err != nil {
			return nil, err
		}
		info, err = next.Stat(".")
		if err != nil || !os.SameFile(info, entry) {
			next.Close()
			return nil, errors.New("snapshot artifact directory changed")
		}
		root = next
	}
	return root, nil
}

func (e *GitSnapshotExecutor) capture(ctx context.Context) (GitSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return GitSnapshot{}, err
	}
	root, err := e.artifactRoot(true)
	if err != nil {
		return GitSnapshot{}, err
	}
	defer root.Close()
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return GitSnapshot{}, err
	}
	id := hex.EncodeToString(nonce[:])
	name := ".capture-" + id
	if err := root.Mkdir(name, 0700); err != nil {
		return GitSnapshot{}, err
	}
	defer root.RemoveAll(name)
	dir, err := root.Open(name)
	if err != nil {
		return GitSnapshot{}, err
	}
	defer dir.Close()
	private := filepath.Join(e.artifacts, name)
	if runtime.GOOS == "linux" {
		// Git subprocesses must use the pinned directory, even if a parent
		// of the configured artifact path is swapped during capture.
		private = fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), dir.Fd())
	}
	path := filepath.Join(private, "snapshot.bundle")
	result, err := captureGitBundle(ctx, e.workspace, private, path)
	if err != nil {
		return GitSnapshot{}, err
	}
	result.ID = id
	result.SHA256, result.Size, err = snapshotDigest(path, io.Discard, math.MaxInt64)
	if err != nil {
		return GitSnapshot{}, err
	}
	if err := result.validate(); err != nil {
		return GitSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return GitSnapshot{}, err
	}
	if err := root.Rename(filepath.Join(name, "snapshot.bundle"), id); err != nil {
		return GitSnapshot{}, err
	}
	return result, nil
}

func snapshotDigest(path string, dst io.Writer, limit int64) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return "", 0, errors.New("invalid snapshot artifact size or type")
	}
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(f, limit))
	return hex.EncodeToString(hash.Sum(nil)), size, err
}

// ArtifactHandler serves immutable capture bytes. Its embedding host must
// authenticate resource-specific access. It never accepts a filesystem path.
func (e *GitSnapshotExecutor) ArtifactHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/snapshots/")
		data, err := hex.DecodeString(id)
		if r.Method != http.MethodGet || err != nil || len(data) != 32 || strings.Contains(id, "/") {
			http.Error(w, "invalid snapshot", http.StatusBadRequest)
			return
		}
		root, err := e.artifactRoot(false)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer root.Close()
		entry, err := root.Lstat(id)
		if err != nil || !entry.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		f, err := root.Open(id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !os.SameFile(entry, info) || !info.Mode().IsRegular() {
			http.Error(w, "invalid snapshot", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, id, info.ModTime(), f)
	})
}

func DecodeGitSnapshot(response tool.Response) (GitSnapshot, error) {
	var result GitSnapshot
	if response.IsError || response.Error != "" {
		return result, errors.New("executor source snapshot failed")
	}
	if err := json.Unmarshal([]byte(response.Output), &result); err != nil {
		return result, err
	}
	return result, result.validate()
}

func (s GitSnapshot) validate() error {
	valid := func(value string, length int) bool {
		_, err := hex.DecodeString(value)
		return err == nil && len(value) == length && strings.ToLower(value) == value
	}
	n := len(s.Head)
	if s.Version != GitSnapshotCapability || !valid(s.ID, 64) || !valid(s.SHA256, 64) || s.Size < 1 ||
		(n != 40 && n != 64) || !valid(s.Head, n) || !valid(s.IndexTree, n) || !valid(s.WorktreeTree, n) || s.Refs == nil ||
		(s.HeadRef != "" && (!strings.HasPrefix(s.HeadRef, "refs/heads/") || s.Refs[s.HeadRef] != s.Head)) {
		return errors.New("invalid source snapshot descriptor")
	}
	for ref, oid := range s.Refs {
		if !utf8.ValidString(ref) || (!strings.HasPrefix(ref, "refs/heads/") && !strings.HasPrefix(ref, "refs/tags/")) || strings.ContainsAny(ref, "\x00\r\n \t") || !valid(oid, n) {
			return fmt.Errorf("invalid source snapshot ref %q", ref)
		}
	}
	return nil
}

func (t *WSTransport) RequireGitSnapshot(ctx context.Context) error {
	response, err := t.roundTrip(ctx, message{Type: "tools", ID: t.allocID()})
	if err != nil {
		return err
	}
	for _, capability := range response.Capabilities {
		if capability == GitSnapshotCapability {
			return nil
		}
	}
	return errors.New("toolserver requires rebuild: missing " + GitSnapshotCapability + " capability; no source capture dispatched")
}
