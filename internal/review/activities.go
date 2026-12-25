package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/temporal"

	"github.com/alternayte/sayso/internal/feeds"
	"github.com/alternayte/sayso/internal/findings"
	"github.com/alternayte/sayso/internal/github"
	"github.com/alternayte/sayso/internal/guidance"
	"github.com/alternayte/sayso/internal/publish"
	"github.com/alternayte/sayso/internal/repos"
	"github.com/alternayte/sayso/internal/review/signals"
	"github.com/alternayte/sayso/internal/runner"
	"github.com/alternayte/sayso/internal/settings"
	"github.com/alternayte/sayso/internal/skills"
	"github.com/alternayte/sayso/internal/storage"
)

// SkipLabel stops new rounds on a pull request (§7.1).
const SkipLabel = "sayso:skip"

// Activities are the short activities of the reviews task queue.
type Activities struct {
	Pool       *pgxpool.Pool
	Settings   *settings.Store
	GitHub     func(ctx context.Context, inst int64, fullName string) (publish.Session, error)
	Publisher  *publish.Publisher
	Skills     *skills.Resolver
	Extensions *skills.Extensions
	Feeds      *feeds.Service
	Reporter   *skills.Reporter
	Stores     *storage.Registry
	Guidance   *guidance.Store
	// AppLogin is the login of the App bot, for REQ-LIFE-011.
	AppLogin func(ctx context.Context) string
}

func (a *Activities) intSetting(ctx context.Context, key string, def int) int {
	v := def
	if err := a.Settings.Decode(ctx, key, &v); err != nil || v <= 0 {
		return def
	}
	return v
}

// EnsureReview creates the review row of a pull request on the first signal.
func (a *Activities) EnsureReview(ctx context.Context, s signals.Start) (uuid.UUID, error) {
	id := uuid.Must(uuid.NewV7())
	err := a.Pool.QueryRow(ctx, `INSERT INTO reviews (id, repository_id, pr_number, workflow_id) VALUES ($1, $2, $3, $4)
		ON CONFLICT (repository_id, pr_number) DO UPDATE SET workflow_id = EXCLUDED.workflow_id RETURNING id`,
		id, s.RepositoryID, s.Number, signals.WorkflowID(s.RepoGitHubID, s.Number)).Scan(&id)
	return id, err
}

// Decision tells the workflow whether a head gets a round.
type Decision struct {
	RoundID *uuid.UUID `json:"round_id,omitempty"`
	Reason  string     `json:"reason,omitempty"`
	Paused  bool       `json:"paused,omitempty"`
	// BlockedBy names the rule in the service API.
	BlockedBy string `json:"blocked_by,omitempty"`
	// Posted: RoundID is a finished early review that Decide made the
	// round of this head. It needs Publish only (issue #40).
	Posted bool `json:"posted,omitempty"`
	// Claimed: a running early review of the same content is the round of
	// this head. It replaces the round of an older head.
	Claimed bool `json:"claimed,omitempty"`
}

// DecideInput holds the IDs of a round candidate.
type DecideInput struct {
	ReviewID uuid.UUID `json:"review_id"`
	Trigger  string    `json:"trigger"`
	// Paused is the pause state of the workflow (command pause).
	Paused bool `json:"paused"`
	// StartsAt is the end of the debounce, and Debounce its length in
	// seconds. A round without a debounce has neither.
	StartsAt *time.Time `json:"starts_at,omitempty"`
	Debounce int        `json:"debounce,omitempty"`
}

