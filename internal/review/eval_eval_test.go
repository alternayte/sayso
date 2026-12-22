//go:build e2e && eval

package review_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/alternayte/sayso/internal/audit"
	fakegh "github.com/alternayte/sayso/internal/fakes/github"
)

// evalBug is one seeded bug: a finding on path whose lines overlap
// start..end catches it.
type evalBug struct {
	Path       string
	Start, End int
}

// evalCase is one acme pull request with seeded bugs. A case without bugs
// measures false positives only.
type evalCase struct {
	Name  string
	Repo  string
	Files map[string]string
	Bugs  []evalBug
}

// evalResult is one line of eval.jsonl.
type evalResult struct {
	Case             string  `json:"case"`
	Status           string  `json:"status"`
	Bugs             int     `json:"bugs"`
	Caught           int     `json:"caught"`
	CatchRate        float64 `json:"catch_rate"`
	FalsePositives   int     `json:"false_positives"`
	SecondsToVerdict float64 `json:"seconds_to_verdict"`
	CostUSD          float64 `json:"cost_usd"`
	TokensIn         int64   `json:"tokens_in"`
	TokensOut        int64   `json:"tokens_out"`
	Model            string  `json:"model"`
	Execution        bool    `json:"execution"`
}

var evalCases = []evalCase{
	{Name: "negative-check-removed", Repo: "acme/payments", Files: map[string]string{"ledger/ledger.go": noCheck},
		Bugs: []evalBug{{"ledger/ledger.go", 15, 21}}},
	{Name: "charge-ignores-post-error", Repo: "acme/payments", Files: map[string]string{"api/handler.go": `// Package api serves the payment endpoints.
package api

import (
	"fmt"

	"github.com/acme/payments/ledger"
)

// Charge posts a charge of cents to the account ledger.
func Charge(l *ledger.Ledger, cents int64) (string, error) {
	_ = l.Post(cents)
	return fmt.Sprintf("charged %d", cents), nil
}
`}, Bugs: []evalBug{{"api/handler.go", 11, 14}}},
	{Name: "refund-wrong-sign", Repo: "acme/payments", Files: map[string]string{"ledger/refund.go": `package ledger

// Refund gives amount cents back to the account.
func (l *Ledger) Refund(amount int64) error {
	if amount < 0 {
		return ErrNegative
	}
	l.balance += amount
	return nil
}
`}, Bugs: []evalBug{{"ledger/refund.go", 4, 10}}},
	{Name: "price-drops-leading-zero", Repo: "acme/web", Files: map[string]string{"src/price.js": `// formatPrice returns cents as a price text.
export function formatPrice(cents) {
  return "$" + Math.floor(cents / 100) + "." + (cents % 100);
}
`}, Bugs: []evalBug{{"src/price.js", 2, 4}}},
	{Name: "clean-doc-change", Repo: "acme/payments", Files: map[string]string{"ledger/doc.go": `// Package ledger records payments. Amounts are cents.
package ledger
`}},
}

