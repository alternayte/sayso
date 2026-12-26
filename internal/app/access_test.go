package app_test

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/alternayte/sayso/internal/app/apptest"
	"github.com/alternayte/sayso/internal/audit"
	"github.com/alternayte/sayso/internal/auth"
)

// required is the minimum role of each operation, from §17 and Appendix D.
// An operation that is missing here fails the test, so each new route
// states its rights.
var required = map[string]string{
	"get-me":                      "viewer",
	"get-setup-state":             "public",
	"create-setup-session":        "public",
	"get-access":                  "admin",
	"put-team-role":               "admin",
	"delete-team-role":            "admin",
	"put-grant":                   "admin",
	"delete-grant":                "admin",
	"list-settings":               "admin",
	"put-setting":                 "admin",
	"get-setting-history":         "admin",
	"list-audit":                  "admin",
	"list-audit-actions":          "admin",
	"get-diagnostics":             "admin",
	"create-app-manifest":         "setup",
	"list-repositories":           "viewer",
	"get-repository":              "viewer",
	"set-repository-mode":         "maintainer",
	"get-github":                  "admin",
	"set-repository-profiles":     "maintainer",
	"list-provider-presets":       "admin",
	"list-providers":              "admin",
	"create-provider":             "admin",
	"update-provider":             "admin",
	"delete-provider":             "admin",
	"test-provider":               "admin",
	"list-provider-models":        "admin",
	"list-profiles":               "admin",
	"put-profile":                 "admin",
	"delete-profile":              "admin",
	"list-mcp-servers":            "admin",
	"create-mcp-server":           "admin",
	"update-mcp-server":           "admin",
	"delete-mcp-server":           "admin",
	"test-mcp-server":             "admin",
	"set-repository-mcp":          "maintainer",
	"set-repository-feeds":        "maintainer",
	"dismiss-finding":             "maintainer",
	"fix-findings":                "maintainer",
	"retry-failed-command":        "maintainer",
	"list-stores":                 "admin",
	"get-guidance":                "admin",
	"test-runner":                 "admin",
	"test-skael":                  "admin",
	"list-github-deliveries":      "admin",
	"redeliver-github-delivery":   "admin",
	"get-setup-checklist":         "admin",
	"get-effective-config":        "viewer",
	"export-config":               "admin",
	"plan-config":                 "admin",
	"apply-config":                "admin",
	"put-guidance":                "admin",
	"get-repository-guidance":     "viewer",
	"put-repository-guidance":     "maintainer",
	"preview-prompt":              "maintainer",
	"put-store":                   "admin",
	"delete-store":                "admin",
	"test-store":                  "admin",
	"steering-queue":              "maintainer",
	"save-steering-review":        "maintainer",
	"export-case":                 "viewer",
	"get-usage":                   "maintainer",
	"get-run":                     "viewer",
	"list-run-events":             "viewer",
	"get-run-event-payload":       "viewer",
	"get-run-artifact":            "viewer",
	"stream-run":                  "viewer",
	"get-status":                  "viewer",
	"list-reviews":                "viewer",
	"get-review":                  "viewer",
	"get-round":                   "viewer",
	"cancel-round":                "maintainer",
	"set-repository-review":       "maintainer",
	"list-feeds":                  "admin",
	"put-feed":                    "admin",
	"delete-feed":                 "admin",
	"test-feed":                   "admin",
	"list-extensions":             "admin",
	"put-extension":               "admin",
	"delete-extension":            "admin",
	"get-skills":                  "admin",
	"put-skael":                   "admin",
	"list-agent-images":           "admin",
	"put-agent-image":             "admin",
	"delete-agent-image":          "admin",
	"list-service-keys":           "admin",
	"create-service-key":          "admin",
	"revoke-service-key":          "admin",
	"get-service-connection":      "viewer",
	"get-service-head-result":     "viewer",
	"create-early-review":         "viewer",
	"get-early-review":            "viewer",
	"list-early-reviews":          "viewer",
	"cancel-early-review":         "maintainer",
	"cancel-service-early-review": "viewer",
	"list-personal-tokens":        "viewer",
	"create-personal-token":       "viewer",
	"revoke-personal-token":       "viewer",
	"authorize-cli":               "viewer",
	"exchange-cli-code":           "public",
	"get-local-branch":            "viewer",
	"get-local-pack":              "viewer",
}