// Decide checks the rules of §7.1 and §7.3 and, when a round may start,
// creates it queued. It reads the pull request from GitHub, so the rules
// see the current draft state and labels.
func (a *Activities) Decide(ctx context.Context, in DecideInput) (Decision, error) {
	var repoID uuid.UUID
	var full, mode string
	var inst int64
	var number int
	err := a.Pool.QueryRow(ctx, `SELECT rp.id, rp.full_name, rp.mode, rp.installation_id, rv.pr_number FROM reviews rv JOIN repositories rp ON rp.id = rv.repository_id
		WHERE rv.id = $1`, in.ReviewID).Scan(&repoID, &full, &mode, &inst, &number)
	if err != nil {
		return Decision{}, err
	}
	if mode == "off" {
		return Decision{Reason: "repository mode is off"}, nil
	}
	gh, err := a.GitHub(ctx, inst, full)
	if err != nil {
		return Decision{}, err
	}
	pr, err := gh.Client.GetPull(ctx, gh.Token, gh.Inst, full, number)
	if err != nil {
		return Decision{}, err
	}
	// The pull request as GitHub has it now wins over the signal.
	head := pr.Head.SHA
	if _, err := a.Pool.Exec(ctx, `UPDATE reviews SET head_sha = $2, pr_node_id = $3, author_login = $4, title = $5, head_ref = $6 WHERE id = $1`,
		in.ReviewID, head, pr.NodeID, pr.User.Login, pr.Title, pr.Head.Ref); err != nil {
		return Decision{}, err
	}
	explicit := in.Trigger == signals.TriggerCommand || in.Trigger == signals.TriggerCheckRerequest
	// A draft gets no round, but it gets the result of an early review of
	// the same content (issue #40).
	// Each other rule wins over the draft rule: a draft with the skip label
	// or a paused review gets nothing.
	undrafted := pr
	undrafted.Draft = false
	if d := a.blocked(ctx, undrafted, in.Paused, explicit); d.Reason != "" {
		return d, a.noteBlocked(ctx, in.ReviewID, head, d)
	}
	blocked := a.blocked(ctx, pr, in.Paused, explicit)
	draft := pr.Draft
	// The base of a round is the merge base: the base branch can move after
	// the branch point, and its newer commits are not part of the change.
	base, err := gh.Client.MergeBase(ctx, gh.Token, gh.Inst, full, pr.Base.SHA, head)
	if err != nil {
		return Decision{}, err
	}
	if _, err := a.Pool.Exec(ctx, `UPDATE reviews SET base_sha = $2 WHERE id = $1`, in.ReviewID, base); err != nil {
		return Decision{}, err
	}
	if err := a.dropClaims(ctx, gh, full, mode, in.ReviewID, head); err != nil {
		return Decision{}, err
	}
	if !explicit {
		m, err := a.matchEarly(ctx, gh, full, repoID, in.ReviewID, base, head)
		if err != nil {
			return Decision{}, err
		}
		switch {
		case m == nil:
		case m.Posted:
			return Decision{RoundID: &m.RoundID, Posted: true}, nil
		case m.Status == "done":
			var id uuid.UUID
			err := pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
				var err error
				id, err = postEarly(ctx, tx, m.ID, in.ReviewID, head)
				return err
			})
			if err != nil && !errors.Is(err, errEarlyPosted) {
				return Decision{}, err
			}
			if err == nil {
				return Decision{RoundID: &id, Posted: true}, nil
			}
		default:
			claimed, err := a.claimEarly(ctx, gh, full, mode, m, in.ReviewID, head)
			if err != nil {
				return Decision{}, err
			}
			if claimed {
				return Decision{Reason: "an early review of this content runs", Claimed: true}, nil
			}
		}
	}
	if draft {
		return blocked, a.noteBlocked(ctx, in.ReviewID, head, blocked)
	}
	if !explicit {
		var n int
		if err := a.Pool.QueryRow(ctx, `SELECT count(*) FROM rounds WHERE review_id = $1 AND head_sha = $2 AND base_sha = $3 AND status IN ('queued', 'running', 'publishing', 'done')`,
			in.ReviewID, head, base).Scan(&n); err != nil {
			return Decision{}, err
		}
		if n > 0 {
			return Decision{Reason: "this head and base have a round"}, nil
		}
	}
	if spent, err := a.MonthlyBudgetSpent(ctx); err != nil {
		return Decision{}, err
	} else if spent {
		d := Decision{Reason: budgetReason, BlockedBy: "budget"}
		return d, a.noteBlocked(ctx, in.ReviewID, head, d)
	}
	waits := ""
	if in.StartsAt != nil {
		waits = fmt.Sprintf("Review starts at %s UTC, after the %d s debounce", in.StartsAt.UTC().Format("15:04"), in.Debounce)
	}
	id := uuid.Must(uuid.NewV7())
	trigger := in.Trigger
	// The check run of an early review that this head waited for, and that
	// did not finish, becomes the check run of the new round.
	var check *int64
	err = a.Pool.QueryRow(ctx, `WITH c AS (SELECT id, claim_check_id FROM early_reviews WHERE repository_id = $1 AND claim_head_sha = $2
			AND claim_check_id IS NOT NULL AND claim_review_id IS NULL AND posted_at IS NULL LIMIT 1 FOR UPDATE)
		UPDATE early_reviews e SET claim_check_id = NULL FROM c WHERE e.id = c.id RETURNING c.claim_check_id`,
		repoID, head).Scan(&check)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Decision{}, err
	}
	if _, err := a.Pool.Exec(ctx, `INSERT INTO rounds (id, review_id, head_sha, base_sha, trigger, starts_at, waits_for, check_run_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		id, in.ReviewID, head, base, trigger, in.StartsAt, waits, check); err != nil {
		return Decision{}, err
	}
	return Decision{RoundID: &id}, nil
}

const (
	draftReason  = "the pull request is a draft"
	budgetReason = "the monthly budget is spent"
)

// noteBlocked stores the rule that stopped the round of a head, so the
// service API can say why the head has none.
func (a *Activities) noteBlocked(ctx context.Context, reviewID uuid.UUID, head string, d Decision) error {
	_, err := a.Pool.Exec(ctx, `UPDATE reviews SET blocked_by = $2, blocked_reason = $3, blocked_head = $4 WHERE id = $1`, reviewID, d.BlockedBy, d.Reason, head)
	return err
}

// blocked applies the rules that stop a round on a pull request as GitHub
// has it now. The reason is empty when nothing blocks.
func (a *Activities) blocked(ctx context.Context, pr github.PullRequest, paused, explicit bool) Decision {
	switch {
	case pr.State != "open":
		return Decision{Reason: "the pull request is closed"}
	case a.AppLogin != nil && strings.EqualFold(pr.User.Login, a.AppLogin(ctx)):
		return Decision{Reason: "Sayso opened this pull request"}
	case pr.Draft:
		return Decision{Reason: draftReason, Paused: true, BlockedBy: "draft"}
	case slices.ContainsFunc(pr.Labels, func(l struct {
		Name string `json:"name"`
	}) bool {
		return l.Name == SkipLabel
	}):
		return Decision{Reason: "the pull request has the " + SkipLabel + " label", Paused: true, BlockedBy: "skip_label"}
	case paused && !explicit:
		return Decision{Reason: "the review is paused", Paused: true, BlockedBy: "paused"}
	}
	return Decision{}
}

// waitsForWork is the wait text of a round behind a reply or fix run.
func (a *Activities) waitsForWork(ctx context.Context, workID uuid.UUID) (string, error) {
	w, err := a.Publisher.Work(ctx, workID)
	if err != nil {
		return "", err
	}
	name := w.Name()
	if strings.HasPrefix(name, "fix run for ") {
		name = "fix run of " + strings.TrimPrefix(name, "fix run for ")
	}
	return "Waits for the " + name + " to finish", nil
}

// GateInput names a queued round at the end of its wait.
type GateInput struct {
	RoundID uuid.UUID `json:"round_id"`
	Paused  bool      `json:"paused"`
}

// StartGate checks the rules of Decide again when a queued round is about
// to start: the pull request can change during the debounce. A blocked
// round ends as skipped, with its check run.
func (a *Activities) StartGate(ctx context.Context, in GateInput) (Decision, error) {
	var full, trigger string
	var inst int64
	var number int
	err := a.Pool.QueryRow(ctx, `SELECT rp.full_name, rp.installation_id, rv.pr_number, ro.trigger FROM rounds ro JOIN reviews rv ON rv.id = ro.review_id
		JOIN repositories rp ON rp.id = rv.repository_id WHERE ro.id = $1`, in.RoundID).Scan(&full, &inst, &number, &trigger)
	if err != nil {
		return Decision{}, err
	}
	gh, err := a.GitHub(ctx, inst, full)
	if err != nil {
		return Decision{}, err
	}
	pr, err := gh.Client.GetPull(ctx, gh.Token, gh.Inst, full, number)
	if err != nil {
		return Decision{}, err
	}
	d := a.blocked(ctx, pr, in.Paused, trigger == signals.TriggerCommand || trigger == signals.TriggerCheckRerequest)
	if d.Reason == "" {
		if spent, err := a.MonthlyBudgetSpent(ctx); err != nil {
			return Decision{}, err
		} else if spent {
			d.Reason, d.BlockedBy = budgetReason, "budget"
		}
	}
	if d.Reason == "" {
		d.RoundID = &in.RoundID
		return d, nil
	}
	var reviewID uuid.UUID
	var head string
	if err := a.Pool.QueryRow(ctx, `SELECT review_id, head_sha FROM rounds WHERE id = $1`, in.RoundID).Scan(&reviewID, &head); err != nil {
		return Decision{}, err
	}
	if err := a.noteBlocked(ctx, reviewID, head, d); err != nil {
		return Decision{}, err
	}
	return d, a.FinishRound(ctx, Finish{RoundID: in.RoundID, Status: "skipped", Reason: d.Reason})
}

// WaitInput names a queued round and the reply or fix run it waits for.
type WaitInput struct {
	RoundID uuid.UUID  `json:"round_id"`
	WorkID  *uuid.UUID `json:"work_id,omitempty"`
}

// MarkWaiting shows a queued round on GitHub. With a work ID the round
// waits for that reply or fix run.
func (a *Activities) MarkWaiting(ctx context.Context, in WaitInput) error {
	if in.WorkID != nil {
		waits, err := a.waitsForWork(ctx, *in.WorkID)
		if err != nil {
			return err
		}
		if _, err := a.Pool.Exec(ctx, `UPDATE rounds SET waits_for = $2 WHERE id = $1 AND status = 'queued'`, in.RoundID, waits); err != nil {
			return err
		}
	}
	return a.Publisher.MarkWaiting(ctx, in.RoundID)
}

// Supersede ends a queued round that a newer round replaces.
func (a *Activities) Supersede(ctx context.Context, old, newer uuid.UUID) error {
	var head string
	if err := a.Pool.QueryRow(ctx, `SELECT head_sha FROM rounds WHERE id = $1`, newer).Scan(&head); err != nil {
		return err
	}
	return a.FinishRound(ctx, Finish{RoundID: old, Status: "cancelled", Reason: "Superseded by " + publish.Sha7(head)})
}

// MarkQueued shows a round that waits for an agent run slot (§7.3).
func (a *Activities) MarkQueued(ctx context.Context, roundID uuid.UUID) error {
	if _, err := a.Pool.Exec(ctx, `UPDATE rounds SET waits_for = $2 WHERE id = $1 AND status = 'queued'`, roundID, slotWait(0)); err != nil {
		return err
	}
	return a.Publisher.MarkWaiting(ctx, roundID)
}

// slotWait is the wait text of a round in the admission queue.
func slotWait(ahead int) string {
	if ahead <= 0 {
		return "Waits for a free agent slot"
	}
	return fmt.Sprintf("Waits for a free agent slot, %d ahead", ahead)
}

// MonthlyBudgetSpent compares the model cost of this month with the
// monthly budget setting (§7.3). Zero means no budget.
func (a *Activities) MonthlyBudgetSpent(ctx context.Context) (bool, error) {
	spent, budget, err := MonthlySpend(ctx, a.Pool, a.Settings)
	return budget > 0 && spent >= budget, err
}

// SetReviewState sets open, paused, closed or merged.
func (a *Activities) SetReviewState(ctx context.Context, reviewID uuid.UUID, state string) error {
	_, err := a.Pool.Exec(ctx, `UPDATE reviews SET state = $2, closed_at = CASE WHEN $2 IN ('closed', 'merged') THEN now() END WHERE id = $1`, reviewID, state)
	return err
}

// Config is what ResolveConfig stores in rounds.config_snapshot.
type Config struct {
	Effective repos.Effective   `json:"effective"`
	Overlay   runner.Overlay    `json:"overlay"`
	Profiles  map[string]string `json:"profiles"`
	Image     string            `json:"image,omitempty"`
	BudgetUSD float64           `json:"budget_usd"`
	Models    []runner.Model    `json:"models"`
	Spec      runner.Spec       `json:"spec"`
}

// NoModelTarget is the failure reason of a round with a stage whose profile
// has no target.
func NoModelTarget(stage, profile string) string {
	return fmt.Sprintf("no_model_target: stage %s, profile %s", stage, profile)
}

// ResolveConfig reads the settings, the repository and .sayso.yml of the
// base commit, resolves the skill, profiles, MCP servers, extensions,
// feeds and image, and stores the snapshot (§7.2 step 1).
func (a *Activities) ResolveConfig(ctx context.Context, roundID uuid.UUID) error {
	var reviewID uuid.UUID
	var head, base string
	var number int
	var repo repos.Repository
	var fullName string
	err := a.Pool.QueryRow(ctx, `SELECT ro.review_id, ro.head_sha, ro.base_sha, rv.pr_number, rp.full_name FROM rounds ro JOIN reviews rv ON rv.id = ro.review_id
		JOIN repositories rp ON rp.id = rv.repository_id WHERE ro.id = $1`, roundID).Scan(&reviewID, &head, &base, &number, &fullName)
	if err != nil {
		return err
	}
	if repo, err = repos.New(a.Pool).ByFullName(ctx, fullName); err != nil {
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
	pr, err := gh.Client.GetPull(ctx, gh.Token, gh.Inst, repo.FullName, number)
	if err != nil {
		return err
	}
	files, err := gh.Client.PullFiles(ctx, gh.Token, gh.Inst, repo.FullName, number)
	if err != nil {
		return err
	}
	changed := make([]string, 0, len(files))
	adds, dels := 0, 0
	for _, f := range files {
		changed = append(changed, f.Filename)
		for _, l := range strings.Split(f.Patch, "\n") {
			switch {
			case strings.HasPrefix(l, "+"):
				adds++
			case strings.HasPrefix(l, "-"):
				dels++
			}
		}
	}
	labels := []string{}
	for _, l := range pr.Labels {
		labels = append(labels, l.Name)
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
	// The ledger carries the last replies in each finding thread (§8.7).
	var comments []github.PullComment
	for _, f := range ledger {
		if f.Status == findings.StatusOpen && f.CommentID != nil {
			if comments, err = gh.Client.PullComments(ctx, gh.Token, gh.Inst, repo.FullName, number); err != nil {
				return err
			}
			break
		}
	}
	sayso := a.appLogin(ctx)
	entries := []runner.LedgerEntry{}
	for _, f := range ledger {
		if f.Status != findings.StatusOpen {
			continue
		}
		e := runner.LedgerEntry{ID: f.Label(), Severity: f.Severity, Category: f.Category, Title: f.Title, Path: f.Path,
			StartLine: f.StartLine, EndLine: f.EndLine, Status: f.Status}
		if f.CommentID != nil {
			var thread []runner.Comment
			for _, c := range comments {
				if c.ID == *f.CommentID || c.InReplyTo == *f.CommentID {
					thread = append(thread, runner.Comment{Author: c.User.Login, Body: c.Body})
				}
			}
			setReplies(&e, thread, sayso)
		}
		entries = append(entries, e)
	}
	// The plan stage focuses on the commits after the last completed round.
	var previous string
	if err := a.Pool.QueryRow(ctx, `SELECT head_sha FROM rounds WHERE review_id = $1 AND id <> $2 AND status = 'done' AND head_sha <> $3
		ORDER BY coalesce(finished_at, created_at) DESC LIMIT 1`, reviewID, roundID, head).Scan(&previous); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	pull := runner.SpecPullRequest{Number: number, Title: pr.Title, Body: pr.Body, Labels: labels, Author: pr.User.Login, DiffStat: fmt.Sprintf("%d files, +%d -%d", len(files), adds, dels), ChangedFiles: changed}
	return a.storeConfig(ctx, roundConfig{RoundID: roundID, Repo: repo, Effective: eff, Skill: skill, Skael: skael, Base: base, Head: head, Previous: previous,
		PullRequest: pull, Ledger: entries})
}

// roundConfig is what storeConfig needs to build the spec of a round.
type roundConfig struct {
	RoundID              uuid.UUID
	Repo                 repos.Repository
	Effective            repos.Effective
	Skill                runner.Skill
	Skael                *runner.Skael
	Base, Head, Previous string
	PullRequest          runner.SpecPullRequest
	Ledger               []runner.LedgerEntry
	Early                *runner.SpecEarlyReview
}

// storeConfig resolves the models, extensions, feeds, prompts and limits
// of a round and stores its config snapshot with the spec.
func (a *Activities) storeConfig(ctx context.Context, rc roundConfig) error {
	eff, repo, roundID, base := rc.Effective, rc.Repo, rc.RoundID, rc.Base
	promptGlobal, err := a.Guidance.Layer(ctx, nil)
	if err != nil {
		return err
	}
	promptRepo, err := a.Guidance.Layer(ctx, &repo.ID)
	if err != nil {
		return err
	}
	profiles := map[string]string{"review": eff.Profiles["review"], "challenge": eff.Profiles["challenge"]}
	var models []runner.Model
	budget := 0.0
	for _, stage := range []string{"review", "challenge"} {
		var targets []byte
		var b float64
		if err := a.Pool.QueryRow(ctx, `SELECT targets, round_budget_usd FROM profiles WHERE name = $1`, profiles[stage]).Scan(&targets, &b); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("profile %q of stage %s does not exist", profiles[stage], stage)
			}
			return err
		}
		if stage == "review" {
			budget = b
		}
		var ts []struct {
			Provider       string   `json:"provider"`
			Model          string   `json:"model"`
			Temperature    *float64 `json:"temperature"`
			MaxTokens      int      `json:"max_tokens"`
			Reasoning      string   `json:"reasoning"`
			ContextWindow  int      `json:"context_window"`
			PriceIn        float64  `json:"price_in"`
			PriceOut       float64  `json:"price_out"`
			PriceCacheRead float64  `json:"price_cache_read"`
		}
		_ = json.Unmarshal(targets, &ts)
		// A stage without a target would fail only when it starts, after the
		// work of the stages before it.
		if len(ts) == 0 {
			return temporal.NewNonRetryableApplicationError(NoModelTarget(stage, profiles[stage]), "no_model_target", nil)
		}
		for _, t := range ts {
			models = append(models, runner.Model{Profile: profiles[stage], Provider: t.Provider, Model: t.Model, MaxTokens: t.MaxTokens, ContextWindow: t.ContextWindow,
				Reasoning: t.Reasoning, Temperature: t.Temperature, PriceIn: t.PriceIn, PriceOut: t.PriceOut, PriceCacheRead: t.PriceCacheRead})
		}
	}

	ext, err := a.Extensions.Spec(ctx, eff.Extensions)
	if err != nil {
		return err
	}
	sf, err := a.Feeds.SpecFeeds(ctx, repo.FullName, eff.Feeds)
	if err != nil {
		return err
	}
	if sf == nil {
		sf = []runner.SpecFeed{}
	}
	mcp := []runner.SpecMCP{}
	for _, m := range eff.MCP {
		mcp = append(mcp, runner.SpecMCP{Name: m})
	}
	overlay := runner.Overlay{Instructions: eff.Instructions, Ignore: eff.Ignore, Nits: eff.Nits, Block: eff.Block, Toolchain: eff.Toolchain, Restore: eff.Restore,
		Setup: eff.Setup, MaxInlineComments: eff.MaxInlineComments}
	if overlay.Toolchain == "" {
		overlay.Toolchain = "auto"
	}
	if overlay.Restore == "" {
		overlay.Restore = "auto"
	}
	image := ""
	if eff.Image != "" {
		_ = a.Pool.QueryRow(ctx, `SELECT image FROM agent_images WHERE name = $1`, eff.Image).Scan(&image)
	} else {
		_ = a.Pool.QueryRow(ctx, `SELECT image FROM agent_images WHERE is_default`).Scan(&image)
	}
	timeout := a.intSetting(ctx, settings.RoundTimeoutMinutes, 30)
	spec := runner.Spec{
		Kind:            "round",
		Stages:          []string{runner.StagePlan, runner.StageProbe, runner.StageSweep, runner.StageLedger, runner.StageChallenge},
		Repository:      runner.SpecRepository{FullName: repo.FullName, DefaultBranch: repo.DefaultBranch},
		BaseSHA:         base,
		HeadSHA:         rc.Head,
		PreviousHeadSHA: rc.Previous,
		PullRequest:     rc.PullRequest,
		Ledger:          rc.Ledger,
		Overlay:         overlay,
		Skill:           rc.Skill,
		Skael:           rc.Skael,
		Profiles:        profiles,
		MCP:             mcp,
		Extensions:      ext,
		Feeds:           sf,
		Limits: runner.Limits{MaxFindings: a.intSetting(ctx, settings.MaxFindingsPerRound, 25), MaxToolCallsPerStage: a.intSetting(ctx, settings.MaxToolCallsPerStage, 200),
			TimeoutSeconds: timeout * 60, SetupTimeoutSeconds: a.intSetting(ctx, settings.SetupTimeoutMinutes, 10) * 60, ChallengeMinSeverity: eff.ChallengeMin,
			MaxParallelSessions: a.intSetting(ctx, settings.MaxParallelSessions, 4)},
		Prompts:     runner.Prompts{Global: promptGlobal, Repository: promptRepo, File: runner.PromptLayer{Version: base, Text: eff.Instructions}},
		Execution:   eff.Execution,
		EarlyReview: rc.Early,
	}
	// Extension secrets stay out of the stored snapshot; RunAgent reads them again.
	stored := spec
	stored.Extensions = []runner.SpecExtension{}
	for _, e := range ext {
		stored.Extensions = append(stored.Extensions, runner.SpecExtension{Name: e.Name, Package: e.Package})
	}
	stored.Feeds = []runner.SpecFeed{}
	for _, f := range sf {
		f.Credential = ""
		stored.Feeds = append(stored.Feeds, f)
	}
	cfg := Config{Effective: eff, Overlay: overlay, Profiles: profiles, Image: image, BudgetUSD: budget, Models: models, Spec: stored}
	raw, _ := json.Marshal(cfg)
	_, err = a.Pool.Exec(ctx, `UPDATE rounds SET config_snapshot = $2 WHERE id = $1`, roundID, raw)
	return err
}

// repoConfig reads .sayso.yml at ref and resolves the effective config
// and the review skill (§8.3, §8.4).
func (a *Activities) repoConfig(ctx context.Context, gh publish.Session, repo repos.Repository, ref string) (repos.Effective, runner.Skill, *runner.Skael, error) {
	read := a.reader(gh, repo.FullName)
	var ov repos.Overlay
	var warnings []string
	if b, found, err := read(ctx, ".sayso.yml", ref); err != nil {
		return repos.Effective{}, runner.Skill{}, nil, err
	} else if found {
		if ov, warnings, err = repos.ParseOverlay(b); err != nil {
			warnings = append(warnings, ".sayso.yml: "+err.Error())
		}
	}
	var allowed []string
	_ = a.Settings.Decode(ctx, settings.AllowedProfiles, &allowed)
	enabled, err := a.Extensions.Enabled(ctx, repo.FullName)
	if err != nil {
		return repos.Effective{}, runner.Skill{}, nil, err
	}
	var images []string
	rows, err := a.Pool.Query(ctx, `SELECT name FROM agent_images ORDER BY name`)
	if err != nil {
		return repos.Effective{}, runner.Skill{}, nil, err
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return repos.Effective{}, runner.Skill{}, nil, err
		}
		images = append(images, n)
	}
	rows.Close()
	eff := repos.Resolve(repo, ov, warnings, repos.Limits{AllowedProfiles: allowed, MaxInlineComments: a.intSetting(ctx, settings.MaxInlineComments, 10),
		MaxFixBatch: a.intSetting(ctx, settings.MaxFixBatch, 10),
		Extensions:  enabled, Images: images})
	skillPath := eff.Skill
	if skillPath == "" {
		skillPath = repos.DefaultSkillPath
	}
	skill, skael, err := a.Skills.Resolve(ctx, read, skillPath, ref, repo.SkaelSet)
	return eff, skill, skael, err
}

func (a *Activities) reader(gh publish.Session, fullName string) skills.FileReader {
	return func(ctx context.Context, path, ref string) ([]byte, bool, error) {
		b, err := gh.Client.FileAt(ctx, gh.Token, gh.Inst, fullName, path, ref)
		if errors.Is(err, github.ErrNotFound) {
			return nil, false, nil
		}
		return b, err == nil, err
	}
}

// EffectiveBody is the effective config of a repository at the head of
// its default branch, with the source of each value (§16.3).
type EffectiveBody struct {
	Repository  string          `json:"repository"`
	Mode        string          `json:"mode"`
	Ref         string          `json:"ref"`
	Effective   repos.Effective `json:"effective"`
	SkillSource string          `json:"skill_source" enum:"repository,skael,builtin"`
	SkillName   string          `json:"skill_name"`
}

// EffectiveConfig resolves the config that a round on the default branch uses.
func (a *Activities) EffectiveConfig(ctx context.Context, fullName string) (EffectiveBody, error) {
	repo, err := repos.New(a.Pool).ByFullName(ctx, fullName)
	if err != nil {
		return EffectiveBody{}, err
	}
	gh, err := a.GitHub(ctx, repo.InstallationID, repo.FullName)
	if err != nil {
		return EffectiveBody{}, err
	}
	eff, skill, skael, err := a.repoConfig(ctx, gh, repo, repo.DefaultBranch)
	if err != nil {
		return EffectiveBody{}, err
	}
	// The page reads each list; JSON null would break it.
	for _, l := range []*[]string{&eff.MCP, &eff.Extensions, &eff.Feeds, &eff.Ignore, &eff.Setup, &eff.Warnings} {
		if *l == nil {
			*l = []string{}
		}
	}
	b := EffectiveBody{Repository: repo.FullName, Mode: repo.Mode, Ref: repo.DefaultBranch, Effective: eff, SkillSource: skill.Source, SkillName: skill.Name}
	if skael != nil {
		b.SkillName = skael.SkillName + " (" + skael.Set + ")"
	}
	return b, nil
}

// PreviewInputs returns the repository parts of the prompt preview at the
// head of the default branch (REQ-CFG-011).
func (a *Activities) PreviewInputs(ctx context.Context, fullName string) (guidance.Inputs, error) {
	repo, err := repos.New(a.Pool).ByFullName(ctx, fullName)
	if err != nil {
		return guidance.Inputs{}, err
	}
	gh, err := a.GitHub(ctx, repo.InstallationID, repo.FullName)
	if err != nil {
		return guidance.Inputs{}, err
	}
	eff, skill, skael, err := a.repoConfig(ctx, gh, repo, repo.DefaultBranch)
	if err != nil {
		return guidance.Inputs{}, err
	}
	in := guidance.Inputs{Instructions: eff.Instructions, Execution: eff.Execution}
	switch skill.Source {
	case "repository":
		b, _, err := a.reader(gh, repo.FullName)(ctx, skill.Path, repo.DefaultBranch)
		if err != nil {
			return in, err
		}
		in.Skill = string(b)
	case "skael":
		// The runtime pulls a Skael skill at run time; the preview names it.
		in.Skill = fmt.Sprintf("The review skill is %s from the Skael set %s. The runtime pulls it at the start of the run.", skael.SkillName, skael.Set)
	default:
		for p, c := range skill.Files {
			if strings.HasSuffix(p, "SKILL.md") {
				in.Skill = c
			}
		}
	}
	return in, nil
}

// MarkStarted sets the round running and shows it on GitHub (§7.2 step 2).
func (a *Activities) MarkStarted(ctx context.Context, roundID uuid.UUID) error {
	if _, err := a.Pool.Exec(ctx, `UPDATE rounds SET status = 'running', waits_for = '', started_at = coalesce(started_at, now()) WHERE id = $1 AND status = 'queued'`, roundID); err != nil {
		return err
	}
	return a.Publisher.MarkStarted(ctx, roundID)
}

// Finish ends a round that did not reach Publish: failed, budget_exceeded
// or cancelled. It sets the neutral check and the status line.
type Finish struct {
	RoundID uuid.UUID `json:"round_id"`
	Status  string    `json:"status"`
	Reason  string    `json:"reason"`
}

// FinishRound records the end of a round and publishes its state. A round
// that never started and ends cancelled or skipped only settles its check:
// the summary keeps the last round that ran.
func (a *Activities) FinishRound(ctx context.Context, f Finish) error {
	// A cancel reason that the PRReview workflow stored wins; a cancel
	// without one came from the Temporal CLI.
	if _, err := a.Pool.Exec(ctx, `UPDATE rounds SET status = $2, waits_for = '', failure_reason = CASE WHEN $2 = 'cancelled' AND cancelled_by <> '' THEN cancelled_by ELSE $3 END,
		finished_at = now() WHERE id = $1 AND status NOT IN ('done', 'failed', 'cancelled', 'budget_exceeded', 'skipped')`, f.RoundID, f.Status, f.Reason); err != nil {
		return err
	}
	if _, err := a.Pool.Exec(ctx, `UPDATE agent_runs SET cancel_requested = true WHERE id = (SELECT agent_run_id FROM rounds WHERE id = $1) AND status IN ('queued', 'running')`, f.RoundID); err != nil {
		return err
	}
	var status string
	var started bool
	if err := a.Pool.QueryRow(ctx, `SELECT status, started_at IS NOT NULL FROM rounds WHERE id = $1`, f.RoundID).Scan(&status, &started); err != nil {
		return err
	}
	if !started && (status == "cancelled" || status == "skipped") {
		return a.Publisher.Settle(ctx, f.RoundID)
	}
	_, err := a.Publisher.Publish(ctx, f.RoundID)
	return err
}

// keepUnchallenged stores the findings that a failed run sent from its
// finished review stage. They show in the round preview and never enter
// the ledger.
func (a *Activities) keepUnchallenged(ctx context.Context, roundID, runID uuid.UUID) error {
	res, err := runner.ReadResult(ctx, a.Pool, a.Stores, runID)
	if errors.Is(err, runner.ErrNoResult) || (err == nil && len(res.Findings) == 0) {
		return nil
	}
	if err != nil {
		return err
	}
	raw, err := json.Marshal(res.Findings)
	if err != nil {
		return err
	}
	_, err = a.Pool.Exec(ctx, `UPDATE rounds SET unchallenged = $2 WHERE id = $1`, roundID, raw)
	return err
}

// Reconciled is the result of ReconcileLedger.
type Reconciled struct {
	// Status is failed or budget_exceeded when the agent run did not finish.
	Status string `json:"status,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// ReconcileLedger applies result.json of the round's agent run to the
// ledger (§7.2 step 4).
func (a *Activities) ReconcileLedger(ctx context.Context, roundID uuid.UUID) (Reconciled, error) {
	var runID *uuid.UUID
	var cfgRaw []byte
	var reviewID, repoID uuid.UUID
	var head string
	err := a.Pool.QueryRow(ctx, `SELECT ro.agent_run_id, ro.config_snapshot, ro.review_id, rv.repository_id, ro.head_sha FROM rounds ro JOIN reviews rv ON rv.id = ro.review_id
		WHERE ro.id = $1`, roundID).Scan(&runID, &cfgRaw, &reviewID, &repoID, &head)
	if err != nil {
		return Reconciled{}, err
	}
	if runID == nil {
		return Reconciled{Status: "failed", Reason: "the round has no agent run"}, nil
	}
	var status, exit string
	if err := a.Pool.QueryRow(ctx, `SELECT status, exit_reason FROM agent_runs WHERE id = $1`, *runID).Scan(&status, &exit); err != nil {
		return Reconciled{}, err
	}
	// The model proxy refuses a request over the round budget; the run then
	// fails, and its events show why (§7.3).
	var refused bool
	if err := a.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_events WHERE run_id = $1 AND type = 'error' AND name = 'budget_exceeded')`, *runID).Scan(&refused); err != nil {
		return Reconciled{}, err
	}
	if refused {
		status = "budget_exceeded"
	}
	switch status {
	case "budget_exceeded":
		return Reconciled{Status: "budget_exceeded", Reason: "the round budget is spent"}, nil
	case "done":
	default:
		reason := exit
		if reason == "" {
			reason = "the agent run ended with status " + status
		}
		if err := a.keepUnchallenged(ctx, roundID, *runID); err != nil {
			return Reconciled{}, err
		}
		return Reconciled{Status: "failed", Reason: reason}, nil
	}
	res, err := runner.ReadResult(ctx, a.Pool, a.Stores, *runID)
	if err != nil {
		return Reconciled{}, err
	}
	var cfg Config
	_ = json.Unmarshal(cfgRaw, &cfg)
	var threshold float64
	_ = a.Settings.Decode(ctx, settings.MatchSimilarity, &threshold)
	tx, err := a.Pool.Begin(ctx)
	if err != nil {
		return Reconciled{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// A retry after a crash must not apply the result twice.
	var applied []byte
	if err := tx.QueryRow(ctx, `SELECT ledger_outcome FROM rounds WHERE id = $1 FOR UPDATE`, roundID).Scan(&applied); err != nil {
		return Reconciled{}, err
	}
	if len(applied) > 0 {
		return Reconciled{}, nil
	}
	// Finding numbers come from one counter per pull request: an early
	// review of the pull request and its normal rounds never give the same
	// S-<n> to two findings (issue #40).
	counter, floor, err := seqCounter(ctx, tx, reviewID, roundID)
	if err != nil {
		return Reconciled{}, err
	}
	out, err := findings.Reconcile(ctx, tx, findings.Input{ReviewID: reviewID, RepositoryID: repoID, RoundID: roundID, HeadSHA: head, Result: *res,
		Block: cfg.Overlay.Block, Threshold: threshold, SeqFloor: floor})
	if err != nil {
		return Reconciled{}, err
	}
	if counter != nil {
		if _, err := tx.Exec(ctx, `UPDATE reviews SET seq_reserved = greatest(seq_reserved, $2) WHERE id = $1`, *counter, out.MaxSeq); err != nil {
			return Reconciled{}, err
		}
	}
	outRaw, _ := json.Marshal(out)
	var assessment, skillRef, promptRef []byte
	risk := (*string)(nil)
	if res.Assessment != nil {
		assessment, _ = json.Marshal(res.Assessment)
		risk = &res.Assessment.Risk
	}
	if res.SkillRef != nil {
		skillRef, _ = json.Marshal(res.SkillRef)
	}
	if res.PromptRef != nil {
		promptRef, _ = json.Marshal(res.PromptRef)
	}
	limited := res.ToolLimitStages
	if limited == nil {
		limited = []string{}
	}
	hyps := res.Hypotheses
	if hyps == nil {
		hyps = []runner.Hypothesis{}
	}
	hypRaw, _ := json.Marshal(hyps)
	if _, err := tx.Exec(ctx, `UPDATE rounds SET status = 'publishing', verdict = $2, risk = $3, assessment = $4, skill_ref = $5, prompt_ref = $6, ledger_outcome = $7,
		tool_limit_stages = $8, hypotheses = $9 WHERE id = $1`, roundID, out.Verdict, risk, assessment, skillRef, promptRef, outRaw, limited, hypRaw); err != nil {
		return Reconciled{}, err
	}
	return Reconciled{}, tx.Commit(ctx)
}

// seqCounter locks the finding counter of a round and returns the lowest
// number that its new findings must stay above. For an early review that
// started from a pull request, the counter is the one of that pull
// request, and it returns that review so the caller can move the counter.
func seqCounter(ctx context.Context, tx pgx.Tx, reviewID, roundID uuid.UUID) (*uuid.UUID, int, error) {
	var kind string
	var reserved int
	if err := tx.QueryRow(ctx, `SELECT kind, seq_reserved FROM reviews WHERE id = $1 FOR UPDATE`, reviewID).Scan(&kind, &reserved); err != nil {
		return nil, 0, err
	}
	if kind != "early" {
		return nil, reserved, nil
	}
	var pull *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT pull_review_id FROM early_reviews WHERE round_id = $1`, roundID).Scan(&pull); err != nil {
		return nil, 0, err
	}
	if pull == nil {
		return nil, 0, nil
	}
	var top int
	if err := tx.QueryRow(ctx, `SELECT greatest(seq_reserved, (SELECT coalesce(max(seq), 0) FROM findings WHERE review_id = $1)) FROM reviews WHERE id = $1 FOR UPDATE`,
		*pull).Scan(&top); err != nil {
		return nil, 0, err
	}
	return pull, top, nil
}

