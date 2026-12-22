package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

type snapshotRepo struct {
	dir string
	env []string
}

func (r snapshotRepo) git(ctx context.Context, input string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
		"-c", "core.logAllRefUpdates=false", "-c", "gc.auto=0",
	}, args...)...)
	cmd.Dir = r.dir
	cmd.Env = append(snapshotGitEnv(), "GIT_OPTIONAL_LOCKS=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1")
	cmd.Env = append(cmd.Env, r.env...)
	cmd.Stdin = strings.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("snapshot git %s: %w: %s", args[0], err, stderr.String())
	}
	// Git can omit unreadable directories and broken refs with a warning.
	if (args[0] == "ls-files" || args[0] == "for-each-ref") && stderr.Len() != 0 {
		return "", fmt.Errorf("snapshot git %s: %s", args[0], stderr.String())
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// Private repositories have no inherited hooks, filters, templates or object
// writes to the source repository. Attributes apply to both hashing and checkout.
func newSnapshotRepo(ctx context.Context, dir, head string) (snapshotRepo, error) {
	r := snapshotRepo{dir: dir, env: []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_ATTR_NOSYSTEM=1"}}
	format := "sha1"
	if len(head) == 64 {
		format = "sha256"
	}
	if _, err := r.git(ctx, "", "init", "-q", "--template=", "--object-format="+format); err != nil {
		return r, err
	}
	info := filepath.Join(dir, ".git", "info")
	if err := os.MkdirAll(info, 0700); err != nil {
		return r, err
	}
	return r, os.WriteFile(filepath.Join(info, "attributes"), []byte("* -text -crlf -filter -ident -working-tree-encoding\n"), 0600)
}

func (r snapshotRepo) setRefs(ctx context.Context, s GitSnapshot) error {
	var input strings.Builder
	for ref, oid := range s.Refs {
		fmt.Fprintf(&input, "create %s %s\n", ref, oid)
	}
	if _, err := r.git(ctx, input.String(), "update-ref", "--stdin"); err != nil {
		return err
	}
	if s.HeadRef != "" {
		_, err := r.git(ctx, "", "symbolic-ref", "HEAD", s.HeadRef)
		return err
	}
	_, err := r.git(ctx, "", "update-ref", "--no-deref", "HEAD", s.Head)
	return err
}

// manifest excludes transport coordinates, which depend on the completed bundle.
func (s GitSnapshot) manifest() string {
	s.ID, s.SHA256, s.Size = "", "", 0
	data, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func parseBundleRefs(output string) (map[string]string, error) {
	refs := make(map[string]string)
	for line := range strings.SplitSeq(output, "\n") {
		if line == "" {
			continue
		}
		oid, name, ok := strings.Cut(line, " ")
		if !ok || oid == "" || name == "" || refs[name] != "" {
			return nil, errors.New("invalid snapshot ref list")
		}
		refs[name] = oid
	}
	return refs, nil
}

type sourceState struct {
	head, headRef, index string
	refs                 map[string]string
}

func (r snapshotRepo) state(ctx context.Context, gitDir string) (sourceState, error) {
	var state sourceState
	head, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return state, err
	}
	index, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return state, err
	}
	if err == nil && len(index) == 0 {
		return state, errors.New("empty workspace index file")
	}
	state.index = string(index)
	state.head, err = r.git(ctx, "", "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return state, err
	}
	refs, err := r.git(ctx, "", "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads/", "refs/tags/")
	if err != nil {
		return state, err
	}
	state.refs, err = parseBundleRefs(refs)
	if err != nil {
		return state, err
	}
	raw := strings.TrimSuffix(string(head), "\n")
	if raw != state.head {
		state.headRef = strings.TrimPrefix(raw, "ref: ")
		if !strings.HasPrefix(state.headRef, "refs/heads/") || state.refs[state.headRef] != state.head {
			return state, errors.New("inconsistent or unsupported workspace HEAD")
		}
	}
	return state, nil
}

func captureGitBundle(ctx context.Context, workspace, private, bundle string) (GitSnapshot, error) {
	var s GitSnapshot
	source := snapshotRepo{dir: workspace}
	root, err := source.git(ctx, "", "rev-parse", "--show-toplevel")
	if err != nil {
		return s, err
	}
	if root != filepath.Clean(workspace) {
		return s, errors.New("snapshot workspace must be the repository root")
	}
	gitDir, err := source.git(ctx, "", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return s, err
	}
	objects, err := source.git(ctx, "", "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return s, err
	}
	if strings.ContainsRune(objects, os.PathListSeparator) {
		return s, errors.New("unsupported snapshot object directory")
	}
	before, err := source.state(ctx, gitDir)
	if err != nil {
		return s, err
	}
	s = GitSnapshot{Version: GitSnapshotCapability, Head: before.head, HeadRef: before.headRef, Refs: before.refs}
	repo, err := newSnapshotRepo(ctx, private, s.Head)
	if err != nil {
		return s, err
	}
	repo.env = append(repo.env, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+objects)
	if err := repo.setRefs(ctx, s); err != nil {
		return s, err
	}
	index := filepath.Join(private, ".git", "index")
	var entries string
	if before.index != "" {
		if err := os.WriteFile(index, []byte(before.index), 0600); err != nil {
			return s, err
		}
		// Reading a split index refreshes its backing file's mtime. Probe
		// only the private index, where no shared backing files exist.
		shared, err := repo.git(ctx, "", "rev-parse", "--shared-index-path")
		if err != nil {
			return s, fmt.Errorf("snapshot requires a self-contained index (split index unsupported): %w", err)
		}
		if shared != "" {
			return s, errors.New("snapshot cannot capture a split index")
		}
		entries, err = repo.git(ctx, "", "ls-files", "--stage", "-z")
		if err != nil {
			return s, err
		}
		for entry := range strings.SplitSeq(entries, "\x00") {
			if strings.HasPrefix(entry, "160000 ") {
				return s, errors.New("snapshot cannot capture submodule worktrees")
			}
		}
	}
	s.IndexTree, err = repo.git(ctx, "", "write-tree")
	if err != nil {
		return s, err
	}
	// write-tree omits intent-to-add entries. Compare a fresh index built
	// from the tree against the full staged entry list before publication.
	if _, err := repo.git(ctx, "", "read-tree", "--empty"); err != nil {
		return s, err
	}
	if _, err := repo.git(ctx, "", "read-tree", s.IndexTree); err != nil {
		return s, err
	}
	restored, err := repo.git(ctx, "", "ls-files", "--stage", "-z")
	if err != nil {
		return s, err
	}
	if restored != entries {
		return s, errors.New("snapshot cannot represent intent-to-add or other non-tree index entries")
	}
	s.WorktreeTree, err = source.worktree(ctx, repo)
	if err != nil {
		return s, err
	}
	manifest, err := repo.git(ctx, s.manifest(), "hash-object", "-w", "--stdin")
	if err != nil {
		return s, err
	}
	input := fmt.Sprintf("create refs/sol/index %s\ncreate refs/sol/worktree %s\ncreate refs/sol/manifest %s\n", s.IndexTree, s.WorktreeTree, manifest)
	if _, err := repo.git(ctx, input, "update-ref", "--stdin"); err != nil {
		return s, err
	}
	if _, err := repo.git(ctx, "", "bundle", "create", bundle, "HEAD", "--branches", "--tags", "refs/sol/index", "refs/sol/worktree", "refs/sol/manifest"); err != nil {
		return s, err
	}
	// Rehash every file using a fresh index. A stat-cache hit must never
	// conceal an edit made while the pack was being assembled.
	tree, err := source.worktree(ctx, repo)
	if err != nil {
		return s, err
	}
	after, err := source.state(ctx, gitDir)
	if err != nil {
		return s, err
	}
	if tree != s.WorktreeTree || before.head != after.head || before.headRef != after.headRef || before.index != after.index || !maps.Equal(before.refs, after.refs) {
		return s, errors.New("workspace changed during snapshot")
	}
	return s, nil
}

func (source snapshotRepo) worktree(ctx context.Context, repo snapshotRepo) (string, error) {
	files, err := source.git(ctx, "", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return "", err
	}
	var paths strings.Builder
	for name := range strings.SplitSeq(files, "\x00") {
		if name == "" {
			continue
		}
		if strings.HasSuffix(name, "/") {
			return "", fmt.Errorf("unsupported nested repository %q", name)
		}
		info, err := os.Lstat(filepath.Join(source.dir, name))
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return "", err
		}
		if info.IsDir() {
			continue
		}
		if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			return "", fmt.Errorf("unsupported snapshot file %q", name)
		}
		paths.WriteString(name)
		paths.WriteByte(0)
	}
	repo.env = append(repo.env, "GIT_DIR="+filepath.Join(repo.dir, ".git"), "GIT_WORK_TREE="+source.dir)
	repo.dir = source.dir
	if _, err := repo.git(ctx, "", "read-tree", "--empty"); err != nil {
		return "", err
	}
	if _, err := repo.git(ctx, paths.String(), "update-index", "--add", "-z", "--stdin"); err != nil {
		return "", err
	}
	return repo.git(ctx, "", "write-tree")
}

