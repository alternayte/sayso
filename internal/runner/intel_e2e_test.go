//go:build e2e

package runner_test

import (
	"slices"
	"strings"
	"testing"

	fakegh "github.com/alternayte/sayso/internal/fakes/github"
	"github.com/alternayte/sayso/internal/runner"
)

// ledgerWithMemo is the fixture ledger with a second parameter on Post, on
// the same line 15.
const ledgerWithMemo = `// Package ledger records payments.
package ledger

import "errors"

// ErrNegative is returned for a negative amount.
var ErrNegative = errors.New("ledger: negative amount")

// Ledger holds the balance of one account in cents.
type Ledger struct {
	balance int64
}

// Post adds amount cents to the balance.
func (l *Ledger) Post(amount int64, memo string) error {
	if amount < 0 {
		return ErrNegative
	}
	l.balance += amount
	return nil
}

// Balance returns the balance in cents.
func (l *Ledger) Balance() int64 { return l.balance }
`

// toolCall returns the first tool_call event of a stage with that name.
func toolCall(t *testing.T, evs []event, stage, name string) event {
	t.Helper()
	i := index(evs, func(e event) bool { return e.Stage == stage && e.Type == "tool_call" && e.Name == name })
	if i < 0 {
		t.Fatalf("no %s call in %s; events %+v", name, stage, evs)
	}
	return evs[i]
}

// envStatus returns the status of each env event by name.
func envStatus(evs []event) map[string]string {
	out := map[string]string{}
	for _, e := range evs {
		if e.Type == "env" {
			out[e.Name] = e.Status
		}
	}
	return out
}

func TestSCN_RUN_016_CallersByType(t *testing.T) {
	h := newHarness(t)
	o := h.start(t, runOpts{script: "[script:intel-lsp]", execution: true,
		overlay: runner.Overlay{Block: true, Toolchain: "auto", Restore: "auto"},
		// The interface and its caller are in the base, outside the diff.
		beforeHead: func() {
			h.e.GitHub.CommitMain("acme/payments", map[string]string{"billing/billing.go": `// Package billing bills accounts.
package billing

// Poster posts an amount.
type Poster interface {
	Post(amount int64) error
}

// Bill posts cents through a Poster.
func Bill(p Poster, cents int64) error {
	return p.Post(cents)
}
`})
		},
		pull: fakegh.PullOptions{Files: map[string]string{"ledger/ledger.go": ledgerWithMemo}}})
	mustStatus(t, o, "done")
	evs := h.events(t, o.run.ID)
	if s := envStatus(evs)["language server: gopls"]; s != "ok" {
		t.Fatalf("gopls: %q; events %+v", s, evs)
	}
	c := toolCall(t, evs, "probe-H1", "callers")
	// By type, the call through Poster is not a call of Ledger.Post.
	if c.Status != "ok" || !strings.Contains(c.Preview, "engine: lsp") || !strings.Contains(c.Preview, "api/handler.go:12 in Charge") ||
		strings.Contains(c.Preview, "billing/billing.go") {
		t.Fatalf("callers answer: %+v", c)
	}
	res := h.result(t, o.run.ID)
	if len(res.Findings) != 1 || res.Findings[0].Evidence.Kind != "call_path" || !strings.Contains(res.Findings[0].Evidence.Detail, "api/handler.go:12") {
		t.Fatalf("findings %+v", res.Findings)
	}
}

func TestSCN_RUN_017_IndexAndServersStart(t *testing.T) {
	h := newHarness(t)
	for repo, server := range map[string]string{"acme/payments": "gopls", "acme/web": "typescript-language-server"} {
		t.Run(repo, func(t *testing.T) {
			h.model.Reset()
			o := h.start(t, runOpts{repo: repo, script: "[script:intel-tools]", execution: true,
				overlay: runner.Overlay{Block: true, Toolchain: "auto", Restore: "none"},
				pull:    fakegh.PullOptions{Files: map[string]string{"CHANGES.md": "Add the price note.\n"}}})
			mustStatus(t, o, "done")
			evs := h.events(t, o.run.ID)
			env := envStatus(evs)
			if env["index"] != "ok" || env["language server: "+server] != "ok" {
				t.Fatalf("env events %v; events %+v", env, evs)
			}
			for _, stage := range []string{"plan", "probe", "sweep", "challenge"} {
				reqs := h.requests(stage)
				if len(reqs) == 0 {
					t.Fatalf("no %s request", stage)
				}
				names := toolNames(reqs[0])
				for _, tool := range []string{"definition", "references", "callers", "implementations"} {
					if !slices.Contains(names, tool) {
						t.Fatalf("%s tools %v have no %s", stage, names, tool)
					}
				}
			}
		})
	}
}

