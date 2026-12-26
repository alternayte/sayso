package review

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/alternayte/sayso/internal/audit"
	"github.com/alternayte/sayso/internal/findings"
	"github.com/alternayte/sayso/internal/github"
	"github.com/alternayte/sayso/internal/publish"
	"github.com/alternayte/sayso/internal/repos"
	"github.com/alternayte/sayso/internal/review/signals"
	"github.com/alternayte/sayso/internal/runner"
)

// EarlyInput is the input of the EarlyReview workflow.
type EarlyInput struct {
	EarlyID      uuid.UUID `json:"early_id"`
	RoundID      uuid.UUID `json:"round_id"`
	RepositoryID uuid.UUID `json:"repository_id"`
}

// FinishEarlyInput ends an early review with a status.
type FinishEarlyInput struct {
	EarlyID uuid.UUID `json:"early_id"`
	Status  string    `json:"status"`
	Reason  string    `json:"reason,omitempty"`
}

// EarlyEnd tells the workflow what follows the end of an early review.
type EarlyEnd struct {
	// Post: a pull request head with the same content waits for it.
	Post bool `json:"post,omitempty"`
	// Restart is the workflow of a pull request that waited for an early
	// review that did not finish: it gets a normal round.
	Restart string `json:"restart,omitempty"`
	// Head is the head commit of that pull request.
	Head string `json:"head,omitempty"`
}

// EarlyReview runs one early review (issue #40): resolve the config from
// the base, wait for an agent run slot, run the agent on the base plus the
// patch, and reconcile its ledger. It writes nothing to GitHub, unless a
// pull request head with the same content waits for it.
func EarlyReview(ctx workflow.Context, in EarlyInput) (err error) {
	sctx := shortOptions(ctx)
	status, reason := "done", ""
	defer func() {
		if err != nil {
			status, reason = "failed", reasonOf(err)
			if temporal.IsCanceledError(err) || errors.Is(ctx.Err(), workflow.ErrCanceled) {
				status, reason = "cancelled", operatorReason
			}
			err = nil
		}
		dctx, _ := workflow.NewDisconnectedContext(sctx)
		var end EarlyEnd
		if e := workflow.ExecuteActivity(dctx, act.FinishEarly, FinishEarlyInput{EarlyID: in.EarlyID, Status: status, Reason: reason}).Get(dctx, &end); e != nil {
			err = e
			return
		}
		if end.Post {
			var round *uuid.UUID
			if e := workflow.ExecuteActivity(dctx, act.PostClaimedEarly, in.EarlyID).Get(dctx, &round); e != nil {
				err = e
				return
			}
			if round != nil {
				err = workflow.ExecuteActivity(dctx, act.Publish, *round).Get(dctx, nil)
			}
		}
		if end.Restart != "" {
			s := signals.Signal{Trigger: signals.TriggerReconcile, HeadSHA: end.Head}
			_ = workflow.SignalExternalWorkflow(dctx, end.Restart, "", signals.SignalHeadUpdated, s).Get(dctx, nil)
		}
	}()

	if err := workflow.ExecuteActivity(sctx, act.ResolveEarlyConfig, in.EarlyID).Get(sctx, nil); err != nil {
		return err
	}
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 24 * time.Hour, HeartbeatTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{InitialInterval: time.Second, MaximumInterval: 10 * time.Second},
	})
	var admission uuid.UUID
	if err := workflow.ExecuteActivity(actx, act.Admit, AdmitInput{RoundID: &in.RoundID, RepositoryID: in.RepositoryID, Kind: KindRound}).Get(actx, &admission); err != nil {
		return err
	}
	if err := workflow.ExecuteActivity(sctx, act.MarkEarlyStarted, in.RoundID).Get(sctx, nil); err != nil {
		dctx, _ := workflow.NewDisconnectedContext(sctx)
		_ = workflow.ExecuteActivity(dctx, act.Release, admission).Get(dctx, nil)
		return err
	}
	var timeoutMin int
	if err := workflow.ExecuteActivity(sctx, act.RoundTimeout, in.RoundID).Get(sctx, &timeoutMin); err != nil {
		return err
	}
	rctx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		TaskQueue:           signals.AgentRunsQueue,
		StartToCloseTimeout: time.Duration(timeoutMin)*time.Minute + 5*time.Minute,
		HeartbeatTimeout:    time.Minute,
		WaitForCancellation: true,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 2},
	})
	runErr := workflow.ExecuteActivity(rctx, agent.RunAgent, RunAgentInput{RoundID: in.RoundID, AdmissionID: admission}).Get(rctx, nil)
	dctx, _ := workflow.NewDisconnectedContext(sctx)
	_ = workflow.ExecuteActivity(dctx, act.Release, admission).Get(dctx, nil)
	if runErr != nil {
		return runErr
	}
	var rec Reconciled
	if err := workflow.ExecuteActivity(sctx, act.ReconcileLedger, in.RoundID).Get(sctx, &rec); err != nil {
		return err
	}
	if rec.Status != "" {
		status, reason = rec.Status, rec.Reason
	}
	return nil
}

