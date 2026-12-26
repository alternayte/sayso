package review

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"

	"github.com/alternayte/sayso/internal/audit"
	"github.com/alternayte/sayso/internal/auth"
	"github.com/alternayte/sayso/internal/findings"
	"github.com/alternayte/sayso/internal/repos"
	"github.com/alternayte/sayso/internal/review/signals"
)

// MaxPatchBytes is the largest patch that an early review accepts.
const MaxPatchBytes = 10 << 20

// EarlyWorkflowType is the workflow of one early review.
const EarlyWorkflowType = "EarlyReview"

func earlyWorkflowID(id uuid.UUID) string { return "early/" + id.String() }

type EarlyRequest struct {
	Repository  string          `json:"repository" doc:"owner/name"`
	BaseSHA     string          `json:"base_sha" pattern:"^[0-9a-f]{40}$" doc:"A commit that exists on GitHub"`
	TreeSHA     string          `json:"tree_sha" pattern:"^[0-9a-f]{40}$" doc:"The tree of the base plus the patch"`
	Patch       []byte          `json:"patch" doc:"The git patch from the base to the full change, base64. It can hold binary files. At most 10 MB."`
	PatchSHA256 string          `json:"patch_sha256" pattern:"^[0-9a-f]{64}$"`
	Title       string          `json:"title" minLength:"1" maxLength:"500" doc:"The agent reads it as data, in place of a pull request title"`
	RunURL      string          `json:"run_url,omitempty" maxLength:"2000" doc:"An http or https link to the run that asks"`
	PreviousID  string          `json:"previous_id,omitempty" doc:"The early review of an earlier attempt of the same run"`
	PullRequest int             `json:"pull_request,omitempty" minimum:"1" doc:"The pull request that the patch will update"`
	Description string          `json:"description,omitempty" maxLength:"20000" doc:"The goal and the requirements of the change. The agent reads it as data, in place of a pull request description"`
	Branch      string          `json:"branch,omitempty" maxLength:"255" doc:"The branch of the patch. Without pull_request, Sayso uses the open pull request of this branch."`
	Answers     []AnswerRequest `json:"answers,omitempty" maxItems:"50" doc:"Answers that contest findings of previous_id or of the pull request. The ledger stage checks each one against the code"`
}

// AnswerRequest contests one open finding with a reason and code lines.
type AnswerRequest struct {
	Finding   string              `json:"finding" pattern:"^S-[0-9]+$"`
	Reason    string              `json:"reason" minLength:"1" maxLength:"4000"`
	Citations []findings.Citation `json:"citations" minItems:"1" maxItems:"10"`
}

type EarlyCreated struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type PostedBody struct {
	PullRequest int       `json:"pull_request"`
	HeadSHA     string    `json:"head_sha"`
	At          time.Time `json:"at"`
}

type EarlyResult struct {
	ID          string      `json:"id"`
	Repository  string      `json:"repository"`
	Title       string      `json:"title"`
	RunURL      string      `json:"run_url,omitempty"`
	PullRequest int         `json:"pull_request,omitempty"`
	PreviousID  string      `json:"previous_id,omitempty"`
	RequestedBy string      `json:"requested_by"`
	CreatedAt   time.Time   `json:"created_at"`
	Posted      *PostedBody `json:"posted" doc:"The pull request head where Sayso posted the result"`
	ServiceResult
}

type EarlyItem struct {
	ID          string      `json:"id"`
	Repository  string      `json:"repository"`
	Title       string      `json:"title"`
	RunURL      string      `json:"run_url,omitempty"`
	PullRequest int         `json:"pull_request,omitempty"`
	Status      string      `json:"status"`
	Reason      string      `json:"reason,omitempty"`
	Verdict     string      `json:"verdict,omitempty"`
	RoundID     string      `json:"round_id"`
	RequestedBy string      `json:"requested_by"`
	CreatedAt   time.Time   `json:"created_at"`
	Posted      *PostedBody `json:"posted"`
}