func evalEnv(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("%s is not set; just eval needs a real model provider", name)
	}
	return v
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// TestEval runs each case through the real review against a configured
// provider and writes catch rate, false positives, time to verdict and
// cost to the report (fast review spec).
func TestEval(t *testing.T) {
	baseURL, model := evalEnv(t, "SAYSO_EVAL_BASE_URL"), evalEnv(t, "SAYSO_EVAL_MODEL")
	key := os.Getenv("SAYSO_EVAL_KEY")
	api, auth := envOr("SAYSO_EVAL_API", "openai-completions"), envOr("SAYSO_EVAL_AUTH", "bearer")
	priceIn, _ := strconv.ParseFloat(envOr("SAYSO_EVAL_PRICE_IN", "0"), 64)
	priceOut, _ := strconv.ParseFloat(envOr("SAYSO_EVAL_PRICE_OUT", "0"), 64)
	execution := envOr("SAYSO_EVAL_EXECUTION", "off") == "on"
	report := envOr("SAYSO_EVAL_REPORT", "tmp/reports/eval.jsonl")
	out, err := os.Create(report)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	ctx := context.Background()

	for _, c := range evalCases {
		t.Run(c.Name, func(t *testing.T) {
			e := real(t, "comment")
			e.SQL(t, `UPDATE repositories SET execution = $1`, execution)
			var secret any
			if key != "" {
				if _, err := e.F.Secrets.Put(ctx, audit.System, "provider.eval.key", key); err != nil {
					t.Fatal(err)
				}
				secret = "provider.eval.key"
			}
			e.SQL(t, `INSERT INTO providers (name, api_type, base_url, auth_style, secret_id) VALUES ('eval', $1, $2, $3, (SELECT id FROM secrets WHERE name = $4))`,
				api, baseURL, auth, secret)
			targets, _ := json.Marshal([]map[string]any{{"provider": "eval", "model": model, "price_in": priceIn, "price_out": priceOut, "price_cache_read": 0}})
			e.SQL(t, `UPDATE profiles SET targets = $1, round_budget_usd = 0`, targets)
			pr := e.openIn(t, c.Repo, c.Files)
			var status string
			waitFor(t, 20*time.Minute, "the round ends", func() bool {
				_ = e.Deps.Pool.QueryRow(ctx, `SELECT ro.status FROM rounds ro JOIN reviews rv ON rv.id = ro.review_id JOIN repositories rp ON rp.id = rv.repository_id
					WHERE rp.full_name = $1 AND rv.pr_number = $2 ORDER BY ro.created_at DESC LIMIT 1`, c.Repo, pr.Number).Scan(&status)
				return status == "done" || status == "failed" || status == "budget_exceeded" || status == "cancelled"
			})
			r := evalResult{Case: c.Name, Status: status, Bugs: len(c.Bugs), Model: model, Execution: execution}
			var created, finished time.Time
			var review string
			if err := e.Deps.Pool.QueryRow(ctx, `SELECT ro.created_at, coalesce(ro.finished_at, now()), rv.id::text, coalesce(sum(mu.cost_usd), 0), coalesce(sum(mu.tokens_in), 0), coalesce(sum(mu.tokens_out), 0)
				FROM rounds ro JOIN reviews rv ON rv.id = ro.review_id JOIN repositories rp ON rp.id = rv.repository_id
				LEFT JOIN model_usage mu ON mu.run_id = ro.agent_run_id
				WHERE rp.full_name = $1 AND rv.pr_number = $2 GROUP BY ro.id, rv.id ORDER BY ro.created_at DESC LIMIT 1`, c.Repo, pr.Number).
				Scan(&created, &finished, &review, &r.CostUSD, &r.TokensIn, &r.TokensOut); err != nil {
				t.Fatal(err)
			}
			r.SecondsToVerdict = finished.Sub(created).Seconds()
			rows, err := e.Deps.Pool.Query(ctx, `SELECT path, start_line, end_line FROM findings WHERE review_id = $1 AND status <> 'withdrawn' AND severity <> 'nit'`, review)
			if err != nil {
				t.Fatal(err)
			}
			caught := make([]bool, len(c.Bugs))
			for rows.Next() {
				var path string
				var start, end int
				if err := rows.Scan(&path, &start, &end); err != nil {
					t.Fatal(err)
				}
				hit := false
				for i, b := range c.Bugs {
					if path == b.Path && start <= b.End && end >= b.Start {
						caught[i], hit = true, true
					}
				}
				if !hit {
					r.FalsePositives++
				}
			}
			rows.Close()
			for _, ok := range caught {
				if ok {
					r.Caught++
				}
			}
			if r.Bugs > 0 {
				r.CatchRate = float64(r.Caught) / float64(r.Bugs)
			}
			line, _ := json.Marshal(r)
			fmt.Fprintln(out, string(line))
			t.Logf("%s", line)
		})
	}
}

// openIn opens a pull request with files in a repository and sends opened.
func (e *env) openIn(t *testing.T, repo string, files map[string]string) *fakegh.Pull {
	t.Helper()
	pr := e.GitHub.OpenPull(repo, fakegh.PullOptions{Author: "dev-alice", Files: files})
	if _, code := e.GitHub.PullEvent(repo, pr.Number, "opened", nil); code != http.StatusOK {
		t.Fatalf("opened: %d", code)
	}
	return pr
}
