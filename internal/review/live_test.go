package review_test

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fakegh "github.com/alternayte/sayso/internal/fakes/github"
	"github.com/alternayte/sayso/internal/runner"
	"github.com/alternayte/sayso/internal/runner/runnertest"
)

const fixB = `--- a/internal/money/split.go
+++ b/internal/money/split.go
@@ -3,3 +3,3 @@
 func Split() {}
 // a
-// b
+// b fixed
`

func (e *env) summaryBody(n int) string {
	for _, c := range e.GitHub.IssueComments("acme/payments", n) {
		if strings.HasPrefix(c.Body, "<!-- sayso:summary -->") {
			return c.Body
		}
	}
	return ""
}

// Issue #33: a fix run shows Now, a push during it waits for it, its
// commit names its cause in trailers, and the round after the merge of the
// fix pull request names the fix.
func TestLiveStateFixRunAndCommits(t *testing.T) {
	s := &scripted{}
	hold := make(chan struct{})
	var mu sync.Mutex
	patch := true
	e := start(t, func(spec runner.Spec) runnertest.Answer {
		if spec.Kind != "fix" {
			return s.script(spec)
		}
		mu.Lock()
		defer mu.Unlock()
		r := &runner.Result{FixResults: []runner.FixResult{{FindingID: "S-1", Status: "fixed"}}}
		if patch {
			r.Patches = []runner.Patch{{FindingID: "S-1", Title: "Keep the cent", Description: "Adds the remainder.", Diff: fixB}}
		}
		return runnertest.Answer{Result: r, Hold: hold}
	}, nil)
	s.set(withFindings(rounding(3)))
	pr := e.openWith(t, splitFile("func Split() {}", "// a", "// b"))
	waitFor(t, 60*time.Second, "round 1", func() bool { return e.rounds(t, "acme/payments", pr.Number, "done") == 1 })
	s.set(nil)

	e.comment(t, pr.Number, "dev-alice", "/sayso fix S-1")
	waitFor(t, 60*time.Second, "the Now line of the fix run", func() bool {
		return strings.Contains(e.summaryBody(pr.Number), "**Now:** fix run for S-1, started ")
	})
	if _, code := e.GitHub.Push("acme/payments", pr.Number, false); code != http.StatusOK {
		t.Fatal(code)
	}
	head := e.head(pr.Number)
	waitFor(t, 30*time.Second, "the round waits for the fix run", func() bool {
		c := e.check(head)
		return c.Status == "queued" && c.Title == "Waits for the fix run of S-1 to finish" &&
			strings.Contains(e.summaryBody(pr.Number), "**Next:** review of `"+head[:7]+"`. Waits for the fix run of S-1 to finish")
	})
	close(hold)
	branch := "sayso/fix/" + strconv.Itoa(pr.Number) + "-1"
	var fix fakegh.Pull
	waitFor(t, 60*time.Second, "the fix pull request", func() bool {
		for _, p := range e.GitHub.Pulls("acme/payments") {
			if p.HeadRef == branch {
				fix = p
				return true
			}
		}
		return false
	})
	waitFor(t, 60*time.Second, "round 2 after the fix run", func() bool { return e.rounds(t, "acme/payments", pr.Number, "done") == 2 })
	if _, code := e.GitHub.FastForward("acme/payments", pr.Number, branch); code != http.StatusOK {
		t.Fatal(code)
	}
	waitFor(t, 60*time.Second, "round 3 after the merge", func() bool { return e.rounds(t, "acme/payments", pr.Number, "done") == 3 })
	body := e.summaryBody(pr.Number)
	if !strings.Contains(body, "**Commits since the last round**") || !strings.Contains(body, "Acme Bot: fix of S-1 from #"+strconv.Itoa(fix.Number)) {
		t.Fatalf("the summary does not name the fix commit:\n%s", body)
	}

	// A fix run that keeps no fix shows its failure in the Last line.
	mu.Lock()
	patch = false
	mu.Unlock()
	e.comment(t, pr.Number, "dev-alice", "/sayso fix S-1")
	waitFor(t, 60*time.Second, "the Last line of the failed fix run", func() bool {
		return strings.Contains(e.summaryBody(pr.Number), "**Last:** The fix run for S-1 failed: no fix passed the check. [Run](")
	})
}

