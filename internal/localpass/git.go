// Package localpass is the developer side of Sayso: the sayso login and
// sayso review commands that a coding agent runs before a push.
package localpass

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// Git runs git in one working tree.
type Git struct {
	Dir string
}

func (g Git) run(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = g.Dir
	cmd.Env = append(os.Environ(), env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func (g Git) line(ctx context.Context, args ...string) (string, error) {
	out, err := g.run(ctx, nil, args...)
	return strings.TrimSpace(out), err
}

// GitDir is the git directory of the working tree. Each worktree has its
// own.
func (g Git) GitDir(ctx context.Context) (string, error) {
	return g.line(ctx, "rev-parse", "--absolute-git-dir")
}

// Branch is the checked-out branch, or "" for a detached head.
func (g Git) Branch(ctx context.Context) (string, error) {
	b, err := g.line(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return "", nil
	}
	return b, nil
}

var remotePattern = regexp.MustCompile(`(?:^git@[^:]+:|^ssh://[^/]+/|^https?://[^/]+/)([^/]+/[^/]+?)(?:\.git)?/?$`)

// Repository is owner/name of the remote origin.
func (g Git) Repository(ctx context.Context) (string, error) {
	u, err := g.line(ctx, "remote", "get-url", "origin")
	if err != nil {
		return "", errors.New("the working tree has no remote origin: give --repository owner/name")
	}
	m := remotePattern.FindStringSubmatch(u)
	if m == nil {
		return "", fmt.Errorf("the remote origin %q is not a GitHub repository: give --repository owner/name", u)
	}
	return m[1], nil
}

// MergeBase fetches the base branch from origin and returns the merge base
// of HEAD and origin/<base>. When the fetch fails, it uses the local copy
// of origin/<base>.
func (g Git) MergeBase(ctx context.Context, base string) (string, error) {
	if _, err := g.run(ctx, nil, "fetch", "--quiet", "origin", base); err != nil {
		if _, err := g.line(ctx, "rev-parse", "--verify", "--quiet", "origin/"+base); err != nil {
			return "", fmt.Errorf("cannot fetch origin/%s and have no local copy of it", base)
		}
	}
	return g.line(ctx, "merge-base", "HEAD", "origin/"+base)
}

// Snapshot is the content of the working tree as git add -A would commit
// it.
type Snapshot struct {
	Tree  string
	Patch []byte
}

// Snapshot writes the working tree, with untracked files that .gitignore
// does not exclude, into a temporary index. It returns the tree and the
// binary patch from base to that tree. The real index stays as it is.
func (g Git) Snapshot(ctx context.Context, base string) (Snapshot, error) {
	gitDir, err := g.GitDir(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	f, err := os.CreateTemp(gitDir, "sayso-index-")
	if err != nil {
		return Snapshot{}, err
	}
	index := f.Name()
	_ = f.Close()
	defer func() { _ = os.Remove(index) }()
	// Start from the real index, so git add reuses its stat cache.
	if b, err := os.ReadFile(filepath.Join(gitDir, "index")); err == nil {
		if err := os.WriteFile(index, b, 0o600); err != nil {
			return Snapshot{}, err
		}
	} else {
		_ = os.Remove(index)
	}
	env := []string{"GIT_INDEX_FILE=" + index}
	top, err := g.line(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return Snapshot{}, err
	}
	if _, err := (Git{Dir: top}).run(ctx, env, "add", "-A", "."); err != nil {
		return Snapshot{}, err
	}
	tree, err := (Git{Dir: top}).run(ctx, env, "write-tree")
	if err != nil {
		return Snapshot{}, err
	}
	s := Snapshot{Tree: strings.TrimSpace(tree)}
	patch, err := g.run(ctx, nil, "diff", "--binary", "--full-index", "--no-color", "--no-ext-diff", "--no-renames", base, s.Tree)
	if err != nil {
		return Snapshot{}, err
	}
	s.Patch = []byte(patch)
	return s, nil
}

// Subject is the subject of the newest commit after base, or "".
func (g Git) Subject(ctx context.Context, base string) string {
	s, err := g.line(ctx, "log", "-1", "--format=%s", base+"..HEAD")
	if err != nil {
		return ""
	}
	return s
}