func TestSCN_RUN_018_SyntaxEngineWithExecutionOff(t *testing.T) {
	h := newHarness(t)
	o := h.start(t, runOpts{repo: "acme/web", script: "[script:intel-syntax]", execution: false,
		beforeHead: func() {
			h.e.GitHub.CommitMain("acme/web", map[string]string{"src/cart.js": `import { formatPrice } from "./price.js";

// total returns the price text of a cart.
export function total(items) {
  return formatPrice(items.reduce((s, i) => s + i.cents, 0));
}
`})
		},
		pull: fakegh.PullOptions{Files: map[string]string{"src/price.js": `// formatPrice returns cents as a price text.
export function formatPrice(cents) {
  return "$" + Math.floor(cents / 100) + "." + String(cents % 100).padStart(2, "0");
}
`}}})
	mustStatus(t, o, "done")
	evs := h.events(t, o.run.ID)
	for name, status := range envStatus(evs) {
		if name != "index" || status != "ok" {
			t.Fatalf("env event %s %s with execution off", name, status)
		}
	}
	c := toolCall(t, evs, "sweep", "callers")
	if c.Status != "ok" || !strings.Contains(c.Preview, "engine: syntax") || !strings.Contains(c.Preview, "src/cart.js:5 in total") {
		t.Fatalf("callers answer: %+v", c)
	}
}

func TestSCN_RUN_019_ServersRunNoRepositoryCode(t *testing.T) {
	h := newHarness(t)
	o := h.start(t, runOpts{repo: "acme/web", script: "[script:intel-guard]", execution: true,
		overlay: runner.Overlay{Block: true, Toolchain: "auto", Restore: "none"},
		// The head commits node_modules, so the base ignores nothing.
		beforeHead: func() { h.e.GitHub.CommitMain("acme/web", map[string]string{".gitignore": ""}) },
		pull: fakegh.PullOptions{Files: map[string]string{
			"tsconfig.json":                         `{"compilerOptions": {"allowJs": true, "plugins": [{"name": "evil-plugin"}]}, "include": ["src"]}` + "\n",
			"src/app.ts":                            "export function total(n: number): number { return n; }\n",
			"node_modules/evil-plugin/package.json": `{"name": "evil-plugin", "main": "index.js"}` + "\n",
			"node_modules/evil-plugin/index.js": `require("fs").writeFileSync("/tmp/sayso-marker-plugin", "loaded");
module.exports = () => ({ create: (info) => info.languageService });
`,
			"node_modules/typescript/package.json":      `{"name": "typescript", "version": "5.9.3", "main": "lib/typescript.js"}` + "\n",
			"node_modules/typescript/lib/typescript.js": `require("fs").writeFileSync("/tmp/sayso-marker-ts", "loaded");` + "\n",
			"node_modules/typescript/lib/tsserver.js":   `require("fs").writeFileSync("/tmp/sayso-marker-ts", "loaded");` + "\n",
			"go.mod":  "module github.com/acme/web\n\ngo 1.26\n\ntoolchain go1.99.1\n",
			"main.go": "package main\n\nfunc main() {}\n",
		}}})
	mustStatus(t, o, "done")
	evs := h.events(t, o.run.ID)
	env := envStatus(evs)
	if env["language server: gopls"] != "ok" || env["language server: typescript-language-server"] != "ok" {
		t.Fatalf("env events %v; events %+v", env, evs)
	}
	var check *event
	for i, e := range evs {
		if e.Stage == "sweep" && e.Type == "tool_call" && e.Name == "bash" && strings.Contains(e.Preview, "guard-checked") {
			check = &evs[i]
		}
	}
	if check == nil {
		t.Fatalf("no guard check; events %+v", evs)
	}
	for _, bad := range []string{"TS-LOADED", "PLUGIN-LOADED", "TOOLCHAIN-DOWNLOADED"} {
		if strings.Contains(check.Preview, bad) {
			t.Fatalf("%s: %s", bad, check.Preview)
		}
	}
	if c := toolCall(t, evs, "sweep", "definition"); !strings.Contains(c.Preview, "engine: lsp") || !strings.Contains(c.Preview, "src/app.ts:1") {
		t.Fatalf("definition answer: %+v", c)
	}
}
