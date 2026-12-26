package review_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/client"

	"github.com/alternayte/sayso/internal/app/apptest"
	fakegh "github.com/alternayte/sayso/internal/fakes/github"
	"github.com/alternayte/sayso/internal/github"
	"github.com/alternayte/sayso/internal/review"
	"github.com/alternayte/sayso/internal/review/signals"
	"github.com/alternayte/sayso/internal/runner"
	"github.com/alternayte/sayso/internal/runner/runnertest"
)

// earlyScript answers early review runs with the next result, and holds a
// run while hold is set.
type earlyScript struct {
	mu   sync.Mutex
	next *runner.Result
	// pull is the result of a round of a pull request.
	pull *runner.Result
	hold chan struct{}
	runs int
}

func (s *earlyScript) set(r *runner.Result) {
	s.mu.Lock()
	s.next = r
	s.mu.Unlock()
}

func (s *earlyScript) script(spec runner.Spec) runnertest.Answer {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs++
	r := s.next
	if spec.EarlyReview == nil {
		r = s.pull
	}
	if r == nil {
		r = lookGood()
	}
	return runnertest.Answer{Result: r, Hold: s.hold}
}

// earlyBody is a request for the change files of acme/payments.
func (e *env) earlyBody(files map[string]string, title string) map[string]any {
	base, tree, patch := e.GitHub.Patch("acme/payments", files)
	sum := sha256.Sum256(patch)
	return map[string]any{"repository": "acme/payments", "base_sha": base, "tree_sha": tree, "patch": patch, "patch_sha256": hex.EncodeToString(sum[:]),
		"title": title, "run_url": "https://factoree.example.test/runs/1"}
}

func (e *env) requestEarly(t *testing.T, c *http.Client, key string, body map[string]any) (review.EarlyCreated, int) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, e.Base+"/api/v1/service/early-reviews", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out review.EarlyCreated
	_ = json.NewDecoder(res.Body).Decode(&out)
	return out, res.StatusCode
}

func (e *env) earlyResult(t *testing.T, c *http.Client, id string) review.EarlyResult {
	t.Helper()
	var r review.EarlyResult
	if code := apptest.JSON(t, c, http.MethodGet, e.Base+"/api/v1/service/early-reviews/"+id, nil, &r); code != http.StatusOK {
		t.Fatalf("early result: %d", code)
	}
	return r
}

func (e *env) waitEarly(t *testing.T, c *http.Client, id string) review.EarlyResult {
	t.Helper()
	var r review.EarlyResult
	waitFor(t, 60*time.Second, "early review "+id, func() bool {
		r = e.earlyResult(t, c, id)
		return r.Status == "done" || r.Status == "failed" || r.Status == "cancelled" || r.Status == "budget_exceeded"
	})
	return r
}

func confirmedBlocker() runner.Finding {
	f := rounding(3)
	f.Severity = "blocker"
	f.Evidence = runner.Evidence{Kind: "test", Detail: "TestSplitRemainder fails.", TestPath: ".sayso-tests/split_test.go"}
	f.Challenge = &runner.Challenge{Outcome: "confirmed", Reason: "The test fails."}
	return f
}

// writes counts the GitHub requests that change something.
func (e *env) writes() int {
	n := 0
	for _, r := range e.GitHub.Requests() {
		if r.Method != http.MethodGet && !strings.Contains(r.Path, "/access_tokens") {
			n++
		}
	}
	return n
}

