package review_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/alternayte/sayso/internal/app"
	"github.com/alternayte/sayso/internal/app/apptest"
	"github.com/alternayte/sayso/internal/audit"
	"github.com/alternayte/sayso/internal/auth"
	"github.com/alternayte/sayso/internal/review"
	"github.com/alternayte/sayso/internal/runner"
	"github.com/alternayte/sayso/internal/runner/runnertest"
)

// keyClient sends a service key on each request.
type keyClient struct{ key string }

func (k keyClient) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+k.key)
	return http.DefaultTransport.RoundTrip(r)
}

// serviceKey creates a key as an admin and returns a client that sends it,
// with the key ID.
func (e *env) serviceKey(t *testing.T, name string) (*http.Client, string) {
	t.Helper()
	if err := e.F.Auth.Grant(t.Context(), audit.System, "octo-admin", auth.Admin); err != nil {
		t.Fatal(err)
	}
	admin, _ := e.SignIn(t, "octo-admin")
	var k struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	if code := apptest.JSON(t, admin, http.MethodPost, e.Base+"/api/v1/service-keys", map[string]string{"name": name}, &k); code != http.StatusCreated {
		t.Fatalf("create key: %d", code)
	}
	return &http.Client{Transport: keyClient{k.Key}}, k.ID
}

func (e *env) headResult(t *testing.T, c *http.Client, n int, head string) review.ServiceResult {
	t.Helper()
	var r review.ServiceResult
	if code := apptest.JSON(t, c, http.MethodGet, e.Base+"/api/v1/service/reviews/acme/payments/"+strconv.Itoa(n)+"/heads/"+head, nil, &r); code != http.StatusOK {
		t.Fatalf("head result: %d", code)
	}
	return r
}

// Issue #38: a service key tests the connection and reads the mode, gets
// 403 on each other operation and 401 after its revoke, and the audit log
// names who created and revoked it.
func TestServiceKeyConnectionAndRevoke(t *testing.T) {
	old := app.Version
	app.Version = "0.5.0-test"
	t.Cleanup(func() { app.Version = old })
	e := start(t, nil, nil)
	c, id := e.serviceKey(t, "factoree")
	var conn review.ConnectionBody
	if code := apptest.JSON(t, c, http.MethodGet, e.Base+"/api/v1/service/connection?repository=acme/payments", nil, &conn); code != http.StatusOK ||
		conn.Version != "0.5.0-test" || conn.Mode != "gate" || conn.Repository != "acme/payments" {
		t.Fatalf("connection: %d %+v", code, conn)
	}
	if code := apptest.JSON(t, c, http.MethodGet, e.Base+"/api/v1/service/connection?repository=acme/unknown", nil, nil); code != http.StatusNotFound {
		t.Fatalf("unknown repository: %d", code)
	}
	for _, op := range []struct{ method, path string }{
		{http.MethodPut, "/api/v1/repositories/acme/payments/mode"},
		{http.MethodPost, "/api/v1/rounds/00000000-0000-0000-0000-000000000000/cancel"},
		{http.MethodPost, "/api/v1/findings/00000000-0000-0000-0000-000000000000/dismiss"},
		{http.MethodGet, "/api/v1/settings"},
		{http.MethodPut, "/api/v1/settings/debounce_seconds"},
		{http.MethodGet, "/api/v1/service-keys"},
	} {
		if code := apptest.JSON(t, c, op.method, e.Base+op.path, map[string]any{}, nil); code != http.StatusForbidden {
			t.Errorf("%s %s with a key: %d, want 403", op.method, op.path, code)
		}
	}
	admin, _ := e.SignIn(t, "octo-admin")
	// A key limited to acme/web gets 403 on acme/payments.
	var limited struct {
		Key          string   `json:"key"`
		Repositories []string `json:"repositories"`
	}
	if code := apptest.JSON(t, admin, http.MethodPost, e.Base+"/api/v1/service-keys", map[string]any{"name": "web-only", "repositories": []string{"ACME/web"}}, &limited); code != http.StatusCreated ||
		len(limited.Repositories) != 1 || limited.Repositories[0] != "acme/web" {
		t.Fatalf("create limited key: %d %+v", code, limited.Repositories)
	}
	web := &http.Client{Transport: keyClient{limited.Key}}
	if code := apptest.JSON(t, web, http.MethodGet, e.Base+"/api/v1/service/connection?repository=acme/web", nil, nil); code != http.StatusOK {
		t.Fatalf("limited key on its repository: %d", code)
	}
	if code := apptest.JSON(t, web, http.MethodGet, e.Base+"/api/v1/service/connection?repository=acme/payments", nil, nil); code != http.StatusForbidden {
		t.Fatalf("limited key on another repository: %d", code)
	}
	if code := apptest.JSON(t, web, http.MethodGet, e.Base+"/api/v1/service/reviews/acme/payments/1/heads/0123456789012345678901234567890123456789", nil, nil); code != http.StatusForbidden {
		t.Fatalf("limited key on another head result: %d", code)
	}
	if code := apptest.JSON(t, admin, http.MethodPost, e.Base+"/api/v1/service-keys", map[string]any{"name": "unknown", "repositories": []string{"acme/nope"}}, nil); code != http.StatusUnprocessableEntity {
		t.Fatalf("key for an unknown repository: %d", code)
	}
	if code := apptest.JSON(t, admin, http.MethodPost, e.Base+"/api/v1/service-keys/"+id+"/revoke", nil, nil); code != http.StatusOK {
		t.Fatalf("revoke: %d", code)
	}
	if code := apptest.JSON(t, c, http.MethodGet, e.Base+"/api/v1/service/connection", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("revoked key: %d, want 401", code)
	}
	if out := e.Deps.Redactor.Redact("key sayso_sk_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789-_"); out != "key [redacted:service_key]" {
		t.Fatalf("log redaction: %q", out)
	}
	if n := e.Count(t, `SELECT count(*) FROM audit_log WHERE action IN ('service_key.create', 'service_key.revoke') AND actor_login = 'octo-admin' AND target = 'factoree'`); n != 2 {
		t.Fatalf("audit rows: %d", n)
	}
}

