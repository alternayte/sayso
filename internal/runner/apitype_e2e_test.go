//go:build e2e

package runner_test

import (
	"testing"

	"github.com/alternayte/sayso/internal/runner"
)

// SCN-RUN-027: the agent reaches the model through the proxy with each API
// type that the fake serves, at the path that its SDK sends (issue #30).
func TestSCN_RUN_027_EachAPITypeThroughTheProxy(t *testing.T) {
	for _, c := range []struct{ provider, path string }{
		{"fake-responses", "/v1/responses"},
		{"fake-anthropic", "/v1/messages"},
	} {
		t.Run(c.provider, func(t *testing.T) {
			h := newHarness(t)
			o := h.start(t, runOpts{script: "[script:review-basic]", models: []runner.Model{
				{Profile: "review", Provider: c.provider, Model: "fake-large"}, {Profile: "challenge", Provider: c.provider, Model: "fake-small"}}})
			mustStatus(t, o, "done")
			if res := h.result(t, o.run.ID); res.Assessment == nil || len(res.Findings) == 0 {
				t.Fatalf("result: %+v", res)
			}
			for _, r := range h.model.Requests() {
				if r.Path != c.path {
					t.Fatalf("model request at %s, want %s", r.Path, c.path)
				}
			}
		})
	}
}