// Publish posts the round and sets it done (§7.2 step 5).
func (a *Activities) Publish(ctx context.Context, roundID uuid.UUID) error {
	if _, err := a.Publisher.Publish(ctx, roundID); err != nil {
		return err
	}
	_, err := a.Pool.Exec(ctx, `UPDATE rounds SET status = 'done', finished_at = coalesce(finished_at, now()) WHERE id = $1 AND status = 'publishing'`, roundID)
	return err
}

// ReportSkael sends the round to Skael (§7.2 step 6).
func (a *Activities) ReportSkael(ctx context.Context, roundID uuid.UUID) error {
	return a.Reporter.ReportRound(ctx, roundID)
}

// ReportReview sends the final outcomes of a closed review (§7.1 close).
func (a *Activities) ReportReview(ctx context.Context, reviewID uuid.UUID) error {
	rows, err := a.Pool.Query(ctx, `SELECT id FROM rounds WHERE review_id = $1 AND status IN ('done', 'failed', 'cancelled', 'budget_exceeded') ORDER BY created_at`, reviewID)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		errs = append(errs, a.Reporter.ReportRound(ctx, id))
	}
	return errors.Join(errs...)
}

// ThreadState handles a person who resolves or unresolves a Sayso thread
// (§9.4): resolving an open finding sets it resolved_by_human.
func (a *Activities) ThreadState(ctx context.Context, reviewID uuid.UUID, threadNodeID string, commentID int64, resolved bool, actor string) error {
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var id uuid.UUID
		var status string
		err := tx.QueryRow(ctx, `SELECT id, status FROM findings WHERE review_id = $1 AND (thread_node_id = $2 OR comment_id = $3) FOR UPDATE`,
			reviewID, threadNodeID, commentID).Scan(&id, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if actor == "" {
			actor = "github"
		}
		switch {
		case resolved && status == findings.StatusOpen:
			return findings.SetStatus(ctx, tx, id, nil, findings.StatusResolvedByHuman, "resolved_by_human", actor, "thread resolved")
		case !resolved && status == findings.StatusResolvedByHuman:
			return findings.SetStatus(ctx, tx, id, nil, findings.StatusOpen, "reopened", actor, "thread unresolved")
		}
		return nil
	})
}

