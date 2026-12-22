package executor

import (
	"crypto/sha256"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/airlockrun/goai/tool"
)

func snapshotFixture(t *testing.T, format string) (string, *GitSnapshotExecutor) {
	t.Helper()
	dir := t.TempDir()
	snapshotTestGit(t, dir, "init", "--object-format="+format, "-b", "topic")
	snapshotTestGit(t, dir, "config", "user.name", "Fixture")
	snapshotTestGit(t, dir, "config", "user.email", "fixture@example.invalid")
	for _, name := range []string{"partial", "deleted", "removed"} {
		writeSnapshotFile(t, dir, name, "base\n")
	}
	snapshotTestGit(t, dir, "add", "-A")
	snapshotTestGit(t, dir, "commit", "-m", "base")
	return dir, NewGitSnapshotExecutor(tool.NewLocalExecutor(tool.Set{}, nil), dir, t.TempDir())
}

func writeSnapshotFile(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func snapshotFiles(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	files := map[string][32]byte{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			files[path] = sha256.Sum256([]byte(target))
			return err
		}
		data, err := os.ReadFile(path)
		files[path] = sha256.Sum256(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestGitBundleRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		format   string
		detached bool
	}{{"sha1", false}, {"sha256", true}} {
		t.Run(tc.format, func(t *testing.T) {
			dir, e := snapshotFixture(t, tc.format)
			git := func(args ...string) string { return snapshotTestGit(t, dir, args...) }
			git("branch", "other")
			git("tag", "-a", "release", "-m", "annotated")
			if tc.detached {
				git("checkout", "--detach")
				git("commit", "--allow-empty", "-m", "detached only")
			}
			writeSnapshotFile(t, dir, "partial", "staged\n")
			writeSnapshotFile(t, dir, "staged-only", "only in index\n")
			git("rm", "removed")
			git("add", "partial", "staged-only")
			wantIndex := git("write-tree")
			for _, name := range []string{"staged-only", "deleted"} {
				if err := os.Remove(filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			writeSnapshotFile(t, dir, "partial", "unstaged\n")
			writeSnapshotFile(t, dir, ".gitignore", "hidden\n")
			writeSnapshotFile(t, dir, "hidden", "ignored")
			writeSnapshotFile(t, dir, ".gitattributes", "*.txt text eol=lf filter=bad\n")
			writeSnapshotFile(t, dir, "raw\nfile.txt", "raw\r\n")
			if err := os.Chmod(filepath.Join(dir, "partial"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("partial", filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
			hooks := t.TempDir()
			for _, name := range []string{"reference-transaction", "post-index-change", "pre-commit", "post-checkout"} {
				if err := os.WriteFile(filepath.Join(hooks, name), []byte("#!/bin/sh\ntouch \"$SENTINEL\"\nexit 1\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("SENTINEL", filepath.Join(hooks, "invoked"))
			git("config", "core.hooksPath", hooks)
			git("config", "filter.bad.clean", `touch "$SENTINEL"; exit 1`)
			git("config", "filter.bad.required", "true")
			before := snapshotFiles(t, dir)
			s, err := e.capture(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(before, snapshotFiles(t, dir)) {
				t.Fatal("snapshot changed source files, objects, index, refs or reflogs")
			}
			if _, err := os.Stat(os.Getenv("SENTINEL")); !os.IsNotExist(err) {
				t.Fatal("hook or filter ran")
			}
			if s.Head != git("rev-parse", "HEAD") || s.IndexTree != wantIndex || (s.HeadRef == "") != tc.detached || s.WorktreeTree == s.IndexTree {
				t.Fatalf("unexpected manifest: %+v", s)
			}
			wantRefs := git("show-ref")
			wantHead, err := os.ReadFile(filepath.Join(dir, ".git", "HEAD"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(t.TempDir(), "restored")
			if err := RestoreGitSnapshot(t.Context(), s, filepath.Join(e.artifacts, s.ID), dest); err != nil {
				t.Fatal(err)
			}
			head, err := os.ReadFile(filepath.Join(dest, ".git", "HEAD"))
			if err != nil || string(head) != string(wantHead) || snapshotTestGit(t, dest, "show-ref") != wantRefs {
				t.Fatal("developer refs or HEAD changed", string(head), err)
			}
			if snapshotTestGit(t, dest, "write-tree") != wantIndex || snapshotTestGit(t, dest, "show", ":staged-only") != "only in index" || snapshotTestGit(t, dest, "show", ":partial") != "staged" {
				t.Fatal("staged tree not restored")
			}
			for _, name := range []string{"hidden", "removed", "deleted", "staged-only"} {
				if _, err := os.Lstat(filepath.Join(dest, name)); !os.IsNotExist(err) {
					t.Fatalf("unexpected restored file %q", name)
				}
			}
			for name, want := range map[string]string{"partial": "unstaged\n", "raw\nfile.txt": "raw\r\n"} {
				got, err := os.ReadFile(filepath.Join(dest, name))
				if err != nil || string(got) != want {
					t.Fatalf("%q: got %q, %v", name, got, err)
				}
			}
			if target, err := os.Readlink(filepath.Join(dest, "link")); err != nil || target != "partial" {
				t.Fatal(target, err)
			}
			if info, err := os.Stat(filepath.Join(dest, "partial")); err != nil || info.Mode()&0111 == 0 {
				t.Fatal("executable bit lost", err)
			}
		})
	}
}

func TestGitBundleRejectsMutation(t *testing.T) {
	for name, mutation := range map[string]string{
		"worktree": `echo changed > "$WORKSPACE/partial"`,
		"index":    `"$REAL_GIT" -C "$WORKSPACE" update-index --chmod=+x partial`,
		"refs":     `"$REAL_GIT" -C "$WORKSPACE" branch concurrent`,
		"head":     `"$REAL_GIT" -C "$WORKSPACE" checkout -q --detach`,
	} {
		t.Run(name, func(t *testing.T) {
			dir, e := snapshotFixture(t, "sha1")
			git, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			t.Setenv("REAL_GIT", git)
			t.Setenv("WORKSPACE", dir)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			script := "#!/bin/sh\nset -e\ncase \" $* \" in *' bundle create '*) " + mutation + ";; esac\nexec \"$REAL_GIT\" \"$@\"\n"
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			if _, err := e.capture(t.Context()); err == nil || !strings.Contains(err.Error(), "workspace changed") {
				t.Fatalf("mutation not detected: %v", err)
			}
			if files, err := os.ReadDir(e.artifacts); err != nil || len(files) != 0 {
				t.Fatalf("failed capture left artifacts: %v %v", files, err)
			}
		})
	}
}

func TestGitBundleRejectsTampering(t *testing.T) {
	dir, e := snapshotFixture(t, "sha1")
	snapshotTestGit(t, dir, "branch", "alias")
	s, err := e.capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(e.artifacts, s.ID)
	for name, mutate := range map[string]func(*GitSnapshot){
		"version":  func(s *GitSnapshot) { s.Version = "git-snapshot.v1" },
		"digest":   func(s *GitSnapshot) { s.SHA256 = strings.Repeat("0", 64) },
		"symbolic": func(s *GitSnapshot) { s.HeadRef = "refs/heads/alias" },
		"refs":     func(s *GitSnapshot) { delete(s.Refs, "refs/heads/alias") },
		"index":    func(s *GitSnapshot) { s.IndexTree = s.Head },
	} {
		t.Run(name, func(t *testing.T) {
			bad := s
			bad.Refs = maps.Clone(s.Refs)
			mutate(&bad)
			dest := filepath.Join(t.TempDir(), "repo")
			if err := RestoreGitSnapshot(t.Context(), bad, bundle, dest); err == nil {
				t.Fatal("accepted altered descriptor")
			}
			if _, err := os.Stat(dest); !os.IsNotExist(err) {
				t.Fatal("failed restore left a directory")
			}
		})
	}
}

func TestGitBundleRejectsIncompleteSources(t *testing.T) {
	for _, name := range []string{"unborn", "unmerged", "missing-blob", "nested-artifacts", "split index", "intent-to-add"} {
		t.Run(name, func(t *testing.T) {
			dir, e := snapshotFixture(t, "sha1")
			switch name {
			case "unborn":
				snapshotTestGit(t, dir, "switch", "--orphan", "unborn")
			case "unmerged":
				oid := snapshotTestGit(t, dir, "rev-parse", "HEAD:partial")
				cmd := exec.CommandContext(t.Context(), "git", "update-index", "--index-info")
				cmd.Dir = dir
				cmd.Env = snapshotGitEnv()
				cmd.Stdin = strings.NewReader("0 " + strings.Repeat("0", 40) + "\tpartial\n100644 " + oid + " 2\tpartial\n")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatal(err, string(out))
				}
			case "missing-blob":
				writeSnapshotFile(t, dir, "partial", "staged only")
				snapshotTestGit(t, dir, "add", "partial")
				oid := snapshotTestGit(t, dir, "rev-parse", ":partial")
				if err := os.Remove(filepath.Join(dir, ".git", "objects", oid[:2], oid[2:])); err != nil {
					t.Fatal(err)
				}
				writeSnapshotFile(t, dir, "partial", "worktree")
			case "nested-artifacts":
				e.artifacts = filepath.Join(dir, "snapshots")
			case "split index":
				snapshotTestGit(t, dir, "update-index", "--split-index")
				writeSnapshotFile(t, dir, "partial", "staged change")
				snapshotTestGit(t, dir, "add", "partial")
				backing, err := filepath.Glob(filepath.Join(dir, ".git", "sharedindex.*"))
				if err != nil || len(backing) == 0 {
					t.Fatal("missing split index backing files", err)
				}
				stamp := time.Unix(1600000000, 0)
				for _, path := range backing {
					if err := os.Chtimes(path, stamp, stamp); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() {
						if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(stamp) {
							t.Errorf("capture changed split index mtime: %s (%v)", path, err)
						}
					})
				}
			case "intent-to-add":
				writeSnapshotFile(t, dir, "planned", "not staged")
				snapshotTestGit(t, dir, "add", "--intent-to-add", "planned")
			}
			before := snapshotFiles(t, dir)
			if _, err := e.capture(t.Context()); err == nil {
				t.Fatal("incomplete snapshot accepted")
			} else if (name == "split index" || name == "intent-to-add") && !strings.Contains(err.Error(), name) {
				t.Fatalf("expected explicit rejection of %s: %v", name, err)
			}
			if !maps.Equal(before, snapshotFiles(t, dir)) {
				t.Fatal("failed capture changed source")
			}
		})
	}
}

func TestRestoreGitSnapshotUsesVerifiedCopy(t *testing.T) {
	_, e := snapshotFixture(t, "sha1")
	s, err := e.capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	path := filepath.Join(e.artifacts, s.ID)
	t.Setenv("REAL_GIT", git)
	t.Setenv("ORIGINAL_BUNDLE", path)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := `#!/bin/sh
set -e
case " $* " in
  *' bundle unbundle '*) rm "$ORIGINAL_BUNDLE"; echo replaced > "$ORIGINAL_BUNDLE" ;;
esac
exec "$REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "repo")
	if err := RestoreGitSnapshot(t.Context(), s, path, dest); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "replaced\n" {
		t.Fatal("original bundle was not replaced", err)
	}
	if snapshotTestGit(t, dest, "rev-parse", "HEAD") != s.Head {
		t.Fatal("unexpected restored commit")
	}
	if _, err := os.Stat(filepath.Join(dest, ".snapshot.bundle")); !os.IsNotExist(err) {
		t.Fatal("verified copy leaked into worktree", err)
	}
}
