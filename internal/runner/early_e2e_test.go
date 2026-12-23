//go:build e2e

package runner_test

import (
	"strings"
	"testing"

	fakegh "github.com/alternayte/sayso/internal/fakes/github"
)

// Issue #40: the run of an early review builds the head from the base and
// the patch, and the plan stage gets the change from the earlier attempt.
// A patch whose tree is not tree_sha fails the run before any stage.
func TestEarlyReviewBuildsHead(t *testing.T) {
	h := newHarness(t)
	ledger, err := h.e.GitHub.FileAt("acme/payments", "ledger/ledger.go", "main")
	if err != nil {
		t.Fatal(err)
	}
	attempt1 := map[string]string{"ledger/ledger.go": ledger + "\n// attempt one\n", "assets/logo.bin": "\x00\x01\x02binary"}
	attempt2 := map[string]string{"ledger/ledger.go": ledger + "\n// attempt two\n", "assets/logo.bin": "\x00\x01\x02binary"}
	o := h.start(t, runOpts{script: "[script:review-basic]", pull: fakegh.PullOptions{Files: attempt2}, early: &earlyOpts{previous: attempt1}})
	mustStatus(t, o, "done")
	plans := h.requests("plan")
	if len(plans) == 0 {
		t.Fatal("no plan request")
	}
	text := mustJSON(plans[0])
	for _, want := range []string{"Change without a pull request", "Early change", "Changes since the earlier attempt", "-// attempt one", "+// attempt two"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the plan input has no %q", want)
		}
	}

	before := len(h.model.Requests())
	bad := h.start(t, runOpts{script: "[script:review-basic]", pull: fakegh.PullOptions{Files: attempt2}, early: &earlyOpts{wrongTree: true}})
	mustStatus(t, bad, "failed")
	if !strings.Contains(bad.run.ExitReason, "not tree_sha") || len(h.model.Requests()) != before {
		t.Fatalf("wrong tree: exit %q, %d model requests", bad.run.ExitReason, len(h.model.Requests())-before)
	}
}