// SetCancelReason stores why the PRReview workflow cancels a round.
func (a *Activities) SetCancelReason(ctx context.Context, roundID uuid.UUID, reason string) error {
	_, err := a.Pool.Exec(ctx, `UPDATE rounds SET cancelled_by = $2 WHERE id = $1`, roundID, reason)
	return err
}

// HeadInput names a head commit of a review.
type HeadInput struct {
	ReviewID uuid.UUID `json:"review_id"`
	HeadSHA  string    `json:"head_sha"`
}

// HasFactoreeRun reports whether the head commit of a head update has a
// Factoree-Run trailer: a coding agent pushed one finished commit, so no
// series of pushes follows (issue #39). The trailer changes the wait only,
// and only for a pull request from the repository itself: an author of a
// fork cannot remove the debounce. A failed read gives false, so the round
// keeps the normal debounce.
func (a *Activities) HasFactoreeRun(ctx context.Context, in HeadInput) (bool, error) {
	var full, mode string
	var inst, repoGitHubID int64
	var number int
	if err := a.Pool.QueryRow(ctx, `SELECT rp.full_name, rp.mode, rp.installation_id, rp.github_id, rv.pr_number FROM reviews rv JOIN repositories rp ON rp.id = rv.repository_id
		WHERE rv.id = $1`, in.ReviewID).Scan(&full, &mode, &inst, &repoGitHubID, &number); err != nil {
		return false, err
	}
	if mode == "off" {
		return false, nil
	}
	gh, err := a.GitHub(ctx, inst, full)
	if err != nil {
		slog.WarnContext(ctx, "read head commit", "error", err)
		return false, nil
	}
	pr, err := gh.Client.GetPull(ctx, gh.Token, gh.Inst, full, number)
	if err != nil {
		slog.WarnContext(ctx, "read head commit", "error", err)
		return false, nil
	}
	if pr.FromFork(repoGitHubID) {
		return false, nil
	}
	head := in.HeadSHA
	if head == "" {
		head = pr.Head.SHA
	}
	c, err := gh.Client.GetCommit(ctx, gh.Token, gh.Inst, full, head)
	if err != nil {
		slog.WarnContext(ctx, "read head commit", "error", err)
		return false, nil
	}
	return len(publish.Trailers(c.Message)["factoree-run"]) > 0, nil
}