// Issue #40: an early review finds a blocker and writes nothing to GitHub;
// one key gives one early review; a pull request with the same merge base
// and tree gets the stored result with no second agent run; the next push
// gets a normal round.
func TestEarlyReviewPostsOnSameContent(t *testing.T) {
	s := &earlyScript{}
	e := start(t, s.script, nil)
	c, _ := e.serviceKey(t, "factoree")
	s.set(withFindings(confirmedBlocker()))
	files := splitFile("func Split() {}", "// a", "// b")
	body := e.earlyBody(files, "Split keeps the remainder")

	before := e.writes()
	created, code := e.requestEarly(t, c, "run-1/1", body)
	if code != http.StatusAccepted || created.ID == "" {
		t.Fatalf("request: %d %+v", code, created)
	}
	r := e.waitEarly(t, c, created.ID)
	if r.Status != "done" || r.Verdict != "blocking" || len(r.Findings) != 1 || r.Findings[0].ID != "S-1" || !r.Findings[0].Blocking ||
		r.Findings[0].Challenge.Outcome != "confirmed" || r.Findings[0].Evidence.Kind != "test" || r.Posted != nil {
		t.Fatalf("early result: %+v", r)
	}
	if n := e.writes(); n != before || len(e.GitHub.CheckRuns()) != 0 || len(e.GitHub.Pulls("acme/payments")) != 0 {
		t.Fatalf("the early review wrote to GitHub: %d writes, %d check runs", n-before, len(e.GitHub.CheckRuns()))
	}

	again, code := e.requestEarly(t, c, "run-1/1", body)
	if code != http.StatusAccepted || again.ID != created.ID || e.Count(t, `SELECT count(*) FROM agent_runs`) != 1 {
		t.Fatalf("same key: %d %+v", code, again)
	}
	other := e.earlyBody(files, "Another title")
	if _, code := e.requestEarly(t, c, "run-1/1", other); code != http.StatusConflict {
		t.Fatalf("same key, other content: %d", code)
	}
	bad := e.earlyBody(files, "Split keeps the remainder")
	bad["patch_sha256"] = strings.Repeat("0", 64)
	if _, code := e.requestEarly(t, c, "run-1/2", bad); code != http.StatusUnprocessableEntity {
		t.Fatalf("wrong patch SHA-256: %d", code)
	}
	// A key limited to acme/web can neither request nor read an early
	// review of acme/payments.
	admin, _ := e.SignIn(t, "octo-admin")
	var limited struct {
		Key string `json:"key"`
	}
	if code := apptest.JSON(t, admin, http.MethodPost, e.Base+"/api/v1/service-keys", map[string]any{"name": "web-only", "repositories": []string{"acme/web"}}, &limited); code != http.StatusCreated {
		t.Fatalf("limited key: %d", code)
	}
	web := &http.Client{Transport: keyClient{limited.Key}}
	if _, code := e.requestEarly(t, web, "run-1/4", e.earlyBody(files, "Out of scope")); code != http.StatusForbidden {
		t.Fatalf("limited key request: %d", code)
	}
	if code := apptest.JSON(t, web, http.MethodGet, e.Base+"/api/v1/service/early-reviews/"+created.ID, nil, nil); code != http.StatusNotFound {
		t.Fatalf("limited key read: %d", code)
	}
	e.SQL(t, `UPDATE repositories SET mode = 'shadow' WHERE full_name = 'acme/web'`)
	shadow := e.earlyBody(files, "Web change")
	shadow["repository"] = "acme/web"
	if _, code := e.requestEarly(t, c, "run-1/3", shadow); code != http.StatusUnprocessableEntity {
		t.Fatalf("shadow mode: %d", code)
	}

	pr := e.openWith(t, files)
	waitFor(t, 60*time.Second, "the posted check", func() bool {
		ch := e.check(e.head(pr.Number))
		return ch.Status == "completed" && ch.Conclusion == "failure"
	})
	if n := len(e.sayso(pr.Number)); n != 1 {
		t.Fatalf("inline comments: %d", n)
	}
	if !strings.Contains(e.summaryBody(pr.Number), "S-1") {
		t.Fatal("the summary does not name S-1")
	}
	if e.rounds(t, "acme/payments", pr.Number, "") != 1 || e.Count(t, `SELECT count(*) FROM agent_runs`) != 1 {
		t.Fatal("the pull request got a second round or agent run")
	}
	if r := e.earlyResult(t, c, created.ID); r.Posted == nil || r.Posted.PullRequest != pr.Number || r.Posted.HeadSHA != e.head(pr.Number) {
		t.Fatalf("posted: %+v", r.Posted)
	}

	// The next push gets a normal round that lists the commits since.
	s.set(nil)
	e.push(t, pr.Number, splitFile("func Split() {}", "// a", "// b", "// c"))
	waitFor(t, 60*time.Second, "round 2", func() bool { return e.rounds(t, "acme/payments", pr.Number, "done") == 2 })
	if e.Count(t, `SELECT count(*) FROM agent_runs`) != 2 || e.Count(t, `SELECT count(*) FROM rounds WHERE commits IS NOT NULL AND trigger = 'push'`) != 1 {
		t.Fatal("round 2 is not a normal round with the commits since round 1")
	}
}

