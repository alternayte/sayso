//go:build e2e

package review_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alternayte/sayso/internal/audit"
	"github.com/alternayte/sayso/internal/runner"
)

// planRequests returns the texts of the model requests of the plan stage, in order.
func (e *env) planRequests() []string {
	var out []string
	for _, r := range e.model.Requests() {
		if strings.Contains(r.Body, "## Stage: plan") {
			out = append(out, r.Body)
		}
	}
	return out
}

// lastRound is the newest round of a pull request with its agent run.
func (e *env) lastRound(t *testing.T, n int) (round, run uuid.UUID) {
	t.Helper()
	err := e.Deps.Pool.QueryRow(context.Background(), `SELECT ro.id, ro.agent_run_id FROM rounds ro JOIN reviews rv ON rv.id = ro.review_id
		WHERE rv.pr_number = $1 ORDER BY ro.created_at DESC LIMIT 1`, n).Scan(&round, &run)
	if err != nil {
		t.Fatal(err)
	}
	return round, run
}

func TestSCN_RUN_028_PlanProbesSweep(t *testing.T) {
	e := real(t, "comment")
	if _, err := e.F.Settings.Set(context.Background(), audit.System, "max_parallel_sessions", []byte("2")); err != nil {
		t.Fatal(err)
	}
	pr := e.script(t, "e2e-probes", map[string]string{"ledger/ledger.go": noCheck})
	waitFor(t, 4*time.Minute, "round 1", func() bool { return e.rounds(t, "acme/payments", pr.Number, "done") == 1 })
	round, run := e.lastRound(t, pr.Number)
	var raw []byte
	if err := e.Deps.Pool.QueryRow(context.Background(), `SELECT hypotheses FROM rounds WHERE id = $1`, round).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var hyps []runner.Hypothesis
	_ = json.Unmarshal(raw, &hyps)
	if len(hyps) != 2 || hyps[0].Outcome != "finding" || len(hyps[0].CandidateIDs) != 1 ||
		hyps[1].Outcome != "dismissed" || !strings.Contains(hyps[1].Detail, "one goroutine") {
		t.Fatalf("hypotheses %+v", hyps)
	}
	// Sessions run at most two at a time.
	rows, err := e.Deps.Pool.Query(context.Background(), `SELECT stage, status FROM run_events WHERE run_id = $1 AND type = 'note' AND name = 'stage' ORDER BY seq`, run)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	running, most := 0, 0
	seen := map[string]bool{}
	for rows.Next() {
		var stage, status string
		if err := rows.Scan(&stage, &status); err != nil {
			t.Fatal(err)
		}
		if status == "started" {
			running++
			seen[stage] = true
		} else {
			running--
		}
		most = max(most, running)
	}
	for _, s := range []string{"plan", "probe-H1", "probe-H2", "sweep", "challenge"} {
		if !seen[s] {
			t.Fatalf("stage %s did not run; stages %v", s, seen)
		}
	}
	if seen["ledger"] {
		t.Fatal("a ledger stage ran without open findings")
	}
	if most > 2 {
		t.Fatalf("%d sessions ran at the same time; the limit is 2", most)
	}
	if n := e.Count(t, `SELECT count(*) FROM findings WHERE title = 'Post accepts a negative amount' AND status = 'open' AND comment_id IS NOT NULL`); n != 1 {
		t.Fatal("the probe finding is not posted")
	}
}

func TestSCN_RUN_029_DuplicateIsWithdrawn(t *testing.T) {
	e := real(t, "comment")
	pr := e.script(t, "e2e-duplicate", map[string]string{"ledger/ledger.go": noCheck})
	waitFor(t, 4*time.Minute, "round 1", func() bool { return e.rounds(t, "acme/payments", pr.Number, "done") == 1 })
	if n := len(e.sayso(pr.Number)); n != 1 {
		t.Fatalf("%d comments on the pull request, want 1", n)
	}
	if n := e.Count(t, `SELECT count(*) FROM findings f JOIN finding_events fe ON fe.finding_id = f.id
		WHERE f.title = 'Negative amounts reach the balance' AND f.status = 'withdrawn' AND f.comment_id IS NULL AND fe.reason LIKE 'duplicate of c1:%'`); n != 1 {
		t.Fatal("the duplicate is not withdrawn with its reason")
	}
}

func TestSCN_RUN_030_FocusOnNewCommits(t *testing.T) {
	e := real(t, "comment")
	pr := e.script(t, "e2e-probes", map[string]string{"ledger/ledger.go": noCheck})
	waitFor(t, 4*time.Minute, "round 1", func() bool { return e.rounds(t, "acme/payments", pr.Number, "done") == 1 })
	if p := e.planRequests(); len(p) == 0 || strings.Contains(p[0], "Changes since the last review") {
		t.Fatal("the first round has no plan request, or one with a since diff")
	}
	first := len(e.planRequests())
	e.push(t, pr.Number, map[string]string{"ledger/fees.go": "package ledger\n\n// Fee is the fee in cents.\nconst Fee = 30\n"})
	waitFor(t, 4*time.Minute, "round 2", func() bool { return e.rounds(t, "acme/payments", pr.Number, "done") == 2 })
	p := e.planRequests()[first]
	if !strings.Contains(p, "Changes since the last review") || !strings.Contains(p, "const Fee = 30") {
		t.Fatal("the plan input of round 2 has no diff since the previous head")
	}
	second := len(e.planRequests())
	if _, code := e.GitHub.PushFiles("acme/payments", pr.Number, true, map[string]string{"ledger/ledger.go": noCheck}); code != http.StatusOK {
		t.Fatalf("force-push: %d", code)
	}
	waitFor(t, 4*time.Minute, "round 3", func() bool { return e.rounds(t, "acme/payments", pr.Number, "done") == 3 })
	if p := e.planRequests()[second]; strings.Contains(p, "Changes since the last review") {
		t.Fatal("the plan input after a force-push has a since diff")
	}
}
