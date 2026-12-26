package review_test

import (
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alternayte/sayso/internal/app/apptest"
	"github.com/alternayte/sayso/internal/localpass"
)

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=dev-alice", "GIT_AUTHOR_EMAIL=dev-alice@acme.test", "GIT_COMMITTER_NAME=dev-alice", "GIT_COMMITTER_EMAIL=dev-alice@acme.test")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// The CLI in a clone: --local writes the pack, --early starts an early
// review and returns, status waits for the result and says whether a push
// reuses it, and a change after the early review shows as a changed tree.
func TestCLIReviewCommands(t *testing.T) {
	e := start(t, (&earlyScript{}).script, nil)
	session, _ := e.SignIn(t, "dev-alice")
	var tok struct {
		Token string `json:"token"`
	}
	if c := apptest.JSON(t, session, http.MethodPost, e.Base+"/api/v1/personal-tokens", map[string]string{"name": "laptop"}, &tok); c != http.StatusCreated {
		t.Fatalf("token: %d", c)
	}
	work := t.TempDir()
	gitIn(t, work, "clone", "-q", e.GitHub.Repo("acme/payments").Dir(), ".")
	gitIn(t, work, "checkout", "-q", "-b", "split-remainder")
	if err := os.MkdirAll(filepath.Join(work, filepath.Dir(splitPath)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, splitPath), []byte("package money\n\nfunc Split() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	r := &localpass.Review{Git: localpass.Git{Dir: work}, Client: &localpass.Client{URL: e.Base, Token: tok.Token}, Login: "dev-alice",
		Out: &out, Repository: "acme/payments", Poll: 200 * time.Millisecond}

	if err := r.Local(t.Context()); err != nil {
		t.Fatal(err)
	}
	sweep, err := os.ReadFile(filepath.Join(work, ".git", "sayso", "pack", "sweep.md"))
	if err != nil || !strings.Contains(string(sweep), "## Stage: sweep") || !strings.Contains(out.String(), "Pull request: none yet") {
		t.Fatalf("local pack: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := r.Local(t.Context()); err != nil || !strings.Contains(out.String(), "The pack is the same") {
		t.Fatalf("second local pass: %v\n%s", err, out.String())
	}

	out.Reset()
	if err := r.Early(t.Context(), ""); err != nil || !strings.Contains(out.String(), "is queued") {
		t.Fatalf("early: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := r.Status(t.Context(), true); err != nil || !strings.Contains(out.String(), "Verdict: looks_good") ||
		!strings.Contains(out.String(), "A push now reuses this result") {
		t.Fatalf("status: %v\n%s", err, out.String())
	}
	if n := e.Count(t, `SELECT count(*) FROM early_reviews WHERE requested_by = 'dev-alice'`); n != 1 {
		t.Fatalf("early reviews of dev-alice: %d", n)
	}

	if err := os.WriteFile(filepath.Join(work, "NOTES.md"), []byte("notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := r.Status(t.Context(), false); err != nil || !strings.Contains(out.String(), "The tree changed, a push gets a normal round") {
		t.Fatalf("status after a change: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := r.Early(t.Context(), ""); err != nil || !strings.Contains(out.String(), "It replaces early review") {
		t.Fatalf("second early: %v\n%s", err, out.String())
	}
}