// RestoreGitSnapshot imports a verified bundle into a new private directory.
// Only developer refs are installed. The staged and on-disk trees are independent.
func RestoreGitSnapshot(ctx context.Context, s GitSnapshot, bundle, destination string) error {
	if err := s.validate(); err != nil {
		return err
	}
	if !filepath.IsAbs(bundle) || !filepath.IsAbs(destination) {
		return errors.New("snapshot restore requires absolute paths")
	}
	if err := os.Mkdir(destination, 0700); err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(destination)
		}
	}()
	// The caller's pathname may be replaced at any time. Git only consumes
	// the bytes copied and authenticated inside the private destination.
	verified := filepath.Join(destination, ".snapshot.bundle")
	f, err := os.OpenFile(verified, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	digest, size, copyErr := snapshotDigest(bundle, f, s.Size)
	if err := errors.Join(copyErr, f.Close()); err != nil {
		return err
	}
	if digest != s.SHA256 || size != s.Size {
		return errors.New("snapshot artifact digest or size mismatch")
	}
	repo, err := newSnapshotRepo(ctx, destination, s.Head)
	if err != nil {
		return err
	}
	output, err := repo.git(ctx, "", "bundle", "unbundle", verified)
	if err != nil {
		return err
	}
	if err := os.Remove(verified); err != nil {
		return err
	}
	actual, err := parseBundleRefs(output)
	if err != nil {
		return err
	}
	manifest, err := repo.git(ctx, s.manifest(), "hash-object", "--stdin")
	if err != nil {
		return err
	}
	want := maps.Clone(s.Refs)
	want["HEAD"], want["refs/sol/index"], want["refs/sol/worktree"], want["refs/sol/manifest"] = s.Head, s.IndexTree, s.WorktreeTree, manifest
	if !maps.Equal(actual, want) {
		return errors.New("snapshot bundle manifest mismatch")
	}
	if _, err := repo.git(ctx, "", "cat-file", "-e", manifest+"^{blob}"); err != nil {
		return err
	}
	if err := repo.setRefs(ctx, s); err != nil {
		return err
	}
	if _, err := repo.git(ctx, "", "fsck", "--strict", "--no-reflogs", "--no-dangling"); err != nil {
		return err
	}
	for i, tree := range []string{s.WorktreeTree, s.IndexTree} {
		kind, err := repo.git(ctx, "", "cat-file", "-t", tree)
		if err != nil {
			return err
		}
		if kind != "tree" {
			return errors.New("invalid snapshot tree")
		}
		if _, err := repo.git(ctx, "", "read-tree", tree); err != nil {
			return err
		}
		if i == 0 {
			if _, err := repo.git(ctx, "", "checkout-index", "-a", "-f"); err != nil {
				return err
			}
		}
	}
	if err := os.Remove(filepath.Join(destination, ".git", "info", "attributes")); err != nil {
		return err
	}
	keep = true
	return nil
}