// Issue #40: an early review that names an earlier one keeps its S-<n>:
// fixed after a repair, open and blocking without one. A draft with the
// same content gets the result, and stays at one round when it becomes
// ready. One more changed line gets a normal round.
func TestEarlyReviewAttemptsAndDraft(t *testing.T) {
	s := &earlyScript{}
	e := start(t, s.script, nil)
	c, _ := e.serviceKey(t, "factoree")
	s.set(withFindings(confirmedBlocker()))
	first, _ := e.requestEarly(t, c, "run-2/1", e.earlyBody(splitFile("func Split() {}", "// a"), "Split v1"))
	e.waitEarly(t, c, first.ID)

	// No repair: the repeat has no challenge of its own and keeps the mark.
	repeat := confirmedBlocker()
	repeat.SameAs, repeat.Challenge = "S-1", nil
	s.set(withFindings(repeat))
	body := e.earlyBody(splitFile("func Split() {}", "// a", "// x"), "Split v2")
	body["previous_id"] = first.ID
	same, _ := e.requestEarly(t, c, "run-2/2", body)
	if r := e.waitEarly(t, c, same.ID); len(r.Findings) != 1 || r.Findings[0].ID != "S-1" || r.Findings[0].Status != "open" || !r.Findings[0].Blocking {
		t.Fatalf("attempt without repair: %+v", r)
	}

	// A repair: the ledger stage marks S-1 fixed.
	fixed := lookGood()
	fixed.LedgerUpdates = []runner.LedgerUpdate{{FindingID: "S-1", Status: "fixed", Reason: "The remainder is added."}}
	s.set(fixed)
	files := splitFile("func Split() { add() }", "// a")
	body = e.earlyBody(files, "Split v3")
	body["previous_id"] = same.ID
	repaired, _ := e.requestEarly(t, c, "run-2/3", body)
	r := e.waitEarly(t, c, repaired.ID)
	if len(r.Findings) != 1 || r.Findings[0].ID != "S-1" || r.Findings[0].Status != "fixed" || r.Verdict != "looks_good" {
		t.Fatalf("attempt with repair: %+v", r)
	}

	s.set(nil)
	draft := e.GitHub.OpenPull("acme/payments", fakegh.PullOptions{Author: "dev-alice", Draft: true, Files: files})
	if _, code := e.GitHub.PullEvent("acme/payments", draft.Number, "opened", nil); code != http.StatusOK {
		t.Fatal(code)
	}
	waitFor(t, 60*time.Second, "the posted check of the draft", func() bool {
		ch := e.check(e.head(draft.Number))
		return ch.Status == "completed" && ch.Conclusion == "success"
	})
	e.GitHub.SetPull("acme/payments", draft.Number, func(p *fakegh.Pull) { p.Draft = false })
	if _, code := e.GitHub.PullEvent("acme/payments", draft.Number, "ready_for_review", nil); code != http.StatusOK {
		t.Fatal(code)
	}
	time.Sleep(3 * time.Second)
	if n := e.rounds(t, "acme/payments", draft.Number, ""); n != 1 || e.Count(t, `SELECT count(*) FROM agent_runs`) != 3 {
		t.Fatalf("rounds of the draft after ready: %d", n)
	}

	more := e.openWith(t, splitFile("func Split() { add() }", "// a", "// one more"))
	waitFor(t, 60*time.Second, "a normal round", func() bool { return e.rounds(t, "acme/payments", more.Number, "done") == 1 })
	if e.Count(t, `SELECT count(*) FROM agent_runs`) != 4 {
		t.Fatal("one more changed line did not get its own agent run")
	}
}