// patchFiles reads the changed paths and the added and removed line counts
// of a git patch.
func patchFiles(patch []byte) (files []string, adds, dels int) {
	sc := bufio.NewScanner(bytes.NewReader(patch))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		l := sc.Text()
		switch {
		case strings.HasPrefix(l, "diff --git "):
			if i := strings.LastIndex(l, " b/"); i > 0 {
				files = append(files, l[i+3:])
			}
		case strings.HasPrefix(l, "+++ "), strings.HasPrefix(l, "--- "):
		case strings.HasPrefix(l, "+"):
			adds++
		case strings.HasPrefix(l, "-"):
			dels++
		}
	}
	return files, adds, dels
}

// ResolveEarlyConfig builds the spec of an early review. .sayso.yml, the
// skill and the prompt files come from the base commit, as for a round.
func (a *Activities) ResolveEarlyConfig(ctx context.Context, earlyID uuid.UUID) error {
	var roundID, reviewID uuid.UUID
	var base, tree, title, description, requestedBy, full string
	var prNumber *int
	var storeID *uuid.UUID
	var patchKey *string
	var hasPrevious bool
	err := a.Pool.QueryRow(ctx, `SELECT e.round_id, e.review_id, (SELECT full_name FROM repositories WHERE id = e.repository_id), e.base_sha, e.tree_sha, e.title, e.description, e.requested_by, e.pr_number, e.patch_store_id, e.patch_key,
			coalesce(p.patch_key IS NOT NULL, false)
		FROM early_reviews e LEFT JOIN early_reviews p ON p.id = e.previous_id WHERE e.id = $1`, earlyID).
		Scan(&roundID, &reviewID, &full, &base, &tree, &title, &description, &requestedBy, &prNumber, &storeID, &patchKey, &hasPrevious)
	if err != nil {
		return err
	}
	if storeID == nil || patchKey == nil {
		return temporal.NewNonRetryableApplicationError("the patch of the early review is no longer stored", "no_patch", nil)
	}
	store, err := a.Stores.ByID(ctx, *storeID)
	if err != nil {
		return err
	}
	rc, err := store.Get(ctx, *patchKey)
	if err != nil {
		return err
	}
	patch, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		return err
	}
	repo, err := repos.New(a.Pool).ByFullName(ctx, full)
	if err != nil {
		return err
	}
	gh, err := a.GitHub(ctx, repo.InstallationID, repo.FullName)
	if err != nil {
		return err
	}
	eff, skill, skael, err := a.repoConfig(ctx, gh, repo, base)
	if err != nil {
		return err
	}
	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	ledger, err := findings.List(ctx, tx, reviewID)
	_ = tx.Rollback(ctx)
	if err != nil {
		return err
	}
	entries := []runner.LedgerEntry{}
	for _, f := range ledger {
		if f.Status == findings.StatusOpen {
			e := ledgerEntry(f)
			if f.Answer != nil && f.Answer.Outcome == "" {
				e.LastAppReply, e.LastAppReplyBy = f.Answer.Claim(), f.Answer.By
			}
			entries = append(entries, e)
		}
	}
	files, adds, dels := patchFiles(patch)
	pull := runner.SpecPullRequest{Title: title, Body: description, Author: requestedBy, Labels: []string{}, DiffStat: fmt.Sprintf("%d files, +%d -%d", len(files), adds, dels), ChangedFiles: files}
	if prNumber != nil {
		pull.Number = *prNumber
	}
	return a.storeConfig(ctx, roundConfig{RoundID: roundID, Repo: repo, Effective: eff, Skill: skill, Skael: skael, Base: base,
		PullRequest: pull, Ledger: entries, Early: &runner.SpecEarlyReview{TreeSHA: tree, Previous: hasPrevious}})
}