// serviceOps are the operations that a service key may call (issue #38).
// A key gets 403 on every other operation.
var serviceOps = map[string]bool{"get-service-connection": true, "get-service-head-result": true, "create-early-review": true, "get-early-review": true,
	"cancel-service-early-review": true}

type bearer struct{ key string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return http.DefaultTransport.RoundTrip(r)
}

var rank = map[string]int{"anonymous": 0, "viewer": 1, "maintainer": 2, "admin": 3}

func TestSCN_AUTH_005_RouteRights(t *testing.T) {
	e := apptest.New(t, apptest.Options{})
	ctx := t.Context()
	if err := e.F.Auth.Grant(ctx, audit.System, "dev-alice", auth.Maintainer); err != nil {
		t.Fatal(err)
	}
	if err := e.F.Auth.Grant(ctx, audit.System, "octo-admin", auth.Admin); err != nil {
		t.Fatal(err)
	}
	clients := map[string]*http.Client{"anonymous": e.Client(t)}
	clients["viewer"], _ = e.SignIn(t, "dev-bob")
	clients["maintainer"], _ = e.SignIn(t, "dev-alice")
	clients["admin"], _ = e.SignIn(t, "octo-admin")
	var key struct {
		Key string `json:"key"`
	}
	if code := apptest.JSON(t, clients["admin"], http.MethodPost, e.Base+"/api/v1/service-keys", map[string]string{"name": "program"}, &key); code != http.StatusCreated {
		t.Fatalf("create key: %d", code)
	}
	clients["service"] = &http.Client{Transport: bearer{key.Key}}

	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
		} `json:"paths"`
	}
	if code := apptest.JSON(t, clients["anonymous"], http.MethodGet, e.Base+"/api/v1/openapi.json", nil, &doc); code != 200 {
		t.Fatalf("openapi: %d", code)
	}
	param := regexp.MustCompile(`\{[^}]+\}`)
	seen := map[string]bool{}
	for path, ops := range doc.Paths {
		for method, op := range ops {
			min, ok := required[op.OperationID]
			if !ok {
				t.Errorf("operation %s (%s %s) has no expected role", op.OperationID, method, path)
				continue
			}
			seen[op.OperationID] = true
			url := e.Base + param.ReplaceAllString(path, "x")
			for who, c := range clients {
				var body any
				if m := strings.ToUpper(method); m == http.MethodPut || m == http.MethodPost {
					body = json.RawMessage(`{}`)
				}
				code := apptest.JSON(t, c, strings.ToUpper(method), url, body, nil)
				if min == "setup" {
					// Setup operations end when the App exists (SI-14).
					if code != http.StatusNotFound {
						t.Errorf("%s %s as %s: %d, want 404 after setup", method, path, who, code)
					}
					continue
				}
				denied := code == http.StatusUnauthorized || code == http.StatusForbidden
				if who == "service" {
					if serviceOps[op.OperationID] && denied {
						t.Errorf("%s %s with a service key: %d, want access", method, path, code)
					}
					if !serviceOps[op.OperationID] && min != "public" && code != http.StatusForbidden {
						t.Errorf("%s %s with a service key: %d, want 403", method, path, code)
					}
					continue
				}
				allowed := min == "public" || rank[who] >= rank[min]
				if allowed && denied && op.OperationID != "create-setup-session" {
					t.Errorf("%s %s as %s: %d, want access", method, path, who, code)
				}
				if !allowed && !denied {
					t.Errorf("%s %s as %s: %d, want 401 or 403", method, path, who, code)
				}
				if !allowed && who == "anonymous" && code != http.StatusUnauthorized {
					t.Errorf("%s %s anonymous: %d, want 401", method, path, code)
				}
			}
		}
	}
	for id := range required {
		if !seen[id] {
			t.Errorf("operation %s is in the table but not in the API", id)
		}
	}
}
