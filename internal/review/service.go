package review

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alternayte/sayso/internal/auth"
	"github.com/alternayte/sayso/internal/findings"
	"github.com/alternayte/sayso/internal/runner"
)

// ServiceAPI is the API that a program reads with a service key: the
// connection test and the result of a pull request head (issue #38).
type ServiceAPI struct {
	*API
	// Version is the version of the running binary.
	Version string
	// BaseURL is SAYSO_BASE_URL, for the links to round pages.
	BaseURL string
	// AppSlug returns the slug of the GitHub App, or an empty text before setup.
	AppSlug func(context.Context) string
}

type ConnectionBody struct {
	Version    string `json:"version" doc:"The version of the running Sayso binary"`
	AppSlug    string `json:"app_slug,omitempty" doc:"The slug of the GitHub App of this Sayso"`
	Repository string `json:"repository,omitempty"`
	Mode       string `json:"mode,omitempty" enum:"off,shadow,comment,gate"`
}

type OverrideBody struct {
	Login  string    `json:"login"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

type ServiceChallenge struct {
	Outcome string `json:"outcome" enum:"confirmed,downgraded,refuted,duplicate,not_challenged" doc:"not_challenged when the challenge stage did not check the finding"`
	Reason  string `json:"reason,omitempty"`
}

type ServiceFinding struct {
	ID          string           `json:"id" doc:"The ledger ID, S-<n>"`
	Status      string           `json:"status" enum:"open,fixed,withdrawn,dismissed,conceded,resolved_by_human"`
	Severity    string           `json:"severity" enum:"blocker,major,minor,nit"`
	Category    string           `json:"category"`
	Blocking    bool             `json:"blocking"`
	PreExisting bool             `json:"pre_existing"`
	Evidence    runner.Evidence  `json:"evidence"`
	Challenge   ServiceChallenge `json:"challenge"`
	Path        string           `json:"path"`
	StartLine   int              `json:"start_line"`
	EndLine     int              `json:"end_line"`
	Title       string           `json:"title"`
	Body        string           `json:"body"`
	Answer      *ServiceAnswer   `json:"answer,omitempty" doc:"The decision on the answer that contested the finding, when the round is done"`
}

type ServiceAnswer struct {
	Outcome string `json:"outcome" enum:"withdrawn,kept"`
	Reason  string `json:"reason"`
}

// ServiceResult is the review result of one head, or of one early review.
type ServiceResult struct {
	Status   string        `json:"status" enum:"none,queued,running,publishing,done,failed,cancelled,budget_exceeded,skipped" doc:"none when the head has no round yet"`
	Reason   string        `json:"reason,omitempty" doc:"Why the round failed, was cancelled or was skipped"`
	WaitsFor string        `json:"waits_for,omitempty" doc:"What a queued round waits for"`
	Mode     string        `json:"mode" enum:"off,shadow,comment,gate" doc:"A blocking verdict fails the check only in gate"`
	Verdict  string        `json:"verdict,omitempty" enum:"blocking,changes_suggested,looks_good"`
	Risk     string        `json:"risk,omitempty" enum:"low,medium,high,critical"`
	Override *OverrideBody `json:"override" doc:"A maintainer used /sayso override: the check is success whatever the verdict"`
	RoundID  string        `json:"round_id,omitempty"`
	RoundURL string        `json:"round_url,omitempty"`
	// BlockedBy names the rule that a person can lift to get a round.
	BlockedBy string           `json:"blocked_by,omitempty" enum:"skip_label,paused,draft,budget" doc:"Why the head has no round, with status none or skipped"`
	CostUSD   float64          `json:"cost_usd" doc:"The model cost of the round in USD"`
	Findings  []ServiceFinding `json:"findings" doc:"The open findings of the ledger and the findings that this round closed"`
}

func serviceFinding(f findings.Finding) ServiceFinding {
	ch := ServiceChallenge{Outcome: "not_challenged"}
	if f.Challenge != nil {
		ch = ServiceChallenge{Outcome: f.Challenge.Outcome, Reason: f.Challenge.Reason}
	}
	return ServiceFinding{ID: f.Label(), Status: f.Status, Severity: f.Severity, Category: f.Category, Blocking: f.Blocking, PreExisting: f.PreExisting,
		Evidence: f.Evidence, Challenge: ch,
		Path: f.Path, StartLine: f.StartLine, EndLine: f.EndLine, Title: f.Title, Body: f.Body}
}

// serviceAnswer is the decision on an answer after a finished round. A
// round that did not check an open finding keeps it.
func serviceAnswer(f findings.Finding) *ServiceAnswer {
	switch {
	case f.Answer == nil:
		return nil
	case f.Answer.Outcome != "":
		return &ServiceAnswer{Outcome: f.Answer.Outcome, Reason: f.Answer.Decision}
	case f.Status == findings.StatusOpen:
		return &ServiceAnswer{Outcome: findings.AnswerKept, Reason: "The round did not check this answer."}
	}
	return nil
}

// roundResult builds the result of a round: its state, and the ledger of
// its review as this round left it. The ledger has each open finding,
// also one that the round did not check, and each finding that the round
// closed.
func (a *ServiceAPI) roundResult(ctx context.Context, roundID uuid.UUID, mode string) (ServiceResult, error) {
	out := ServiceResult{Mode: mode, RoundID: roundID.String(), RoundURL: strings.TrimRight(a.BaseURL, "/") + "/rounds/" + roundID.String(), Findings: []ServiceFinding{}}
	var reviewID uuid.UUID
	var override []byte
	if err := a.Pool.QueryRow(ctx, `SELECT review_id, status, failure_reason, waits_for, coalesce(verdict, ''), coalesce(risk, ''), override,
		(SELECT coalesce(sum(cost_usd), 0)::float8 FROM agent_runs WHERE round_id = rounds.id) FROM rounds WHERE id = $1`, roundID).
		Scan(&reviewID, &out.Status, &out.Reason, &out.WaitsFor, &out.Verdict, &out.Risk, &override, &out.CostUSD); err != nil {
		return out, err
	}
	if len(override) > 0 && string(override) != "null" {
		out.Override = &OverrideBody{}
		if err := json.Unmarshal(override, out.Override); err != nil {
			return out, err
		}
	}
	// The ledger as this round left it: the findings that existed at the
	// round, with their status until the next round of the review started
	// (now for the newest round). Severity and location are the current
	// ones.
	rows, err := a.Pool.Query(ctx, `
		WITH me AS (SELECT review_id, created_at FROM rounds WHERE id = $1),
		cutoff AS (SELECT coalesce((SELECT min(r.created_at) FROM rounds r, me WHERE r.review_id = me.review_id AND r.created_at > me.created_at), now()) AS at)
		SELECT f.id,
			coalesce((SELECT CASE WHEN e.type IN ('raised', 'reopened') THEN 'open' ELSE e.type END
				FROM finding_events e LEFT JOIN rounds er ON er.id = e.round_id, me, cutoff
				WHERE e.finding_id = f.id AND e.type IN ('raised', 'reopened', 'fixed', 'withdrawn', 'dismissed', 'conceded', 'resolved_by_human')
					AND (er.created_at <= me.created_at OR (e.round_id IS NULL AND e.at <= cutoff.at))
				ORDER BY e.at DESC, e.id DESC LIMIT 1), f.status),
			EXISTS (SELECT 1 FROM finding_events e WHERE e.finding_id = f.id AND e.round_id = $1 AND f.first_round_id <> $1
				AND e.type IN ('fixed', 'withdrawn', 'dismissed', 'conceded', 'resolved_by_human'))
		FROM findings f JOIN rounds fr ON fr.id = f.first_round_id, me
		WHERE f.review_id = me.review_id AND fr.created_at <= me.created_at`, roundID)
	if err != nil {
		return out, err
	}
	type state struct {
		status string
		closed bool
	}
	at := map[uuid.UUID]state{}
	for rows.Next() {
		var id uuid.UUID
		var st state
		if err := rows.Scan(&id, &st.status, &st.closed); err != nil {
			rows.Close()
			return out, err
		}
		at[id] = st
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	err = pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		fs, err := findings.List(ctx, tx, reviewID)
		if err != nil {
			return err
		}
		for _, f := range fs {
			st, ok := at[f.ID]
			if !ok || (st.status != findings.StatusOpen && !st.closed) {
				continue
			}
			if st.status != f.Status {
				// A close clears the stored mark; the mark of a finding that
				// was open then follows the blocking rule and the verdict.
				f.Status = st.status
				f.Blocking = st.status == findings.StatusOpen && out.Verdict == findings.VerdictBlocking && !f.PreExisting &&
					findings.Blocking(f.Severity, f.Evidence.Kind, f.Challenge, true)
			}
			sf := serviceFinding(f)
			if out.Status == "done" {
				sf.Answer = serviceAnswer(f)
			}
			out.Findings = append(out.Findings, sf)
		}
		return nil
	})
	return out, err
}

// repositoryMode returns the mode of a repository that the caller may read.
// Every service operation on a repository goes through it: a service key
// limited to other repositories gets 403.
func (a *ServiceAPI) repositoryMode(ctx context.Context, full string) (string, error) {
	_, mode, err := a.repository(ctx, full)
	return mode, err
}

// repository finds a repository that Sayso serves and that the caller may
// read, with its ID and mode.
func (a *ServiceAPI) repository(ctx context.Context, full string) (uuid.UUID, string, error) {
	var id uuid.UUID
	var mode string
	err := a.Pool.QueryRow(ctx, `SELECT id, mode FROM repositories WHERE lower(full_name) = lower($1) AND removed_at IS NULL`, full).Scan(&id, &mode)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, "", huma.Error404NotFound("Sayso does not know the repository " + full + ": install the GitHub App on it")
	}
	if err != nil {
		return id, "", err
	}
	if k := auth.ServiceKeyFrom(ctx); k != nil && !k.Allows(id) {
		return id, "", huma.Error403Forbidden("this service key does not cover " + full)
	}
	return id, mode, nil
}

// Register adds the service operations. service is the metadata that
// allows a service key.
func (a *ServiceAPI) Register(api huma.API, service map[string]any) {
	tags := []string{"service"}
	huma.Register(api, huma.Operation{OperationID: "get-service-connection", Method: http.MethodGet, Path: "/service/connection", Tags: tags, Metadata: service,
		Summary: "Test the connection", Description: "Returns the Sayso version and, with a repository, its mode."},
		func(ctx context.Context, in *struct {
			Repository string `query:"repository" doc:"owner/name"`
		}) (*struct{ Body ConnectionBody }, error) {
			out := ConnectionBody{Version: a.Version}
			if a.AppSlug != nil {
				out.AppSlug = a.AppSlug(ctx)
			}
			if in.Repository != "" {
				mode, err := a.repositoryMode(ctx, in.Repository)
				if err != nil {
					return nil, err
				}
				out.Repository, out.Mode = in.Repository, mode
			}
			return &struct{ Body ConnectionBody }{out}, nil
		})

	huma.Register(api, huma.Operation{OperationID: "get-service-head-result", Method: http.MethodGet, Path: "/service/reviews/{owner}/{name}/{number}/heads/{sha}", Tags: tags, Metadata: service,
		Summary: "Read the review result of a head", Description: "Returns the newest round of a pull request head with its verdict and findings. A head with no round has status none."},
		func(ctx context.Context, in *struct {
			Owner  string `path:"owner"`
			Name   string `path:"name"`
			Number int    `path:"number"`
			SHA    string `path:"sha" pattern:"^[0-9a-f]{40}$"`
		}) (*struct{ Body ServiceResult }, error) {
			full := in.Owner + "/" + in.Name
			mode, err := a.repositoryMode(ctx, full)
			if err != nil {
				return nil, err
			}
			r, err := a.headResult(ctx, full, mode, in.Number, in.SHA)
			return &struct{ Body ServiceResult }{r}, err
		})
}

// headResult is the result of the newest round of a head. An early review
// that the head waits for is its round until Sayso posts it.
func (a *ServiceAPI) headResult(ctx context.Context, full, mode string, number int, sha string) (ServiceResult, error) {
	var roundID, claimed *uuid.UUID
	var blockedBy, blockedReason string
	err := a.Pool.QueryRow(ctx, `SELECT
			(SELECT id FROM rounds WHERE review_id = rv.id AND head_sha = $3 ORDER BY created_at DESC LIMIT 1),
			(SELECT e.round_id FROM early_reviews e JOIN rounds ro ON ro.id = e.round_id WHERE e.claim_review_id = rv.id AND e.claim_head_sha = $3 AND e.posted_at IS NULL
				AND ro.status IN ('queued', 'running', 'publishing', 'done') LIMIT 1),
			CASE WHEN rv.blocked_head = $3 THEN rv.blocked_by ELSE '' END, CASE WHEN rv.blocked_head = $3 THEN rv.blocked_reason ELSE '' END
		FROM reviews rv JOIN repositories rp ON rp.id = rv.repository_id WHERE lower(rp.full_name) = lower($1) AND rv.pr_number = $2`, full, number, sha).
		Scan(&roundID, &claimed, &blockedBy, &blockedReason)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ServiceResult{}, err
	}
	switch {
	case claimed != nil:
		r, err := a.roundResult(ctx, *claimed, mode)
		if r.Status == "done" {
			// The result gets its final finding numbers with the post.
			r.Status, r.Verdict, r.Findings = "publishing", "", []ServiceFinding{}
		}
		return r, err
	case roundID != nil:
		r, err := a.roundResult(ctx, *roundID, mode)
		if r.Status == "skipped" {
			r.BlockedBy = blockedBy
		}
		return r, err
	}
	return ServiceResult{Status: "none", Reason: cmp.Or(blockedReason, "this head has no round yet"), BlockedBy: blockedBy, Mode: mode, Findings: []ServiceFinding{}}, nil
}
