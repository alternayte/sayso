//go:build e2e

package runner_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alternayte/sayso/internal/runner"
)

// index returns the position of the first event that matches, or -1.
func index(evs []event, match func(event) bool) int {
	for i, e := range evs {
		if match(e) {
			return i
		}
	}
	return -1
}

func TestSCN_RUN_031_ReviewStartsBeforeSetup(t *testing.T) {
	h := newHarness(t)
	o := h.start(t, runOpts{script: "[script:review-setup-wait]", execution: true,
		overlay: runner.Overlay{Block: true, Toolchain: "none", Restore: "none", Setup: []string{"sleep 20"}}})
	mustStatus(t, o, "done")
	evs := h.events(t, o.run.ID)
	plan := index(evs, func(e event) bool {
		return e.Stage == "plan" && e.Type == "note" && e.Name == "stage" && e.Status == "started"
	})
	setup := index(evs, func(e event) bool { return e.Type == "env" && e.Name == "setup: sleep 20" })
	bash := index(evs, func(e event) bool { return e.Stage == "probe-H1" && e.Type == "tool_call" && e.Name == "bash" })
	if plan < 0 || setup < 0 || bash < 0 || plan >= setup || setup >= bash {
		t.Fatalf("plan start %d, setup end %d, probe bash %d; events %+v", plan, setup, bash, evs)
	}
	if !strings.Contains(evs[bash].Preview, "probe-bash") {
		t.Fatalf("bash output %s", evs[bash].Preview)
	}
	if res := h.result(t, o.run.ID); len(res.Hypotheses) != 1 || res.Hypotheses[0].Outcome != "dismissed" {
		t.Fatalf("hypotheses %+v", res.Hypotheses)
	}
}

func TestSCN_RUN_032_WritesStayInTheTestFolder(t *testing.T) {
	h := newHarness(t)
	o := h.start(t, runOpts{script: "[script:review-write-guard]", execution: true})
	mustStatus(t, o, "done")
	var writes []event
	for _, e := range h.events(t, o.run.ID) {
		if e.Stage == "probe-H1" && e.Type == "tool_call" && e.Name == "write" {
			writes = append(writes, e)
		}
	}
	if len(writes) != 3 {
		t.Fatalf("write calls %+v", writes)
	}
	for i, w := range writes[:2] {
		if w.Status != "error" || !strings.Contains(w.Preview, "write only in your test folder") {
			t.Fatalf("write %d was not refused: %+v", i, w)
		}
	}
	if writes[2].Status != "ok" {
		t.Fatalf("the write in the own folder failed: %+v", writes[2])
	}
	for name, want := range map[string]int{"tests/probe-H1/ok.txt": 1, "tests/probe-H2/steal.txt": 0} {
		if n := h.e.Count(t, `SELECT count(*) FROM artifacts WHERE run_id = $1 AND name = $2`, o.run.ID, name); n != want {
			t.Fatalf("artifact %s: %d, want %d", name, n, want)
		}
	}
}

func TestSCN_RUN_033_RateLimitHoldsNewSessions(t *testing.T) {
	h := newHarness(t)
	o := h.start(t, runOpts{script: "[script:review-rate-limit]", parallel: 2})
	mustStatus(t, o, "done")
	rows, err := h.e.Deps.Pool.Query(context.Background(), `SELECT stage, name, status, at FROM run_events WHERE run_id = $1 AND type = 'note' ORDER BY seq`, o.run.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var limited time.Time
	var probes []time.Time
	for rows.Next() {
		var stage, name, status string
		var at time.Time
		if err := rows.Scan(&stage, &name, &status, &at); err != nil {
			t.Fatal(err)
		}
		switch {
		case stage == "sweep" && name == "rate_limit" && limited.IsZero():
			limited = at
		case strings.HasPrefix(stage, "probe-") && name == "stage" && status == "started":
			probes = append(probes, at)
		}
	}
	if limited.IsZero() || len(probes) != 2 {
		t.Fatalf("rate limit note at %v, probe starts %v", limited, probes)
	}
	// The plan ends 6 s after the start, the hold starts after the SDK
	// retries (1.5 to 4.5 s) and ends 1 s plus 8 s later. Without the hold
	// a probe starts less than 5 s after the note.
	for _, p := range probes {
		if p.Sub(limited) < 7*time.Second {
			t.Fatalf("a probe started %v after the rate limit, while it held", p.Sub(limited))
		}
	}
	if res := h.result(t, o.run.ID); res.Assessment == nil || len(res.Hypotheses) != 2 {
		t.Fatalf("result %+v", res)
	}
}

func TestSCN_PKG_007_PublicFeedServesFromTheCache(t *testing.T) {
	h := newHarness(t)
	// The default npmjs feed exists and every repository uses it. Here it
	// points at the fake registry, which wants the feed credential.
	h.e.SQL(t, `UPDATE package_feeds p SET upstream_url = a.upstream_url, auth_style = a.auth_style, username = a.username, secret_id = a.secret_id, match_urls = a.match_urls
		FROM package_feeds a WHERE p.name = 'npmjs' AND a.name = 'acme-npm'`)
	var feeds []string
	if err := h.e.Deps.Pool.QueryRow(context.Background(), `SELECT feeds FROM repositories WHERE full_name = 'acme/web'`).Scan(&feeds); err != nil {
		t.Fatal(err)
	}
	if strings.Join(feeds, ",") != "npmjs,go-proxy,nuget-org" {
		t.Fatalf("acme/web feeds %v", feeds)
	}
	var hits []string
	for i := 0; i < 2; i++ {
		o := h.start(t, runOpts{repo: "acme/web", script: "[script:review-bash]", execution: true, feeds: feeds,
			overlay: runner.Overlay{Block: true, Toolchain: "none", Restore: "auto"}})
		mustStatus(t, o, "done")
		var summary string
		for _, e := range h.events(t, o.run.ID) {
			if e.Type == "env" && e.Name == "npm ci" && e.Status != "ok" {
				t.Fatalf("npm ci: %s", e.Preview)
			}
			if e.Type == "pkg_summary" {
				summary = e.Preview
			}
		}
		hits = append(hits, summary)
	}
	if !strings.Contains(hits[1], "npmjs:") || strings.Contains(hits[1], " 0 cache hits") {
		t.Fatalf("pkg_summary of the second round: %q", hits[1])
	}
	if n := h.feeds.Count(".tgz"); n != 1 {
		t.Fatalf("the registry served %d tarballs over two rounds, want 1", n)
	}
}