// MarkEarlyStarted sets an early review running when its agent run slot is
// free. It writes nothing to GitHub.
func (a *Activities) MarkEarlyStarted(ctx context.Context, roundID uuid.UUID) error {
	_, err := a.Pool.Exec(ctx, `UPDATE rounds SET status = 'running', waits_for = '', started_at = coalesce(started_at, now()) WHERE id = $1 AND status = 'queued'`, roundID)
	return err
}

// FinishEarly stores the end of an early review. A pull request head that
// waits for it gets the result, or a normal round when it did not finish.
func (a *Activities) FinishEarly(ctx context.Context, in FinishEarlyInput) (EarlyEnd, error) {
	var roundID uuid.UUID
	var claimReview *uuid.UUID
	var claimHead *string
	var claimCheck *int64
	if err := a.Pool.QueryRow(ctx, `SELECT round_id, claim_review_id, claim_head_sha, claim_check_id FROM early_reviews WHERE id = $1`, in.EarlyID).
		Scan(&roundID, &claimReview, &claimHead, &claimCheck); err != nil {
		return EarlyEnd{}, err
	}
	if in.Status == "done" {
		if _, err := a.Pool.Exec(ctx, `UPDATE rounds SET status = 'done', waits_for = '', finished_at = coalesce(finished_at, now()) WHERE id = $1 AND status = 'publishing'`, roundID); err != nil {
			return EarlyEnd{}, err
		}
	} else {
		if _, err := a.Pool.Exec(ctx, `UPDATE rounds SET status = $2, waits_for = '', failure_reason = CASE WHEN $2 = 'cancelled' AND cancelled_by <> '' THEN cancelled_by ELSE $3 END,
			finished_at = now() WHERE id = $1 AND status NOT IN ('done', 'failed', 'cancelled', 'budget_exceeded')`, roundID, in.Status, in.Reason); err != nil {
			return EarlyEnd{}, err
		}
		if _, err := a.Pool.Exec(ctx, `UPDATE agent_runs SET cancel_requested = true WHERE id = (SELECT agent_run_id FROM rounds WHERE id = $1) AND status IN ('queued', 'running')`, roundID); err != nil {
			return EarlyEnd{}, err
		}
	}
	if claimReview == nil || claimHead == nil {
		if in.Status != "done" {
			return EarlyEnd{}, nil
		}
		return a.sameHead(ctx, in.EarlyID)
	}
	var status, reason, wf, full, mode string
	var inst int64
	if err := a.Pool.QueryRow(ctx, `SELECT ro.status, ro.failure_reason, rv.workflow_id, rp.full_name, rp.mode, rp.installation_id FROM rounds ro, reviews rv
		JOIN repositories rp ON rp.id = rv.repository_id WHERE ro.id = $1 AND rv.id = $2`, roundID, *claimReview).Scan(&status, &reason, &wf, &full, &mode, &inst); err != nil {
		return EarlyEnd{}, err
	}
	if status == "done" {
		return EarlyEnd{Post: true}, nil
	}
	// The waiting head gets a normal round. Its check shows why the early
	// review ended until that round takes the check over; a draft gets no
	// round, so the check keeps the reason.
	if claimCheck != nil && mode != "shadow" && mode != "off" {
		gh, err := a.GitHub(ctx, inst, full)
		if err != nil {
			return EarlyEnd{}, err
		}
		run := github.CheckRun{ID: *claimCheck, Name: publish.CheckName, HeadSHA: *claimHead, ExternalID: roundID.String(), Status: "completed", Conclusion: "neutral",
			Output: &github.CheckOutput{Title: "Early review " + status, Summary: publish.Safe(cmp.Or(reason, "The early review of this content did not finish."))}}
		if err := gh.Client.UpdateCheckRun(ctx, gh.Token, gh.Inst, full, run); err != nil {
			return EarlyEnd{}, err
		}
	}
	if _, err := a.Pool.Exec(ctx, `UPDATE early_reviews SET claim_review_id = NULL WHERE id = $1`, in.EarlyID); err != nil {
		return EarlyEnd{}, err
	}
	return EarlyEnd{Restart: wf, Head: *claimHead}, nil
}