// Issue #38: three pull requests with a neutral check in comment mode have
// results that tell them apart; an override shows who made it; an open
// finding that the last round did not check is in the result; a round in
// its debounce is queued with what it waits for.
func TestServiceHeadResult(t *testing.T) {
	var mu sync.Mutex
	failed := map[int]bool{}
	results := map[int]*runner.Result{}
	e := start(t, func(spec runner.Spec) runnertest.Answer {
		mu.Lock()
		defer mu.Unlock()
		n := spec.PullRequest.Number
		if failed[n] {
			return runnertest.Answer{ExitStatus: "failed", Reason: "the model call was refused"}
		}
		if r := results[n]; r != nil {
			return runnertest.Answer{Result: r}
		}
		return runnertest.Answer{Result: lookGood()}
	}, nil)
	e.SQL(t, `UPDATE repositories SET mode = 'comment'`)
	c, _ := e.serviceKey(t, "factoree")

	blocker := rounding(3)
	blocker.Severity = "blocker"
	blocker.Evidence = runner.Evidence{Kind: "test", Detail: "TestSplitRemainder fails.", TestPath: ".sayso-tests/split_test.go"}
	blocker.Challenge = &runner.Challenge{Outcome: "confirmed", Reason: "The test fails."}
	minor := rounding(3)
	minor.Severity = "minor"
	mu.Lock()
	results[1], results[2], failed[3] = withFindings(blocker), withFindings(minor), true
	mu.Unlock()

	for n := 1; n <= 3; n++ {
		pr := e.openWith(t, splitFile("func Split() {}", "// a", "// b"))
		if pr.Number != n {
			t.Fatalf("pull request %d, want %d", pr.Number, n)
		}
		waitFor(t, 60*time.Second, "the round of #"+strconv.Itoa(n), func() bool {
			return e.rounds(t, "acme/payments", n, "done")+e.rounds(t, "acme/payments", n, "failed") == 1
		})
		if c := e.check(e.head(n)); c.Conclusion != "neutral" {
			t.Fatalf("#%d check: %+v", n, c)
		}
	}
	r1, r2, r3 := e.headResult(t, c, 1, e.head(1)), e.headResult(t, c, 2, e.head(2)), e.headResult(t, c, 3, e.head(3))
	if r1.Mode != "comment" || r1.Status != "done" || r1.Verdict != "blocking" || len(r1.Findings) != 1 || !r1.Findings[0].Blocking ||
		r1.Findings[0].ID != "S-1" || r1.Findings[0].Challenge.Outcome != "confirmed" || r1.Findings[0].Evidence.Kind != "test" || r1.RoundURL == "" {
		t.Fatalf("#1 result: %+v", r1)
	}
	if r2.Verdict != "changes_suggested" || len(r2.Findings) != 1 || r2.Findings[0].Blocking || r2.Findings[0].Severity != "minor" ||
		r2.Findings[0].Challenge.Outcome != "not_challenged" {
		t.Fatalf("#2 result: %+v", r2)
	}
	if r3.Status != "failed" || r3.Reason == "" || r3.Verdict != "" {
		t.Fatalf("#3 result: %+v", r3)
	}

	e.comment(t, 1, "octo-admin", "/sayso override the release owner accepts the risk")
	waitFor(t, 30*time.Second, "the override", func() bool {
		r := e.headResult(t, c, 1, e.head(1))
		return r.Override != nil && r.Override.Login == "octo-admin" && r.Override.Reason == "the release owner accepts the risk" && r.Verdict == "blocking"
	})

	// Round 2 of #2 does not check S-1; the finding is still in the result.
	mu.Lock()
	results[2] = lookGood()
	mu.Unlock()
	e.push(t, 2, splitFile("func Split() {}", "// a", "// b", "// c"))
	waitFor(t, 60*time.Second, "round 2 of #2", func() bool { return e.rounds(t, "acme/payments", 2, "done") == 2 })
	if r := e.headResult(t, c, 2, e.head(2)); len(r.Findings) != 1 || r.Findings[0].ID != "S-1" || r.Findings[0].Status != "open" {
		t.Fatalf("#2 round 2 result: %+v", r)
	}

	// Round 3 fixes S-1. The head of round 2 still reads S-1 open; the head
	// of round 3 lists it as closed by that round.
	head2 := e.head(2)
	fix := lookGood()
	fix.LedgerUpdates = []runner.LedgerUpdate{{FindingID: "S-1", Status: "fixed", Reason: "The remainder is added."}}
	mu.Lock()
	results[2] = fix
	mu.Unlock()
	e.push(t, 2, splitFile("func Split() { add() }", "// a", "// b", "// c"))
	waitFor(t, 60*time.Second, "round 3 of #2", func() bool { return e.rounds(t, "acme/payments", 2, "done") == 3 })
	if r := e.headResult(t, c, 2, head2); len(r.Findings) != 1 || r.Findings[0].Status != "open" {
		t.Fatalf("#2 round 2 result after round 3: %+v", r.Findings)
	}
	if r := e.headResult(t, c, 2, e.head(2)); len(r.Findings) != 1 || r.Findings[0].Status != "fixed" {
		t.Fatalf("#2 round 3 result: %+v", r.Findings)
	}

	if code := apptest.JSON(t, c, http.MethodGet, e.Base+"/api/v1/service/reviews/acme/payments/2/heads/0123456789012345678901234567890123456789", nil, nil); code != http.StatusOK {
		t.Fatalf("unknown head: %d", code)
	}
	if r := e.headResult(t, c, 2, "0123456789012345678901234567890123456789"); r.Status != "none" {
		t.Fatalf("unknown head result: %+v", r)
	}

	if _, err := e.F.Settings.Set(t.Context(), audit.System, "debounce_seconds", json.RawMessage(`90`)); err != nil {
		t.Fatal(err)
	}
	pr := e.openWith(t, splitFile("func Split() {}", "// q"))
	waitFor(t, 30*time.Second, "the queued round", func() bool {
		r := e.headResult(t, c, pr.Number, e.head(pr.Number))
		return r.Status == "queued" && r.WaitsFor != ""
	})
}
