package review_test

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alternayte/sayso/internal/app/apptest"
	"github.com/alternayte/sayso/internal/audit"
	"github.com/alternayte/sayso/internal/auth"
	"github.com/alternayte/sayso/internal/review"
)

// personalToken creates a personal token on the My tokens page of login
// and returns a client that sends it.
func (e *env) personalToken(t *testing.T, login string) (*http.Client, string) {
	t.Helper()
	session, _ := e.SignIn(t, login)
	var tok struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if code := apptest.JSON(t, session, http.MethodPost, e.Base+"/api/v1/personal-tokens", map[string]string{"name": "laptop"}, &tok); code != http.StatusCreated {
		t.Fatalf("create token: %d", code)
	}
	return &http.Client{Transport: keyClient{tok.Token}}, tok.ID
}

func challengeOf(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// The CLI sign-in: the approved code works once and only with its
// verifier; a token acts as its user, cannot make tokens, and stops at
// revoke.
func TestCLISignIn(t *testing.T) {
	e := start(t, (&earlyScript{}).script, nil)
	session, _ := e.SignIn(t, "dev-bob")
	verifier := strings.Repeat("v", 43)
	code := func() string {
		var out struct {
			Code string `json:"code"`
		}
		if c := apptest.JSON(t, session, http.MethodPost, e.Base+"/api/v1/cli/authorizations", map[string]string{"name": "laptop", "challenge": challengeOf(verifier)}, &out); c != http.StatusCreated {
			t.Fatalf("authorize: %d", c)
		}
		return out.Code
	}
	anon := e.Client(t)
	burned := code()
	if c := apptest.JSON(t, anon, http.MethodPost, e.Base+"/api/v1/cli/token", map[string]string{"code": burned, "verifier": strings.Repeat("w", 43)}, nil); c != http.StatusBadRequest {
		t.Fatalf("wrong verifier: %d", c)
	}
	if c := apptest.JSON(t, anon, http.MethodPost, e.Base+"/api/v1/cli/token", map[string]string{"code": burned, "verifier": verifier}, nil); c != http.StatusBadRequest {
		t.Fatalf("a code after a wrong verifier: %d", c)
	}
	var tok struct {
		ID    string `json:"id"`
		Token string `json:"token"`
		Login string `json:"login"`
	}
	good := code()
	if c := apptest.JSON(t, anon, http.MethodPost, e.Base+"/api/v1/cli/token", map[string]string{"code": good, "verifier": verifier}, &tok); c != http.StatusOK || tok.Login != "dev-bob" ||
		!strings.HasPrefix(tok.Token, auth.PersonalTokenPrefix) {
		t.Fatalf("exchange: %d %+v", c, tok)
	}
	if c := apptest.JSON(t, anon, http.MethodPost, e.Base+"/api/v1/cli/token", map[string]string{"code": good, "verifier": verifier}, nil); c != http.StatusBadRequest {
		t.Fatalf("second exchange: %d", c)
	}
	cli := &http.Client{Transport: keyClient{tok.Token}}
	var me struct {
		Login string `json:"login"`
	}
	if c := apptest.JSON(t, cli, http.MethodGet, e.Base+"/api/v1/me", nil, &me); c != http.StatusOK || me.Login != "dev-bob" {
		t.Fatalf("me: %d %+v", c, me)
	}
	if c := apptest.JSON(t, cli, http.MethodPost, e.Base+"/api/v1/personal-tokens", map[string]string{"name": "more"}, nil); c != http.StatusForbidden {
		t.Fatalf("a token makes a token: %d", c)
	}
	if e.Count(t, `SELECT count(*) FROM audit_log WHERE action = 'personal_token.create' AND target = 'dev-bob'`) != 1 {
		t.Fatal("no audit entry for the token")
	}
	if c := apptest.JSON(t, session, http.MethodPost, e.Base+"/api/v1/personal-tokens/"+tok.ID+"/revoke", nil, nil); c != http.StatusOK {
		t.Fatalf("revoke: %d", c)
	}
	if c := apptest.JSON(t, cli, http.MethodGet, e.Base+"/api/v1/me", nil, nil); c != http.StatusUnauthorized {
		t.Fatalf("revoked token: %d", c)
	}
	expired, _ := e.personalToken(t, "dev-bob")
	e.SQL(t, `UPDATE personal_tokens SET expires_at = created_at WHERE revoked_at IS NULL`)
	if c := apptest.JSON(t, expired, http.MethodGet, e.Base+"/api/v1/me", nil, nil); c != http.StatusUnauthorized {
		t.Fatalf("expired token: %d", c)
	}
}

// The local pack holds the prompts of a round with the instance guidance
// and the ledger of the open pull request. An early review with a personal
// token needs write permission and finds the pull request of its branch.
func TestLocalPackAndEarlyReviewWithToken(t *testing.T) {
	s := &earlyScript{pull: withFindings(rounding(3))}
	e := start(t, s.script, nil)
	if err := e.F.Auth.Grant(t.Context(), audit.System, "octo-admin", auth.Admin); err != nil {
		t.Fatal(err)
	}
	admin, _ := e.SignIn(t, "octo-admin")
	if c := apptest.JSON(t, admin, http.MethodPut, e.Base+"/api/v1/guidance", map[string]string{"text": "Treat money rounding as a blocker candidate."}, nil); c != http.StatusOK {
		t.Fatalf("guidance: %d", c)
	}
	alice, _ := e.personalToken(t, "dev-alice")
	bob, _ := e.personalToken(t, "dev-bob")

	files := splitFile("func Split() {}", "// a", "// b")
	pr := e.openWith(t, files)
	waitFor(t, 60*time.Second, "the round of the pull request", func() bool { return e.rounds(t, "acme/payments", pr.Number, "done") == 1 })

	var br review.LocalBranchBody
	if c := apptest.JSON(t, alice, http.MethodGet, e.Base+"/api/v1/local/branch?repository=acme/payments&branch="+pr.HeadRef, nil, &br); c != http.StatusOK ||
		br.PullRequest != pr.Number || br.BaseRef != "main" || br.Mode != "gate" {
		t.Fatalf("branch: %d %+v", c, br)
	}
	base := pr.BaseSHA
	url := e.Base + "/api/v1/local/pack?repository=acme/payments&base=" + base + "&pull_request=" + strconv.Itoa(pr.Number)
	var pack review.LocalPack
	if c := apptest.JSON(t, alice, http.MethodGet, url, nil, &pack); c != http.StatusOK {
		t.Fatalf("pack: %d", c)
	}
	sweep, challenge := pack.Stages["sweep"].Text, pack.Stages["challenge"].Text
	if !strings.Contains(sweep, "## Stage: sweep") || !strings.Contains(sweep, "Treat money rounding as a blocker candidate.") || !strings.Contains(sweep, "# Review skill") ||
		!strings.Contains(challenge, "## Stage: challenge") || pack.Skill.Source != "builtin" || pack.Skill.Files["SKILL.md"] == "" || pack.ContractVersion == "" {
		t.Fatalf("pack stages: %+v", pack)
	}
	if len(pack.Ledger) != 1 || pack.Ledger[0].ID != "S-1" || pack.Ledger[0].Status != "open" || pack.Ledger[0].Title != rounding(3).Title {
		t.Fatalf("pack ledger: %+v", pack.Ledger)
	}
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("If-None-Match", `"`+pack.SHA256+`"`)
	res, err := alice.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotModified {
		t.Fatalf("same pack: %d", res.StatusCode)
	}
	e.SQL(t, `UPDATE repositories SET mode = 'off' WHERE full_name = 'acme/web'`)
	if c := apptest.JSON(t, alice, http.MethodGet, e.Base+"/api/v1/local/branch?repository=acme/web", nil, nil); c != http.StatusUnprocessableEntity {
		t.Fatalf("off mode: %d", c)
	}

	change := splitFile("func Split() {}", "// a", "// b", "// c")
	body := e.earlyBody(change, "Split keeps the remainder")
	delete(body, "run_url")
	body["branch"] = pr.HeadRef
	if _, code := e.requestEarly(t, bob, "local/bob", body); code != http.StatusForbidden {
		t.Fatalf("read permission: %d", code)
	}
	created, code := e.requestEarly(t, alice, "local/alice", body)
	if code != http.StatusAccepted {
		t.Fatalf("write permission: %d", code)
	}
	r := e.waitEarly(t, alice, created.ID)
	if r.Status != "done" || r.PullRequest != pr.Number || r.RequestedBy != "dev-alice" {
		t.Fatalf("early result: %+v", r)
	}
	// The early review starts from the ledger of the pull request, so the
	// finding keeps its ID.
	if len(r.Findings) != 1 || r.Findings[0].ID != "S-1" {
		t.Fatalf("early findings: %+v", r.Findings)
	}
}