// Issue #33: a pull request that becomes a draft during the debounce ends
// the round as skipped, and its check run is skipped, not neutral.
func TestLiveStateDraftDuringDebounceSkips(t *testing.T) {
	e := start(t, nil, map[string]any{"debounce_seconds": 3})
	pr := e.open(t, "acme/payments")
	head := e.head(pr.Number)
	waitFor(t, 10*time.Second, "the queued check", func() bool { return e.check(head).Status == "queued" })
	e.GitHub.SetPull("acme/payments", pr.Number, func(p *fakegh.Pull) { p.Draft = true })
	waitFor(t, 30*time.Second, "the skipped round", func() bool {
		c := e.check(head)
		return e.rounds(t, "acme/payments", pr.Number, "skipped") == 1 && c.Conclusion == "skipped" && c.Title == "Review skipped"
	})
	if n := len(e.sr.Started()); n != 0 {
		t.Fatalf("agent runs: %d", n)
	}
}

// Issue #39: a head commit with a Factoree-Run trailer starts its round
// with no debounce. A push without it, or with the key outside the last
// paragraph, waits for the debounce.
func TestFactoreeRunSkipsDebounce(t *testing.T) {
	s := &scripted{}
	e := start(t, s.script, map[string]any{"debounce_seconds": 90})
	trailer := "Split keeps the remainder\n\nFactoree-Cause: sayso S-2\nFactoree-Run: https://factoree.example.test/runs/1\n"
	pr := e.GitHub.OpenPull("acme/payments", fakegh.PullOptions{Author: "dev-alice", Message: trailer, Files: splitFile("func Split() {}", "// a")})
	if _, code := e.GitHub.PullEvent("acme/payments", pr.Number, "opened", nil); code != http.StatusOK {
		t.Fatal(code)
	}
	waitFor(t, 30*time.Second, "round 1 with no debounce", func() bool { return e.rounds(t, "acme/payments", pr.Number, "done") == 1 })

	if _, code := e.GitHub.PushMessage("acme/payments", pr.Number, false, trailer, splitFile("func Split() {}", "// b")); code != http.StatusOK {
		t.Fatal(code)
	}
	waitFor(t, 30*time.Second, "round 2 with no debounce", func() bool { return e.rounds(t, "acme/payments", pr.Number, "done") == 2 })

	for _, msg := range []string{"Update", "Split\n\nFactoree-Run: https://factoree.example.test/runs/1\n\nMore text.\n"} {
		if _, code := e.GitHub.PushMessage("acme/payments", pr.Number, false, msg, splitFile("func Split() {}", "// "+strconv.Itoa(len(msg)))); code != http.StatusOK {
			t.Fatal(code)
		}
		head := e.head(pr.Number)
		waitFor(t, 30*time.Second, "the debounce of "+head[:7], func() bool {
			c := e.check(head)
			return c.Status == "queued" && strings.HasSuffix(c.Title, "after the 90 s debounce")
		})
	}
}

// Issue #39: the trailer on a pull request from a fork does not remove the
// debounce: an outside author cannot start rounds at will.
func TestFactoreeRunFromForkKeepsDebounce(t *testing.T) {
	e := start(t, nil, map[string]any{"debounce_seconds": 90})
	pr := e.GitHub.OpenPull("acme/payments", fakegh.PullOptions{Author: "dev-alice", Message: "Change\n\nFactoree-Run: https://factoree.example.test/runs/1\n",
		Files: splitFile("func Split() {}", "// fork")})
	e.GitHub.SetFork("acme/payments", pr.Number)
	if _, code := e.GitHub.PullEvent("acme/payments", pr.Number, "opened", nil); code != http.StatusOK {
		t.Fatal(code)
	}
	head := e.head(pr.Number)
	waitFor(t, 30*time.Second, "the debounce", func() bool {
		c := e.check(head)
		return c.Status == "queued" && strings.HasSuffix(c.Title, "after the 90 s debounce")
	})
}
