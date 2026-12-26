package localpass

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=dev", "GIT_AUTHOR_EMAIL=dev@acme.test", "GIT_COMMITTER_NAME=dev", "GIT_COMMITTER_EMAIL=dev@acme.test")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The snapshot tree is the tree that git add -A and a commit give, the
// patch turns the base into that tree, and the real index stays as it is.
// Sayso posts an early review on a pull request only when these trees are
// the same.
func TestSnapshotMatchesTheCommit(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	write(t, filepath.Join(dir, ".gitignore"), "bin/\n")
	write(t, filepath.Join(dir, "money/split.go"), "package money\n")
	write(t, filepath.Join(dir, "logo.bin"), "\x00\x01\x02")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "base")
	base := git(t, dir, "rev-parse", "HEAD")

	write(t, filepath.Join(dir, "money/split.go"), "package money\n\nfunc Split() {}\n")
	write(t, filepath.Join(dir, "money/split_test.go"), "package money\n")
	write(t, filepath.Join(dir, "logo.bin"), "\x00\x03")
	write(t, filepath.Join(dir, "bin/sayso"), "binary")
	if err := os.Remove(filepath.Join(dir, ".gitignore")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, ".gitignore"), "bin/\n# changed\n")
	git(t, dir, "add", "money/split.go")
	staged := git(t, dir, "diff", "--cached", "--name-only")

	snap, err := (Git{Dir: filepath.Join(dir, "money")}).Snapshot(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	if got := git(t, dir, "diff", "--cached", "--name-only"); got != staged {
		t.Fatalf("the real index changed: %q, want %q", got, staged)
	}

	other := t.TempDir()
	git(t, other, "clone", "-q", dir, ".")
	git(t, other, "checkout", "-q", base)
	patch := filepath.Join(t.TempDir(), "change.patch")
	if err := os.WriteFile(patch, snap.Patch, 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, other, "apply", "--index", "--binary", patch)
	if tree := git(t, other, "write-tree"); tree != snap.Tree {
		t.Fatalf("base plus patch: %s, want %s", tree, snap.Tree)
	}

	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "change")
	if tree := git(t, dir, "rev-parse", "HEAD^{tree}"); tree != snap.Tree {
		t.Fatalf("commit tree %s, snapshot tree %s", tree, snap.Tree)
	}
}

func TestRepositoryFromRemote(t *testing.T) {
	for u, want := range map[string]string{
		"git@github.com:acme/payments.git":           "acme/payments",
		"https://github.com/acme/payments":           "acme/payments",
		"https://github.com/acme/payments.git":       "acme/payments",
		"ssh://git@github.example.test/acme/web.git": "acme/web",
	} {
		m := remotePattern.FindStringSubmatch(u)
		if m == nil || m[1] != want {
			t.Errorf("%s: %v, want %s", u, m, want)
		}
	}
}