// sameHead finds the pull request of a finished early review when its head
// already has this content. A program that only contests findings pushes
// nothing, so no webhook comes, and the old result would stay on the head.
func (a *Activities) sameHead(ctx context.Context, earlyID uuid.UUID) (EarlyEnd, error) {
	var wf, full, tree, head string
	var inst int64
	err := a.Pool.QueryRow(ctx, `SELECT rv.workflow_id, rp.full_name, rp.installation_id, e.tree_sha, rv.head_sha FROM early_reviews e
		JOIN reviews rv ON rv.repository_id = e.repository_id AND rv.pr_number = e.pr_number JOIN repositories rp ON rp.id = rv.repository_id
		WHERE e.id = $1 AND e.posted_at IS NULL AND rv.base_sha = e.base_sha AND rv.head_sha <> '' AND rv.state <> 'closed'`, earlyID).Scan(&wf, &full, &inst, &tree, &head)
	if errors.Is(err, pgx.ErrNoRows) {
		return EarlyEnd{}, nil
	}
	if err != nil {
		return EarlyEnd{}, err
	}
	gh, err := a.GitHub(ctx, inst, full)
	if err != nil {
		return EarlyEnd{}, err
	}
	c, err := gh.Client.GetCommit(ctx, gh.Token, gh.Inst, full, head)
	if err != nil {
		return EarlyEnd{}, err
	}
	if c.Tree.SHA != tree {
		return EarlyEnd{}, nil
	}
	return EarlyEnd{Restart: wf, Head: head}, nil
}