// Issue #40: a pull request that opens while its early review runs shows
// one check run, in progress and then complete, and one agent run. An
// early review for a pull request that nobody pushes leaves its ledger and
// summary as they were.
func TestEarlyReviewWhilePullOpens(t *testing.T) {
	s := &earlyScript{}
	e := start(t, s.script, nil)
	c, _ := e.serviceKey(t, "factoree")

	base := e.openWith(t, splitFile("func Split() {}", "// base"))
	waitFor(t, 60*time.Second, "the round of the first pull request", func() bool { return e.rounds(t, "acme/payments", base.Number, "done") == 1 })
	summary := e.summaryBody(base.Number)
	s.set(withFindings(confirmedBlocker()))
	body := e.earlyBody(splitFile("func Split() {}", "// unpushed"), "Never pushed")
	body["pull_request"] = base.Number
	unpushed, _ := e.requestEarly(t, c, "run-3/1", body)
	e.waitEarly(t, c, unpushed.ID)
	if e.summaryBody(base.Number) != summary || e.Count(t, `SELECT count(*) FROM findings f JOIN reviews rv ON rv.id = f.review_id WHERE rv.pr_number = $1`, base.Number) != 0 {
		t.Fatal("an early review that was not posted changed the pull request")
	}

	hold := make(chan struct{})
	s.mu.Lock()
	s.hold = hold
	s.mu.Unlock()
	files := splitFile("func Split() {}", "// claimed")
	running, _ := e.requestEarly(t, c, "run-3/2", e.earlyBody(files, "Claimed"))
	waitFor(t, 30*time.Second, "the early review runs", func() bool { return e.earlyResult(t, c, running.ID).Status == "running" })
	pr := e.openWith(t, files)
	waitFor(t, 30*time.Second, "the check in progress", func() bool { return e.check(e.head(pr.Number)).Status == "in_progress" })
	close(hold)
	waitFor(t, 60*time.Second, "the check complete", func() bool { return e.check(e.head(pr.Number)).Status == "completed" })
	n := 0
	for _, ch := range e.GitHub.CheckRuns() {
		if ch.HeadSHA == e.head(pr.Number) {
			n++
		}
	}
	if n != 1 || e.Count(t, `SELECT count(*) FROM agent_runs WHERE round_id = (SELECT round_id FROM early_reviews WHERE idempotency_key = 'run-3/2')`) != 1 ||
		e.rounds(t, "acme/payments", pr.Number, "") != 1 {
		t.Fatalf("check runs on the head: %d", n)
	}
}

// Issue #40: a new request of the same run cancels its early review that
// still runs. An early review with no pull request numbers its own
// findings, and they get their final numbers from the pull request when
// Sayso posts it.
func TestEarlyReviewRunCancelAndNumbers(t *testing.T) {
	s := &earlyScript{}
	e := start(t, s.script, nil)
	c, _ := e.serviceKey(t, "factoree")

	hold := make(chan struct{})
	s.mu.Lock()
	s.hold = hold
	s.mu.Unlock()
	old, _ := e.requestEarly(t, c, "run-4/1", e.earlyBody(splitFile("func Split() {}", "// old"), "Attempt 1"))
	waitFor(t, 30*time.Second, "attempt 1 runs", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.runs == 1
	})
	s.mu.Lock()
	s.hold = nil
	s.mu.Unlock()
	s.set(withFindings(confirmedBlocker()))
	files := splitFile("func Split() {}", "// new")
	created, _ := e.requestEarly(t, c, "run-4/2", e.earlyBody(files, "Attempt 2"))
	if r := e.waitEarly(t, c, old.ID); r.Status != "cancelled" || r.Reason != "Cancelled for a newer attempt" {
		t.Fatalf("attempt 1: %s %q", r.Status, r.Reason)
	}
	close(hold)
	if r := e.waitEarly(t, c, created.ID); len(r.Findings) != 1 || r.Findings[0].ID != "S-1" {
		t.Fatalf("attempt 2: %+v", r.Findings)
	}

	// The pull request already has S-1 from a normal round.
	minor := rounding(3)
	minor.Severity, minor.Title = "minor", "Split has no doc comment"
	s.mu.Lock()
	s.pull = withFindings(minor)
	s.mu.Unlock()
	pr := e.openWith(t, splitFile("func Split() {}", "// first"))
	waitFor(t, 60*time.Second, "round 1", func() bool { return e.rounds(t, "acme/payments", pr.Number, "done") == 1 })
	e.push(t, pr.Number, files)
	waitFor(t, 60*time.Second, "the posted early review", func() bool { return e.earlyResult(t, c, created.ID).Posted != nil })
	r := e.earlyResult(t, c, created.ID)
	ids := []string{}
	for _, f := range r.Findings {
		ids = append(ids, f.ID+":"+f.Severity)
	}
	if strings.Join(ids, ",") != "S-1:minor,S-2:blocker" {
		t.Fatalf("findings after the post: %v", ids)
	}
}