// Debounce reads the debounce setting in seconds (§7.1, default 90).
func (a *Activities) Debounce(ctx context.Context) (int, error) {
	return a.intSetting(ctx, settings.DebounceSeconds, 90), nil
}

// RoundTimeout reads the round timeout in minutes (default 30).
func (a *Activities) RoundTimeout(ctx context.Context, _ uuid.UUID) (int, error) {
	return a.intSetting(ctx, settings.RoundTimeoutMinutes, 30), nil
}

// ReplyTimeout reads the reply and fix run timeout in minutes (default 10).
func (a *Activities) ReplyTimeout(ctx context.Context, id uuid.UUID) (int, error) {
	w, err := a.work(ctx, id)
	if err != nil {
		return 0, err
	}
	return a.workTimeout(ctx, w), nil
}

// WorkKind reads whether a work item is a reply or a fix.
func (a *Activities) WorkKind(ctx context.Context, id uuid.UUID) (string, error) {
	var k string
	err := a.Pool.QueryRow(ctx, `SELECT kind FROM agent_work WHERE id = $1`, id).Scan(&k)
	return k, err
}

// RoundStatus reads the status of a round.
func (a *Activities) RoundStatus(ctx context.Context, roundID uuid.UUID) (string, error) {
	var s string
	err := a.Pool.QueryRow(ctx, `SELECT status FROM rounds WHERE id = $1`, roundID).Scan(&s)
	return s, err
}

// UpdateStatusLine renders the summary with the current state.
func (a *Activities) UpdateStatusLine(ctx context.Context, roundID uuid.UUID) error {
	return a.Publisher.StatusLine(ctx, roundID)
}