// PostClaimedEarly posts a finished early review on the pull request head
// that waited for it. It returns nil when a newer head replaced that head.
func (a *Activities) PostClaimedEarly(ctx context.Context, earlyID uuid.UUID) (*uuid.UUID, error) {
	// The rules of Decide apply again at the end: a closed pull request, the
	// skip label and a paused review get no post.
	var full, mode, state string
	var inst int64
	var number int
	var head string
	var check *int64
	var roundID uuid.UUID
	err := a.Pool.QueryRow(ctx, `SELECT rp.full_name, rp.mode, rp.installation_id, rv.pr_number, rv.state, e.claim_head_sha, e.claim_check_id, e.round_id
		FROM early_reviews e JOIN reviews rv ON rv.id = e.claim_review_id JOIN repositories rp ON rp.id = rv.repository_id
		WHERE e.id = $1 AND e.posted_at IS NULL`, earlyID).Scan(&full, &mode, &inst, &number, &state, &head, &check, &roundID)
	if err == nil {
		gh, err := a.GitHub(ctx, inst, full)
		if err != nil {
			return nil, err
		}
		pr, err := gh.Client.GetPull(ctx, gh.Token, gh.Inst, full, number)
		if err != nil {
			return nil, err
		}
		pr.Draft = false
		if d := a.blocked(ctx, pr, state == "paused", false); d.Reason != "" {
			if check != nil && mode != "shadow" && mode != "off" {
				run := github.CheckRun{ID: *check, Name: publish.CheckName, HeadSHA: head, ExternalID: roundID.String(), Status: "completed", Conclusion: "skipped",
					Output: &github.CheckOutput{Title: "Review skipped", Summary: publish.Safe(d.Reason)}}
				if err := gh.Client.UpdateCheckRun(ctx, gh.Token, gh.Inst, full, run); err != nil {
					return nil, err
				}
			}
			if _, err := a.Pool.Exec(ctx, `UPDATE reviews SET blocked_by = $2, blocked_reason = $3, blocked_head = $4 WHERE id = (SELECT claim_review_id FROM early_reviews WHERE id = $1)`,
				earlyID, d.BlockedBy, d.Reason, head); err != nil {
				return nil, err
			}
			_, err := a.Pool.Exec(ctx, `UPDATE early_reviews SET claim_review_id = NULL, claim_check_id = NULL WHERE id = $1`, earlyID)
			return nil, err
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var out *uuid.UUID
	err = pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var claimReview, postedReview *uuid.UUID
		var claimHead *string
		var current string
		var roundID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT e.round_id, e.claim_review_id, e.claim_head_sha, e.posted_review_id, coalesce(rv.head_sha, '') FROM early_reviews e
			LEFT JOIN reviews rv ON rv.id = e.claim_review_id WHERE e.id = $1 FOR UPDATE OF e`, earlyID).Scan(&roundID, &claimReview, &claimHead, &postedReview, &current); err != nil {
			return err
		}
		if postedReview != nil {
			out = &roundID
			return nil
		}
		if claimReview == nil || claimHead == nil || *claimHead != current {
			_, err := tx.Exec(ctx, `UPDATE early_reviews SET claim_review_id = NULL WHERE id = $1`, earlyID)
			return err
		}
		id, err := postEarly(ctx, tx, earlyID, *claimReview, *claimHead)
		if errors.Is(err, errEarlyPosted) {
			return nil
		}
		out = &id
		return err
	})
	return out, err
}

// earlyMatch is a finished or running early review with the same merge
// base and tree as a pull request head.
type earlyMatch struct {
	ID, RoundID uuid.UUID
	Status      string
	// Posted: Sayso already posted it on this head; Decide runs again.
	Posted bool
}

// matchEarly finds an early review of the repository with the merge base
// and the tree of the head. It reads the tree from GitHub only when an
// early review with this base waits.
func (a *Activities) matchEarly(ctx context.Context, gh publish.Session, full string, repoID, reviewID uuid.UUID, base, head string) (*earlyMatch, error) {
	var m earlyMatch
	// A post whose Publish did not run yet, for example after a retry of
	// Decide. A published one is the round of this head and base.
	// A preview without published_at is a post that still runs, or one that
	// GitHub refused: the reconciler starts it again after 15 minutes.
	var published bool
	err := a.Pool.QueryRow(ctx, `SELECT e.id, e.round_id, ro.status,
			e.published_at IS NOT NULL OR (ro.preview IS NOT NULL AND e.posted_at > now() - interval '15 minutes') FROM early_reviews e JOIN rounds ro ON ro.id = e.round_id
		WHERE e.posted_review_id = $1 AND e.posted_head_sha = $2 AND ro.base_sha = $3 LIMIT 1`, reviewID, head, base).Scan(&m.ID, &m.RoundID, &m.Status, &published)
	if err == nil {
		if published {
			return nil, nil
		}
		m.Posted = true
		return &m, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var waiting bool
	if err := a.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM early_reviews e JOIN rounds ro ON ro.id = e.round_id
		WHERE e.repository_id = $1 AND e.base_sha = $2 AND e.posted_at IS NULL AND ro.status IN ('queued', 'running', 'publishing', 'done'))`, repoID, base).Scan(&waiting); err != nil {
		return nil, err
	}
	if !waiting {
		return nil, nil
	}
	c, err := gh.Client.GetCommit(ctx, gh.Token, gh.Inst, full, head)
	if err != nil {
		return nil, err
	}
	err = a.Pool.QueryRow(ctx, `SELECT e.id, e.round_id, ro.status FROM early_reviews e JOIN rounds ro ON ro.id = e.round_id
		WHERE e.repository_id = $1 AND e.base_sha = $2 AND e.tree_sha = $3 AND e.posted_at IS NULL AND ro.status IN ('queued', 'running', 'publishing', 'done')
		ORDER BY ro.status = 'done' DESC, e.created_at DESC LIMIT 1`, repoID, base, c.Tree.SHA).Scan(&m.ID, &m.RoundID, &m.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &m, err
}

// claimEarly makes a running early review the round of a pull request head:
// the check run shows it in progress, and the result is posted at its end.
// A claim of an older head of the same pull request ends.
func (a *Activities) claimEarly(ctx context.Context, gh publish.Session, full, mode string, m *earlyMatch, reviewID uuid.UUID, head string) (bool, error) {
	var claimed *uuid.UUID
	var claimedHead *string
	if err := a.Pool.QueryRow(ctx, `SELECT claim_review_id, claim_head_sha FROM early_reviews WHERE id = $1`, m.ID).Scan(&claimed, &claimedHead); err != nil {
		return false, err
	}
	if claimed != nil && *claimed == reviewID && claimedHead != nil && *claimedHead == head {
		return true, nil
	}
	// Another pull request with the same content waits for it already: this
	// one gets a normal round.
	if claimed != nil && *claimed != reviewID {
		return false, nil
	}
	var check *int64
	if mode != "shadow" && mode != "off" {
		run := github.CheckRun{Name: publish.CheckName, HeadSHA: head, ExternalID: m.RoundID.String(), Status: "in_progress",
			Output: &github.CheckOutput{Title: "Reviewing " + head[:min(7, len(head))], Summary: "An early review of this content runs. Sayso posts its result here when it ends."}}
		created, err := gh.Client.CreateCheckRun(ctx, gh.Token, gh.Inst, full, run)
		if err != nil {
			return false, err
		}
		check = &created.ID
	}
	_, err := a.Pool.Exec(ctx, `UPDATE early_reviews SET claim_review_id = $2, claim_head_sha = $3, claim_check_id = $4 WHERE id = $1`, m.ID, reviewID, head, check)
	return err == nil, err
}

// dropClaims ends the claims of older heads of a pull request: a newer
// commit replaces them as it replaces a round.
func (a *Activities) dropClaims(ctx context.Context, gh publish.Session, full, mode string, reviewID uuid.UUID, head string) error {
	rows, err := a.Pool.Query(ctx, `SELECT id, claim_head_sha, claim_check_id, round_id FROM early_reviews WHERE claim_review_id = $1 AND claim_head_sha <> $2`, reviewID, head)
	if err != nil {
		return err
	}
	type claim struct {
		id, round uuid.UUID
		head      string
		check     *int64
	}
	var cs []claim
	for rows.Next() {
		var c claim
		if err := rows.Scan(&c.id, &c.head, &c.check, &c.round); err != nil {
			rows.Close()
			return err
		}
		cs = append(cs, c)
	}
	rows.Close()
	for _, c := range cs {
		if c.check != nil && mode != "shadow" && mode != "off" {
			run := github.CheckRun{ID: *c.check, Name: publish.CheckName, HeadSHA: c.head, ExternalID: c.round.String(), Status: "completed", Conclusion: "neutral",
				Output: &github.CheckOutput{Title: "Superseded by " + head[:min(7, len(head))], Summary: "A newer commit replaced this head."}}
			if err := gh.Client.UpdateCheckRun(ctx, gh.Token, gh.Inst, full, run); err != nil {
				return err
			}
		}
		if _, err := a.Pool.Exec(ctx, `UPDATE early_reviews SET claim_review_id = NULL, claim_check_id = NULL WHERE id = $1`, c.id); err != nil {
			return err
		}
	}
	return nil
}

// ledgerRow is a finding as postEarly needs it.
type ledgerRow struct {
	ID       uuid.UUID
	Seq      int
	Status   string
	Source   *uuid.UUID
	Comment  *int64
	Previous *uuid.UUID
}

func ledgerRows(ctx context.Context, tx pgx.Tx, reviewID uuid.UUID) ([]ledgerRow, error) {
	rows, err := tx.Query(ctx, `SELECT id, seq, status, source_id, comment_id, previous_id FROM findings WHERE review_id = $1 ORDER BY seq`, reviewID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (ledgerRow, error) {
		var l ledgerRow
		err := r.Scan(&l.ID, &l.Seq, &l.Status, &l.Source, &l.Comment, &l.Previous)
		return l, err
	})
}

// errEarlyPosted: another pull request head got the early review first.
var errEarlyPosted = errors.New("the early review is posted on another pull request")

// humanStatus is a status that a person set. It wins over an early review.
func humanStatus(s string) bool {
	return s == findings.StatusDismissed || s == findings.StatusConceded || s == findings.StatusResolvedByHuman
}

// carryEvents gives the finding "to" of a pull request the events that the
// earlier attempts wrote on the copies behind "from". The posted round stands
// for those attempts, so the events get its ID. The attempts keep their own
// events, because their results stay readable.
func carryEvents(ctx context.Context, tx pgx.Tx, from, to, roundID uuid.UUID) error {
	rows, err := tx.Query(ctx, `
		WITH RECURSIVE copies AS (
			SELECT source_id AS id FROM findings WHERE id = $1
			UNION
			SELECT f.source_id FROM findings f JOIN copies c ON f.id = c.id WHERE c.id <> $2)
		SELECT e.actor, e.type, e.reason, e.at FROM finding_events e JOIN copies c ON c.id = e.finding_id
		WHERE c.id <> $2 AND NOT EXISTS (SELECT 1 FROM finding_events x WHERE x.finding_id = $2 AND x.type = e.type AND x.at = e.at)
		ORDER BY e.at, e.id`, from, to)
	if err != nil {
		return err
	}
	type event struct {
		Actor, Type string
		Reason      *string
		At          time.Time
	}
	events, err := pgx.CollectRows(rows, pgx.RowToStructByPos[event])
	if err != nil {
		return err
	}
	for _, e := range events {
		if _, err := tx.Exec(ctx, `INSERT INTO finding_events (id, finding_id, round_id, actor, type, reason, at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			uuid.Must(uuid.NewV7()), to, roundID, e.Actor, e.Type, e.Reason, e.At); err != nil {
			return err
		}
	}
	return nil
}

// postEarly makes a finished early review the round of a pull request
// head (issue #40). The round moves to the review of the pull request with
// the real head commit. Each finding that the early review copied from the
// pull request updates that finding, unless a person changed its status;
// each other finding moves to the pull request, with a new number only when
// its number is taken. The outcome then lists every open finding without a
// comment as new, so Publish comments on it, and every finding fixed before
// the pull request as fixed.
func postEarly(ctx context.Context, tx pgx.Tx, earlyID, pullReview uuid.UUID, head string) (uuid.UUID, error) {
	var roundID, earlyReview uuid.UUID
	var counter *uuid.UUID
	var claimCheck *int64
	var claimHead *string
	var outcomeRaw []byte
	var postedReview *uuid.UUID
	var postedHead *string
	var created time.Time
	if err := tx.QueryRow(ctx, `SELECT e.round_id, e.review_id, e.pull_review_id, e.claim_check_id, e.claim_head_sha, ro.ledger_outcome, e.posted_review_id, e.posted_head_sha, e.created_at
		FROM early_reviews e JOIN rounds ro ON ro.id = e.round_id WHERE e.id = $1 FOR UPDATE OF e`, earlyID).
		Scan(&roundID, &earlyReview, &counter, &claimCheck, &claimHead, &outcomeRaw, &postedReview, &postedHead, &created); err != nil {
		return roundID, err
	}
	// A second transaction that matched the same early review waits for the
	// row lock above and then sees the post of the first one.
	if postedReview != nil {
		if *postedReview == pullReview && postedHead != nil && *postedHead == head {
			return roundID, nil
		}
		return roundID, errEarlyPosted
	}
	// An early review that took its numbers from the counter of this pull
	// request keeps them. Each other one numbered its own findings, and they
	// get their final numbers from the counter now.
	own := counter == nil || *counter != pullReview
	if _, err := tx.Exec(ctx, `SELECT 1 FROM reviews WHERE id = $1 FOR UPDATE`, pullReview); err != nil {
		return roundID, err
	}
	mine, err := ledgerRows(ctx, tx, earlyReview)
	if err != nil {
		return roundID, err
	}
	theirs, err := ledgerRows(ctx, tx, pullReview)
	if err != nil {
		return roundID, err
	}
	pullByID := map[uuid.UUID]ledgerRow{}
	taken := map[int]bool{}
	top := 0
	for _, f := range theirs {
		pullByID[f.ID] = f
		taken[f.Seq] = true
		top = max(top, f.Seq)
	}
	var reserved int
	if err := tx.QueryRow(ctx, `SELECT seq_reserved FROM reviews WHERE id = $1`, pullReview).Scan(&reserved); err != nil {
		return roundID, err
	}
	top = max(top, reserved)
	// origin follows the copies back to a finding of the pull request.
	origin := func(id *uuid.UUID) (*uuid.UUID, error) {
		for i := 0; id != nil && i < 100; i++ {
			if _, ok := pullByID[*id]; ok {
				return id, nil
			}
			var next *uuid.UUID
			if err := tx.QueryRow(ctx, `SELECT source_id FROM findings WHERE id = $1`, *id).Scan(&next); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil, nil
				}
				return nil, err
			}
			id = next
		}
		return nil, nil
	}
	var out findings.Outcome
	if len(outcomeRaw) > 0 {
		_ = json.Unmarshal(outcomeRaw, &out)
	}
	ids := map[uuid.UUID]uuid.UUID{}
	var newOpen, fixed []uuid.UUID
	for _, f := range mine {
		src, err := origin(f.Source)
		if err != nil {
			return roundID, err
		}
		if src != nil {
			p := pullByID[*src]
			ids[f.ID] = p.ID
			// A person wins, and so does a round of the pull request after
			// the early review started. A copy that no early round touched
			// has nothing new.
			var touched, newer bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM rounds WHERE id = (SELECT last_round_id FROM findings WHERE id = $1) AND trigger = 'early'),
				EXISTS (SELECT 1 FROM findings pf JOIN rounds r ON r.id = pf.last_round_id WHERE pf.id = $2 AND r.trigger <> 'early' AND r.created_at > $3)`,
				f.ID, p.ID, created).Scan(&touched, &newer); err != nil {
				return roundID, err
			}
			if humanStatus(p.Status) || !touched || newer {
				if f.Status == findings.StatusOpen && p.Status == findings.StatusOpen && p.Comment == nil {
					newOpen = append(newOpen, p.ID)
				}
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE findings p SET status = f.status, severity = f.severity, blocking = f.blocking, evidence = f.evidence, challenge = f.challenge,
				path = f.path, start_line = f.start_line, end_line = f.end_line, pre_existing = f.pre_existing, answer = f.answer, commit_sha = $3, last_round_id = $4, updated_at = now()
				FROM findings f WHERE p.id = $1 AND f.id = $2`, p.ID, f.ID, head, roundID); err != nil {
				return roundID, err
			}
			if err := carryEvents(ctx, tx, f.ID, p.ID, roundID); err != nil {
				return roundID, err
			}
			if _, err := tx.Exec(ctx, `UPDATE finding_events SET finding_id = $2 WHERE finding_id = $1 AND round_id = $3`, f.ID, p.ID, roundID); err != nil {
				return roundID, err
			}
			switch {
			case p.Status == findings.StatusOpen && f.Status == findings.StatusFixed:
				fixed = append(fixed, p.ID)
			case f.Status == findings.StatusOpen && p.Comment == nil:
				newOpen = append(newOpen, p.ID)
			}
			continue
		}
		seq := f.Seq
		if own || taken[seq] {
			top++
			seq = top
		}
		taken[seq] = true
		top = max(top, seq)
		if err := carryEvents(ctx, tx, f.ID, f.ID, roundID); err != nil {
			return roundID, err
		}
		if _, err := tx.Exec(ctx, `UPDATE findings SET review_id = $2, seq = $3, commit_sha = $4, source_id = NULL, updated_at = now() WHERE id = $1`,
			f.ID, pullReview, seq, head); err != nil {
			return roundID, err
		}
		ids[f.ID] = f.ID
		switch f.Status {
		case findings.StatusOpen:
			newOpen = append(newOpen, f.ID)
		case findings.StatusFixed:
			fixed = append(fixed, f.ID)
		}
	}
	// A moved finding that repeats a fixed one points at the finding of the
	// pull request now.
	for from, to := range ids {
		if from != to {
			if _, err := tx.Exec(ctx, `UPDATE findings SET previous_id = $2 WHERE previous_id = $1`, from, to); err != nil {
				return roundID, err
			}
			if _, err := tx.Exec(ctx, `UPDATE steering_signals SET finding_id = $2 WHERE finding_id = $1`, from, to); err != nil {
				return roundID, err
			}
		}
	}
	remap := func(list []uuid.UUID) []uuid.UUID {
		var r []uuid.UUID
		for _, id := range list {
			if to, ok := ids[id]; ok {
				r = append(r, to)
			}
		}
		return r
	}
	reopened := []findings.Reopened{}
	for _, x := range out.Reopened {
		if to, ok := ids[x.FindingID]; ok {
			reopened = append(reopened, findings.Reopened{FindingID: to, Evidence: x.Evidence})
		}
	}
	out = findings.Outcome{New: newOpen, Fixed: fixed, Reopened: reopened, Withdrawn: remap(out.Withdrawn), Suppressed: remap(out.Suppressed),
		Unchecked: remap(out.Unchecked)}
	ledger, err := findings.List(ctx, tx, pullReview)
	if err != nil {
		return roundID, err
	}
	var open []findings.Finding
	for _, f := range ledger {
		if f.Status == findings.StatusOpen {
			open = append(open, f)
		}
	}
	out.Verdict = findings.Verdict(open)
	raw, _ := json.Marshal(out)
	var check *int64
	if claimHead != nil && *claimHead == head {
		check = claimCheck
	}
	// The round joins the pull request now: it orders after the rounds of
	// the pull request, for the commits since the last round and the ledger
	// as the round left it.
	if _, err := tx.Exec(ctx, `UPDATE rounds SET review_id = $2, head_sha = $3, verdict = $4, ledger_outcome = $5, check_run_id = coalesce($6, check_run_id), created_at = now() WHERE id = $1`,
		roundID, pullReview, head, out.Verdict, raw, check); err != nil {
		return roundID, err
	}
	if _, err := tx.Exec(ctx, `UPDATE reviews SET seq_reserved = greatest(seq_reserved, $2) WHERE id = $1`, pullReview, top); err != nil {
		return roundID, err
	}
	if _, err := tx.Exec(ctx, `UPDATE early_reviews SET posted_review_id = $2, posted_head_sha = $3, posted_at = now(), claim_review_id = NULL WHERE id = $1`,
		earlyID, pullReview, head); err != nil {
		return roundID, err
	}
	var full string
	var number int
	if err := tx.QueryRow(ctx, `SELECT rp.full_name, rv.pr_number FROM reviews rv JOIN repositories rp ON rp.id = rv.repository_id WHERE rv.id = $1`, pullReview).
		Scan(&full, &number); err != nil {
		return roundID, err
	}
	return roundID, audit.Write(ctx, tx, audit.System, "early_review.post", fmt.Sprintf("%s#%d %s", full, number, head), map[string]any{"id": earlyID.String()})
}