// A program contests S-1 with code lines. The agent reads the description
// and the claim, the result has the decision, and a repeat without new test
// evidence does not come back.
func TestEarlyReviewAnswers(t *testing.T) {
	s := &earlyScript{}
	var mu sync.Mutex
	var specs []runner.Spec
	e := start(t, func(spec runner.Spec) runnertest.Answer {
		mu.Lock()
		specs = append(specs, spec)
		mu.Unlock()
		return s.script(spec)
	}, nil)
	c, _ := e.serviceKey(t, "factoree")
	s.set(withFindings(confirmedBlocker()))
	first, _ := e.requestEarly(t, c, "run-5/1", e.earlyBody(splitFile("func Split() {}", "// a"), "Split v1"))
	e.waitEarly(t, c, first.ID)

	answer := []map[string]any{{"finding": "S-1", "reason": "The caller adds the remainder.", "citations": []map[string]any{{"path": "pay/charge.go", "line": 41}}}}
	body := e.earlyBody(splitFile("func Split() {}", "// a", "// b"), "Split v2")
	body["answers"] = answer
	if _, code := e.requestEarly(t, c, "run-5/2", body); code != http.StatusUnprocessableEntity {
		t.Fatalf("answers without an earlier review: %d", code)
	}

	kept := lookGood()
	kept.LedgerUpdates = []runner.LedgerUpdate{{FindingID: "S-1", Status: "still_open", Reason: "pay/charge.go:41 adds nothing."}}
	s.set(kept)
	body["previous_id"], body["description"] = first.ID, "Goal: Split keeps the remainder."
	second, code := e.requestEarly(t, c, "run-5/2", body)
	if code != http.StatusAccepted {
		t.Fatalf("answers: %d", code)
	}
	r := e.waitEarly(t, c, second.ID)
	if len(r.Findings) != 1 || r.Findings[0].Answer == nil || r.Findings[0].Answer.Outcome != "kept" || r.Findings[0].Answer.Reason != "pay/charge.go:41 adds nothing." {
		t.Fatalf("kept: %+v", r.Findings)
	}
	mu.Lock()
	spec := specs[len(specs)-1]
	mu.Unlock()
	if len(spec.Ledger) != 1 || spec.Ledger[0].Body != confirmedBlocker().Body || spec.Ledger[0].Evidence != "TestSplitRemainder fails." {
		t.Fatalf("the ledger entry does not say what is wrong: %+v", spec.Ledger)
	}
	if spec.PullRequest.Body != "Goal: Split keeps the remainder." || len(spec.Ledger) != 1 || spec.Ledger[0].LastAppReplyBy == "" ||
		spec.Ledger[0].LastAppReply != "The caller adds the remainder. Code lines: pay/charge.go:41." {
		t.Fatalf("spec: %q %+v", spec.PullRequest.Body, spec.Ledger)
	}

	// S-1 of the first review has no decision there: a second attempt from
	// it withdraws the finding, and the sweep of the same round repeats it.
	repeat := confirmedBlocker()
	repeat.SameAs = "S-1"
	withdrawn := withFindings(repeat)
	withdrawn.LedgerUpdates = []runner.LedgerUpdate{{FindingID: "S-1", Status: "withdrawn", Reason: "pay/charge.go:41 adds the remainder."}}
	s.set(withdrawn)
	files := splitFile("func Split() {}", "// a", "// c")
	body = e.earlyBody(files, "Split v3")
	body["previous_id"], body["answers"] = first.ID, answer
	third, _ := e.requestEarly(t, c, "run-5/3", body)
	r = e.waitEarly(t, c, third.ID)
	if len(r.Findings) != 1 || r.Findings[0].Status != "withdrawn" || r.Findings[0].Answer == nil || r.Findings[0].Answer.Outcome != "withdrawn" || r.Verdict != "looks_good" {
		t.Fatalf("withdrawn: %s %+v", r.Verdict, r.Findings)
	}

	pr := e.openWith(t, files)
	waitFor(t, 60*time.Second, "the posted early review", func() bool { return e.headResult(t, c, pr.Number, e.head(pr.Number)).Status == "done" })
	if r := e.headResult(t, c, pr.Number, e.head(pr.Number)); len(r.Findings) != 1 || r.Findings[0].Answer == nil || r.Findings[0].Answer.Outcome != "withdrawn" {
		t.Fatalf("the head after the post: %+v", r.Findings)
	}
}