// safeURL keeps only an http or https link.
func safeURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func requestHash(in EarlyRequest) string {
	parts := []any{strings.ToLower(in.Repository), in.BaseSHA, in.TreeSHA, in.PatchSHA256, in.Title, in.RunURL, in.PreviousID, in.PullRequest}
	// A request without the newer fields keeps its hash, so a retry over an
	// upgrade finds its early review.
	if in.Description != "" || len(in.Answers) > 0 {
		parts = append(parts, in.Description, in.Answers)
	}
	// The branch joins the hash only when it is set, so a request from
	// before the field keeps its hash.
	if in.Branch != "" {
		parts = append(parts, in.Branch)
	}
	b, _ := json.Marshal(parts)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// earlyRow is what the API reads about an early review.
type earlyRow struct {
	ID, RepositoryID, ReviewID, RoundID uuid.UUID
	FullName, Mode, Title, RunURL       string
	RequestedBy                         string
	PRNumber                            *int
	PreviousID, PostedReviewID          *uuid.UUID
	PostedHead                          *string
	PostedAt                            *time.Time
	CreatedAt                           time.Time
	Status, Reason, Verdict             string
}

const earlyCols = `e.id, e.repository_id, e.review_id, e.round_id, rp.full_name, rp.mode, e.title, e.run_url, e.requested_by, e.pr_number, e.previous_id,
	e.posted_review_id, e.posted_head_sha, e.posted_at, e.created_at, ro.status, ro.failure_reason, coalesce(ro.verdict, '')`

const earlyFrom = ` FROM early_reviews e JOIN repositories rp ON rp.id = e.repository_id JOIN rounds ro ON ro.id = e.round_id`

func scanEarly(row pgx.Row) (earlyRow, error) {
	var e earlyRow
	err := row.Scan(&e.ID, &e.RepositoryID, &e.ReviewID, &e.RoundID, &e.FullName, &e.Mode, &e.Title, &e.RunURL, &e.RequestedBy, &e.PRNumber, &e.PreviousID,
		&e.PostedReviewID, &e.PostedHead, &e.PostedAt, &e.CreatedAt, &e.Status, &e.Reason, &e.Verdict)
	return e, err
}

// early reads an early review. A service key that does not cover its
// repository gets 404, so the key learns nothing about it.
func (a *ServiceAPI) early(ctx context.Context, id uuid.UUID) (earlyRow, error) {
	e, err := scanEarly(a.Pool.QueryRow(ctx, `SELECT `+earlyCols+earlyFrom+` WHERE e.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && auth.ServiceKeyFrom(ctx) != nil && !auth.ServiceKeyFrom(ctx).Allows(e.RepositoryID)) {
		return e, huma.Error404NotFound("early review not found")
	}
	return e, err
}

func (a *ServiceAPI) posted(ctx context.Context, e earlyRow) (*PostedBody, error) {
	if e.PostedAt == nil || e.PostedReviewID == nil {
		return nil, nil
	}
	p := &PostedBody{HeadSHA: *e.PostedHead, At: *e.PostedAt}
	return p, a.Pool.QueryRow(ctx, `SELECT pr_number FROM reviews WHERE id = $1`, *e.PostedReviewID).Scan(&p.PullRequest)
}

// createEarly stores an early review and starts its workflow (issue #40).
func (a *ServiceAPI) createEarly(ctx context.Context, key string, in EarlyRequest) (EarlyCreated, error) {
	hash := requestHash(in)
	var existing uuid.UUID
	var existingHash string
	err := a.Pool.QueryRow(ctx, `SELECT id, request_sha256 FROM early_reviews WHERE idempotency_key = $1`, key).Scan(&existing, &existingHash)
	if err == nil {
		if existingHash != hash {
			return EarlyCreated{}, huma.Error409Conflict("this Idempotency-Key was used for a request with other content")
		}
		e, err := a.early(ctx, existing)
		if err != nil {
			return EarlyCreated{}, err
		}
		// A request whose workflow did not start runs now; a running
		// workflow stays as it is.
		if e.Status == "queued" {
			if err := a.startEarly(ctx, e.ID, e.RoundID, e.RepositoryID); err != nil {
				return EarlyCreated{}, err
			}
		}
		return EarlyCreated{ID: existing.String(), Status: e.Status}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return EarlyCreated{}, err
	}
	repoID, mode, err := a.repository(ctx, in.Repository)
	if err != nil {
		return EarlyCreated{}, err
	}
	var full string
	var ghID int64
	if err := a.Pool.QueryRow(ctx, `SELECT full_name, github_id FROM repositories WHERE id = $1`, repoID).Scan(&full, &ghID); err != nil {
		return EarlyCreated{}, err
	}
	if mode != "comment" && mode != "gate" {
		return EarlyCreated{}, huma.Error422UnprocessableEntity("the mode of " + full + " is " + mode + ": Sayso reviews a patch early only in comment or gate mode")
	}
	if u := auth.UserFrom(ctx); u != nil {
		if err := a.canWrite(ctx, full, u.Login); err != nil {
			return EarlyCreated{}, err
		}
	}
	if in.PullRequest == 0 && in.Branch != "" {
		repo, err := repos.New(a.Pool).ByFullName(ctx, full)
		if err != nil {
			return EarlyCreated{}, err
		}
		if in.PullRequest, _, err = a.openPull(ctx, repo, in.Branch); err != nil {
			return EarlyCreated{}, err
		}
	}
	if len(in.Patch) == 0 {
		return EarlyCreated{}, huma.Error422UnprocessableEntity("the patch is empty")
	}
	if len(in.Patch) > MaxPatchBytes {
		return EarlyCreated{}, huma.NewError(http.StatusRequestEntityTooLarge, "the patch is larger than 10 MB")
	}
	if sum := sha256.Sum256(in.Patch); hex.EncodeToString(sum[:]) != in.PatchSHA256 {
		return EarlyCreated{}, huma.Error422UnprocessableEntity("patch_sha256 does not match the patch")
	}
	if in.RunURL != "" && !safeURL(in.RunURL) {
		return EarlyCreated{}, huma.Error422UnprocessableEntity("run_url must be an http or https link")
	}
	if len(in.Answers) > 0 && in.PreviousID == "" && in.PullRequest == 0 {
		return EarlyCreated{}, huma.Error422UnprocessableEntity("answers need previous_id or pull_request: they contest findings of an earlier review")
	}
	if a.Activities == nil {
		return EarlyCreated{}, huma.Error503ServiceUnavailable("early reviews need the worker configuration")
	}
	spent, err := a.Activities.MonthlyBudgetSpent(ctx)
	if err != nil {
		return EarlyCreated{}, err
	}
	if spent {
		return EarlyCreated{}, huma.Error422UnprocessableEntity("the monthly budget is spent")
	}

	id := uuid.Must(uuid.NewV7())
	reviewID, roundID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	storeID, store, err := a.Activities.Stores.Default(ctx)
	if err != nil {
		return EarlyCreated{}, err
	}
	patchKey := "early-reviews/" + id.String() + "/patch"
	if err := store.Put(ctx, patchKey, bytes.NewReader(in.Patch), int64(len(in.Patch))); err != nil {
		return EarlyCreated{}, err
	}
	actor := auth.ActorFrom(ctx)
	var cancel []uuid.UUID
	err = pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		// A new request of the same run replaces each early review of that
		// run that still runs, as a newer commit replaces a round.
		if in.RunURL != "" {
			rows, err := tx.Query(ctx, `UPDATE rounds ro SET cancelled_by = 'Cancelled for a newer attempt' FROM early_reviews e
				WHERE e.round_id = ro.id AND e.repository_id = $1 AND e.run_url = $2 AND ro.status IN ('queued', 'running') RETURNING e.id`, repoID, in.RunURL)
			if err != nil {
				return err
			}
			ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
			if err != nil {
				return err
			}
			cancel = append(cancel, ids...)
		}
		// A second request with the same key can race this one; the unique
		// key decides, and the loser reads the winner.
		var previous *earlyRow
		var pullReview *uuid.UUID
		source := (*uuid.UUID)(nil)
		if in.PreviousID != "" {
			pid, err := uuid.Parse(in.PreviousID)
			if err != nil {
				return huma.Error422UnprocessableEntity("previous_id is not an early review ID")
			}
			p, err := scanEarly(tx.QueryRow(ctx, `SELECT `+earlyCols+earlyFrom+` WHERE e.id = $1 FOR UPDATE OF e`, pid))
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && p.RepositoryID != repoID) {
				return huma.Error422UnprocessableEntity("previous_id is not an early review of " + full)
			}
			if err != nil {
				return err
			}
			previous = &p
			if err := tx.QueryRow(ctx, `SELECT pull_review_id FROM early_reviews WHERE id = $1`, pid).Scan(&pullReview); err != nil {
				return err
			}
			// The earlier attempt holds its own ledger, or the ledger of the
			// pull request when Sayso posted it there.
			src := p.ReviewID
			if p.PostedReviewID != nil {
				src, pullReview = *p.PostedReviewID, p.PostedReviewID
			}
			source = &src
			if (p.Status == "queued" || p.Status == "running") && !slices.Contains(cancel, p.ID) {
				cancel = append(cancel, p.ID)
				if _, err := tx.Exec(ctx, `UPDATE rounds SET cancelled_by = 'Cancelled for a newer attempt' WHERE id = $1`, p.RoundID); err != nil {
					return err
				}
			}
		}
		if in.PullRequest > 0 && pullReview == nil {
			var pr uuid.UUID
			if err := tx.QueryRow(ctx, `INSERT INTO reviews (id, repository_id, pr_number, workflow_id) VALUES ($1, $2, $3, $4)
				ON CONFLICT (repository_id, pr_number) DO UPDATE SET pr_number = EXCLUDED.pr_number RETURNING id`,
				uuid.Must(uuid.NewV7()), repoID, in.PullRequest, signals.WorkflowID(ghID, in.PullRequest)).Scan(&pr); err != nil {
				return err
			}
			pullReview = &pr
			if source == nil {
				source = &pr
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO reviews (id, repository_id, pr_number, kind, workflow_id, base_sha, author_login) VALUES ($1, $2, NULL, 'early', $3, $4, $5)`,
			reviewID, repoID, earlyWorkflowID(id), in.BaseSHA, actor.Login); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO rounds (id, review_id, head_sha, base_sha, trigger, waits_for) VALUES ($1, $2, '', $3, 'early', $4)`,
			roundID, reviewID, in.BaseSHA, slotWait(0)); err != nil {
			return err
		}
		var prNumber *int
		if in.PullRequest > 0 {
			prNumber = &in.PullRequest
		}
		var prevID *uuid.UUID
		if previous != nil {
			prevID = &previous.ID
		}
		tag, err := tx.Exec(ctx, `INSERT INTO early_reviews (id, repository_id, review_id, round_id, idempotency_key, request_sha256, base_sha, tree_sha, patch_sha256,
			patch_bytes, patch_store_id, patch_key, title, run_url, previous_id, pr_number, pull_review_id, requested_by, description)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19) ON CONFLICT (idempotency_key) DO NOTHING`,
			id, repoID, reviewID, roundID, key, hash, in.BaseSHA, in.TreeSHA, in.PatchSHA256, len(in.Patch), storeID, patchKey, in.Title, in.RunURL, prevID, prNumber,
			pullReview, actor.Login, in.Description)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errIdempotentRace
		}
		if source != nil {
			// The new ledger starts as a copy, so the early review never
			// changes the ledger of the pull request before Sayso posts it.
			if _, err := tx.Exec(ctx, `INSERT INTO findings (id, review_id, fingerprint, seq, severity, category, title, body, path, start_line, end_line, commit_sha,
				evidence, suggestion, status, blocking, challenge, previous_id, first_round_id, last_round_id, pre_existing, source_id, answer)
				SELECT gen_random_uuid(), $1, fingerprint, seq, severity, category, title, body, path, start_line, end_line, commit_sha,
				evidence, suggestion, status, blocking, challenge, NULL, first_round_id, last_round_id, pre_existing, id, answer
				FROM findings WHERE review_id = $2`, reviewID, *source); err != nil {
				return err
			}
			for _, x := range in.Answers {
				if err := findings.SetAnswer(ctx, tx, reviewID, x.Finding, findings.Answer{By: actor.Login, Reason: x.Reason, Citations: x.Citations}); err != nil {
					return err
				}
			}
		}
		return audit.Write(ctx, tx, actor, "early_review.request", full, map[string]any{"id": id.String(), "title": in.Title, "pull_request": in.PullRequest})
	})
	if errors.Is(err, errIdempotentRace) {
		_ = store.Delete(ctx, patchKey)
		return a.createEarly(ctx, key, in)
	}
	if err != nil {
		_ = store.Delete(ctx, patchKey)
		return EarlyCreated{}, err
	}
	// A workflow that ended in the meantime has nothing to cancel.
	for _, id := range cancel {
		var notFound *serviceerror.NotFound
		if err := a.Temporal.CancelWorkflow(ctx, earlyWorkflowID(id), ""); err != nil && !errors.As(err, &notFound) {
			slog.WarnContext(ctx, "cancel the earlier early review", "id", id, "error", err)
		}
	}
	if err := a.startEarly(ctx, id, roundID, repoID); err != nil {
		return EarlyCreated{}, err
	}
	return EarlyCreated{ID: id.String(), Status: "queued"}, nil
}

// startEarly starts the workflow of an early review. A workflow that
// already runs is fine, so a retry of the request starts nothing twice.
func (a *ServiceAPI) startEarly(ctx context.Context, id, roundID, repoID uuid.UUID) error {
	_, err := a.Temporal.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: earlyWorkflowID(id), TaskQueue: signals.TaskQueue,
		WorkflowIDReusePolicy: enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE}, EarlyWorkflowType, EarlyInput{EarlyID: id, RoundID: roundID, RepositoryID: repoID})
	var started *serviceerror.WorkflowExecutionAlreadyStarted
	if errors.As(err, &started) {
		return nil
	}
	return err
}

var errIdempotentRace = errors.New("idempotency key race")

// canWrite refuses a person without write permission on the repository on
// GitHub: an early review spends the budget as /sayso review does.
func (a *ServiceAPI) canWrite(ctx context.Context, full, login string) error {
	var inst int64
	if err := a.Pool.QueryRow(ctx, `SELECT installation_id FROM repositories WHERE lower(full_name) = lower($1)`, full).Scan(&inst); err != nil {
		return err
	}
	gh, err := a.Activities.GitHub(ctx, inst, full)
	if err != nil {
		return err
	}
	perm, err := gh.Client.Permission(ctx, gh.Token, gh.Inst, full, login)
	if err != nil {
		return err
	}
	if permissionRank[perm] < permissionRank["write"] {
		return huma.Error403Forbidden("@" + login + " has " + perm + " permission on " + full + ": an early review needs write permission")
	}
	return nil
}

func (a *ServiceAPI) earlyResult(ctx context.Context, id uuid.UUID) (EarlyResult, error) {
	e, err := a.early(ctx, id)
	if err != nil {
		return EarlyResult{}, err
	}
	r, err := a.roundResult(ctx, e.RoundID, e.Mode)
	if err != nil {
		return EarlyResult{}, err
	}
	out := EarlyResult{ID: e.ID.String(), Repository: e.FullName, Title: e.Title, RunURL: e.RunURL, RequestedBy: e.RequestedBy, CreatedAt: e.CreatedAt, ServiceResult: r}
	if e.PRNumber != nil {
		out.PullRequest = *e.PRNumber
	}
	if e.PreviousID != nil {
		out.PreviousID = e.PreviousID.String()
	}
	out.Posted, err = a.posted(ctx, e)
	return out, err
}

// cancelEarly stops a queued or running early review.
func (a *ServiceAPI) cancelEarly(ctx context.Context, id uuid.UUID, by string) error {
	e, err := a.early(ctx, id)
	if err != nil {
		return err
	}
	if e.Status != "queued" && e.Status != "running" {
		return huma.Error409Conflict("the early review is " + e.Status + "; only a queued or running early review can be cancelled")
	}
	if _, err := a.Pool.Exec(ctx, `UPDATE rounds SET cancelled_by = $2 WHERE id = $1`, e.RoundID, "Cancelled by @"+by); err != nil {
		return err
	}
	if err := a.Temporal.CancelWorkflow(ctx, earlyWorkflowID(id), ""); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		return audit.Write(ctx, tx, auth.ActorFrom(ctx), "early_review.cancel", e.FullName+" "+id.String(), nil)
	})
}

// RegisterEarly adds the early review operations: request and read with a
// service key, list and cancel in the UI.
func (a *ServiceAPI) RegisterEarly(api huma.API, service, view, edit map[string]any) {
	tags := []string{"early reviews"}
	huma.Register(api, huma.Operation{OperationID: "create-early-review", Method: http.MethodPost, Path: "/service/early-reviews", Tags: tags, Metadata: service,
		DefaultStatus: http.StatusAccepted, MaxBodyBytes: MaxPatchBytes*4/3 + 1<<20, BodyReadTimeout: 2 * time.Minute,
		Summary: "Request an early review", Description: "Reviews a patch before its pull request exists. One Idempotency-Key gives one early review."},
		func(ctx context.Context, in *struct {
			IdempotencyKey string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"200"`
			Body           EarlyRequest
		}) (*struct{ Body EarlyCreated }, error) {
			out, err := a.createEarly(ctx, in.IdempotencyKey, in.Body)
			return &struct{ Body EarlyCreated }{out}, err
		})
	huma.Register(api, huma.Operation{OperationID: "get-early-review", Method: http.MethodGet, Path: "/service/early-reviews/{id}", Tags: tags, Metadata: service,
		Summary: "Read an early review", Description: "Returns the state and result of an early review, and the pull request head where Sayso posted it."},
		func(ctx context.Context, in *struct {
			ID string `path:"id" format:"uuid"`
		}) (*struct{ Body EarlyResult }, error) {
			id, err := uuid.Parse(in.ID)
			if err != nil {
				return nil, huma.Error404NotFound("early review not found")
			}
			out, err := a.earlyResult(ctx, id)
			return &struct{ Body EarlyResult }{out}, err
		})
	huma.Register(api, huma.Operation{OperationID: "cancel-service-early-review", Method: http.MethodPost, Path: "/service/early-reviews/{id}/cancel", Tags: tags, Metadata: service,
		DefaultStatus: http.StatusAccepted,
		Summary:       "Cancel an early review", Description: "Stops a queued or running early review that this key requested. An early review that ended gives 409."},
		func(ctx context.Context, in *struct {
			ID string `path:"id" format:"uuid"`
		}) (*struct{}, error) {
			id, err := uuid.Parse(in.ID)
			if err != nil {
				return nil, huma.Error404NotFound("early review not found")
			}
			e, err := a.early(ctx, id)
			if err != nil {
				return nil, err
			}
			who := auth.ActorFrom(ctx).Login
			if e.RequestedBy != who {
				return nil, huma.Error403Forbidden("this service key did not request the early review")
			}
			return nil, a.cancelEarly(ctx, id, who)
		})
	huma.Register(api, huma.Operation{OperationID: "list-early-reviews", Method: http.MethodGet, Path: "/early-reviews", Tags: tags, Metadata: view},
		func(ctx context.Context, in *struct {
			Repository string `query:"repository" doc:"owner/name"`
		}) (*struct{ Body []EarlyItem }, error) {
			rows, err := a.Pool.Query(ctx, `SELECT `+earlyCols+earlyFrom+` WHERE ($1 = '' OR lower(rp.full_name) = lower($1)) ORDER BY e.created_at DESC LIMIT 200`, in.Repository)
			if err != nil {
				return nil, err
			}
			list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (earlyRow, error) { return scanEarly(r) })
			if err != nil {
				return nil, err
			}
			out := make([]EarlyItem, 0, len(list))
			for _, e := range list {
				it := EarlyItem{ID: e.ID.String(), Repository: e.FullName, Title: e.Title, RunURL: e.RunURL, Status: e.Status, Reason: e.Reason, Verdict: e.Verdict,
					RoundID: e.RoundID.String(), RequestedBy: e.RequestedBy, CreatedAt: e.CreatedAt}
				if e.PRNumber != nil {
					it.PullRequest = *e.PRNumber
				}
				if it.Posted, err = a.posted(ctx, e); err != nil {
					return nil, err
				}
				out = append(out, it)
			}
			return &struct{ Body []EarlyItem }{out}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "cancel-early-review", Method: http.MethodPost, Path: "/early-reviews/{id}/cancel", Tags: tags, Metadata: edit,
		DefaultStatus: http.StatusAccepted},
		func(ctx context.Context, in *struct {
			ID string `path:"id" format:"uuid"`
		}) (*struct{}, error) {
			id, err := uuid.Parse(in.ID)
			if err != nil {
				return nil, huma.Error404NotFound("early review not found")
			}
			return nil, a.cancelEarly(ctx, id, auth.ActorFrom(ctx).Login)
		})
}