// A finding of the pull request that an attempt before the last one fixed
// is fixed on the head that gets the last attempt.
func TestEarlyReviewFixedBeforeTheLastAttempt(t *testing.T) {
	s := &earlyScript{pull: withFindings(confirmedBlocker())}
	e := start(t, s.script, nil)
	c, _ := e.serviceKey(t, "factoree")
	pr := e.openWith(t, splitFile("func Split() {}", "// a"))
	waitFor(t, 60*time.Second, "round 1", func() bool { return e.rounds(t, "acme/payments", pr.Number, "done") == 1 })
	old := e.head(pr.Number)

	fixed := lookGood()
	fixed.LedgerUpdates = []runner.LedgerUpdate{{FindingID: "S-1", Status: "fixed", Reason: "The remainder is added."}}
	s.set(fixed)
	body := e.earlyBody(splitFile("func Split() { add() }", "// a"), "Split v2")
	body["pull_request"] = pr.Number
	first, _ := e.requestEarly(t, c, "run-8/1", body)
	e.waitEarly(t, c, first.ID)

	s.set(nil)
	files := splitFile("func Split() { add() }", "// a", "// b")
	body = e.earlyBody(files, "Split v3")
	body["pull_request"], body["previous_id"] = pr.Number, first.ID
	last, _ := e.requestEarly(t, c, "run-8/2", body)
	e.waitEarly(t, c, last.ID)
	e.push(t, pr.Number, files)
	waitFor(t, 60*time.Second, "the posted early review", func() bool {
		return e.Count(t, `SELECT count(*) FROM early_reviews WHERE published_at IS NOT NULL`) == 1
	})

	if r := e.headResult(t, c, pr.Number, e.head(pr.Number)); len(r.Findings) != 1 || r.Findings[0].ID != "S-1" || r.Findings[0].Status != "fixed" || r.Findings[0].Blocking {
		t.Fatalf("the new head: %+v", r.Findings)
	}
	if r := e.headResult(t, c, pr.Number, old); len(r.Findings) != 1 || r.Findings[0].Status != "open" {
		t.Fatalf("the old head: %+v", r.Findings)
	}
	if r := e.earlyResult(t, c, first.ID); len(r.Findings) != 1 || r.Findings[0].Status != "fixed" {
		t.Fatalf("the first attempt: %+v", r.Findings)
	}
}

// A program contests the finding of a pull request and pushes nothing: the
// result still replaces the blocking check of the head.
func TestEarlyReviewAnswerWithNoPush(t *testing.T) {
	s := &earlyScript{pull: withFindings(confirmedBlocker())}
	e := start(t, s.script, nil)
	c, _ := e.serviceKey(t, "factoree")
	files := splitFile("func Split() {}", "// contested")
	pr := e.openWith(t, files)
	waitFor(t, 60*time.Second, "the blocking check", func() bool { return e.check(e.head(pr.Number)).Conclusion == "failure" })
	head := e.head(pr.Number)

	withdrawn := lookGood()
	withdrawn.LedgerUpdates = []runner.LedgerUpdate{{FindingID: "S-1", Status: "withdrawn", Reason: "pay/charge.go:41 adds the remainder."}}
	s.set(withdrawn)
	body := e.earlyBody(files, "Contested")
	body["pull_request"] = pr.Number
	body["answers"] = []map[string]any{{"finding": "S-1", "reason": "The caller adds the remainder.", "citations": []map[string]any{{"path": "pay/charge.go", "line": 41}}}}
	if _, code := e.requestEarly(t, c, "run-8/1", body); code != http.StatusAccepted {
		t.Fatalf("request: %d", code)
	}
	waitFor(t, 60*time.Second, "the passing head", func() bool {
		r := e.headResult(t, c, pr.Number, head)
		return r.Status == "done" && r.Verdict == "looks_good" && len(r.Findings) == 1 && r.Findings[0].Answer != nil && r.Findings[0].Answer.Outcome == "withdrawn"
	})
	waitFor(t, 30*time.Second, "the passing check", func() bool {
		var last fakegh.CheckRun
		for _, ch := range e.GitHub.CheckRuns() {
			if ch.HeadSHA == head {
				last = ch
			}
		}
		return last.Conclusion == "success"
	})
	if e.head(pr.Number) != head || e.Count(t, `SELECT count(*) FROM agent_runs`) != 2 {
		t.Fatal("the pull request changed or got another agent run")
	}
}

// A head that waits for an early review has the status of that review. The
// key that asked for an early review cancels it, and no other key does.
func TestEarlyReviewHeadStatusAndServiceCancel(t *testing.T) {
	s := &earlyScript{hold: make(chan struct{})}
	e := start(t, s.script, nil)
	c, _ := e.serviceKey(t, "factoree")
	other, _ := e.serviceKey(t, "other")
	files := splitFile("func Split() {}", "// claimed")
	created, _ := e.requestEarly(t, c, "run-6/1", e.earlyBody(files, "Claimed"))
	waitFor(t, 30*time.Second, "the early review runs", func() bool { return e.earlyResult(t, c, created.ID).Status == "running" })
	pr := e.openWith(t, files)
	waitFor(t, 30*time.Second, "the running head", func() bool { return e.headResult(t, c, pr.Number, e.head(pr.Number)).Status == "running" })
	close(s.hold)
	waitFor(t, 60*time.Second, "the done head", func() bool { return e.headResult(t, c, pr.Number, e.head(pr.Number)).Status == "done" })

	s.mu.Lock()
	s.hold = make(chan struct{})
	s.mu.Unlock()
	defer close(s.hold)
	long, _ := e.requestEarly(t, c, "run-6/2", e.earlyBody(splitFile("func Split() {}", "// long"), "Long"))
	waitFor(t, 30*time.Second, "the second early review runs", func() bool { return e.earlyResult(t, c, long.ID).Status == "running" })
	url := e.Base + "/api/v1/service/early-reviews/" + long.ID + "/cancel"
	if code := apptest.JSON(t, other, http.MethodPost, url, nil, nil); code != http.StatusForbidden {
		t.Fatalf("cancel with another key: %d", code)
	}
	if code := apptest.JSON(t, c, http.MethodPost, url, nil, nil); code != http.StatusAccepted {
		t.Fatalf("cancel: %d", code)
	}
	if r := e.waitEarly(t, c, long.ID); r.Status != "cancelled" {
		t.Fatalf("after the cancel: %s", r.Status)
	}
	if code := apptest.JSON(t, c, http.MethodPost, url, nil, nil); code != http.StatusConflict {
		t.Fatalf("cancel of an ended early review: %d", code)
	}
}

// The reconciler finishes a post that GitHub did not accept in full, with
// no second agent run and no second check run.
func TestEarlyReviewPostAgain(t *testing.T) {
	s := &earlyScript{}
	e := start(t, s.script, nil)
	c, _ := e.serviceKey(t, "factoree")
	files := splitFile("func Split() {}", "// again")
	created, _ := e.requestEarly(t, c, "run-7/1", e.earlyBody(files, "Again"))
	e.waitEarly(t, c, created.ID)
	pr := e.openWith(t, files)
	published := func() bool {
		return e.Count(t, `SELECT count(*) FROM early_reviews WHERE published_at IS NOT NULL`) == 1
	}
	waitFor(t, 60*time.Second, "the post", published)

	e.SQL(t, `UPDATE early_reviews SET published_at = NULL, posted_at = now() - interval '20 minutes'`)
	run, err := e.Temporal.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{ID: "reconcile-early", TaskQueue: signals.TaskQueue}, github.ReconcilerWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Get(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 60*time.Second, "the second post", published)
	n := 0
	for _, ch := range e.GitHub.CheckRuns() {
		if ch.HeadSHA == e.head(pr.Number) {
			n++
		}
	}
	if n != 1 || e.Count(t, `SELECT count(*) FROM agent_runs`) != 1 || e.rounds(t, "acme/payments", pr.Number, "") != 1 {
		t.Fatalf("check runs after the second post: %d", n)
	}
}
