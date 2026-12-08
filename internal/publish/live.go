package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Commits are the commits since the last round of a review (issue #33).
type Commits struct {
	List []Commit `json:"list"`
	// More counts the commits after the first maxCommits.
	More int `json:"more,omitempty"`
}

// Commit is one commit with its author and the cause from its trailers.
type Commit struct {
	SHA    string `json:"sha"`
	Author string `json:"author"`
	Cause  string `json:"cause,omitempty"`
}

const maxCommits = 20

// RenderCommits is one list line per commit.
func RenderCommits(c Commits) string {
	lines := make([]string, 0, len(c.List)+1)
	for _, x := range c.List {
		line := fmt.Sprintf("- `%s` by %s", sha7(x.SHA), Safe(x.Author))
		if x.Cause != "" {
			line += ": " + Safe(x.Cause)
		}
		lines = append(lines, line)
	}
	if c.More > 0 {
		lines = append(lines, fmt.Sprintf("- and %d more", c.More))
	}
	return strings.Join(lines, "\n")
}

var trailerLine = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9-]*):\s*(.+)$`)

// Trailers reads the git trailers of a commit message: the lines of its
// last paragraph, when each one has the form "Key: value". Keys are
// lower case, as git compares them without case.
func Trailers(msg string) map[string][]string {
	paras := strings.Split(strings.TrimSpace(strings.ReplaceAll(msg, "\r\n", "\n")), "\n\n")
	if len(paras) < 2 {
		return nil
	}
	out := map[string][]string{}
	for _, l := range strings.Split(paras[len(paras)-1], "\n") {
		m := trailerLine.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			return nil
		}
		k := strings.ToLower(m[1])
		out[k] = append(out[k], strings.TrimSpace(m[2]))
	}
	return out
}

// commitsSince lists the commits from the head of the last done round to
// the head of r, with the cause that a Sayso-Fix or Factoree-Cause trailer
// names. It is nil for the first round or the same head.
func (p *Publisher) commitsSince(ctx context.Context, gh Session, r *round) (*Commits, error) {
	var prev string
	err := p.Pool.QueryRow(ctx, `SELECT head_sha FROM rounds WHERE review_id = $1 AND status = 'done' AND id <> $2 AND created_at < (SELECT created_at FROM rounds WHERE id = $2)
		ORDER BY created_at DESC LIMIT 1`, r.ReviewID, r.ID).Scan(&prev)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && prev == r.HeadSHA) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	list, err := gh.Client.CompareCommits(ctx, gh.Token, gh.Inst, r.FullName, prev, r.HeadSHA)
	if err != nil {
		return nil, err
	}
	out := &Commits{List: []Commit{}}
	for i, c := range list {
		if i == maxCommits {
			out.More = len(list) - maxCommits
			break
		}
		author := c.Commit.Author.Name
		if c.Author != nil && c.Author.Login != "" {
			author = "@" + c.Author.Login
		}
		cause, err := p.cause(ctx, Trailers(c.Commit.Message))
		if err != nil {
			return nil, err
		}
		out.List = append(out.List, Commit{SHA: c.SHA, Author: author, Cause: cause})
	}
	return out, nil
}

// cause is "fix of S-2 from #12" for a Sayso fix commit and
// "Factoree: sayso S-2, S-4" for a Factoree commit.
func (p *Publisher) cause(ctx context.Context, t map[string][]string) (string, error) {
	var causes []string
	if fix := t["sayso-fix"]; len(fix) > 0 {
		c := "fix of " + strings.Join(fix, ", ")
		if pull, err := p.fixPull(ctx, t["sayso-run"]); err != nil {
			return "", err
		} else if pull > 0 {
			c += fmt.Sprintf(" from #%d", pull)
		}
		causes = append(causes, c)
	}
	for _, f := range t["factoree-cause"] {
		causes = append(causes, "Factoree: "+f)
	}
	return strings.Join(causes, "; "), nil
}

// fixPull is the fix pull request of the agent run that a Sayso-Run
// trailer links, or 0.
func (p *Publisher) fixPull(ctx context.Context, runs []string) (int, error) {
	if len(runs) == 0 {
		return 0, nil
	}
	i := strings.LastIndex(runs[0], "/runs/")
	if i < 0 {
		return 0, nil
	}
	id, err := uuid.Parse(strings.Trim(runs[0][i+len("/runs/"):], "/"))
	if err != nil {
		return 0, nil
	}
	var pull int
	err = p.Pool.QueryRow(ctx, `SELECT coalesce((outcome->>'pull')::int, 0) FROM agent_work WHERE agent_run_id = $1`, id).Scan(&pull)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return pull, err
}

// clock is a time of day in UTC, as the live lines show it.
func clock(t time.Time) string { return t.UTC().Format("15:04") + " UTC" }

// WorkRun describes one reply or fix run of a review.
type WorkRun struct {
	ID        uuid.UUID
	Kind      string
	Labels    string
	Actor     string
	Reason    string
	RunID     *uuid.UUID
	StartedAt *time.Time
}

// Name is "fix run for S-2, S-3" or "reply run on S-2".
func (w WorkRun) Name() string {
	if w.Kind == "fix" {
		return "fix run for " + w.Labels
	}
	return "reply run on " + w.Labels
}

const workCols = `w.id, w.kind, (SELECT coalesce(string_agg('S-' || f.seq, ', ' ORDER BY x.ord), '')
	FROM unnest(CASE WHEN cardinality(w.finding_ids) > 0 THEN w.finding_ids ELSE ARRAY[w.finding_id] END) WITH ORDINALITY x(id, ord) JOIN findings f ON f.id = x.id),
	w.actor_login, w.reason, w.agent_run_id, w.started_at`

func scanWork(row pgx.Row) (WorkRun, error) {
	var w WorkRun
	err := row.Scan(&w.ID, &w.Kind, &w.Labels, &w.Actor, &w.Reason, &w.RunID, &w.StartedAt)
	return w, err
}

// Work reads one reply or fix run.
func (p *Publisher) Work(ctx context.Context, id uuid.UUID) (WorkRun, error) {
	return scanWork(p.Pool.QueryRow(ctx, `SELECT `+workCols+` FROM agent_work w WHERE w.id = $1`, id))
}

// WorkURL is the run page of a reply or fix run, or the review page when
// it has no agent run.
func (p *Publisher) WorkURL(ctx context.Context, w WorkRun) (string, error) {
	base := strings.TrimRight(p.BaseURL, "/")
	if w.RunID != nil {
		return base + "/runs/" + w.RunID.String(), nil
	}
	var full string
	var number int
	err := p.Pool.QueryRow(ctx, `SELECT rp.full_name, rv.pr_number FROM agent_work w JOIN reviews rv ON rv.id = w.review_id JOIN repositories rp ON rp.id = rv.repository_id
		WHERE w.id = $1`, w.ID).Scan(&full, &number)
	return fmt.Sprintf("%s/reviews/%s/%d", base, full, number), err
}

// FailedLine is the one line that reports a failed reply or fix run.
func (p *Publisher) FailedLine(ctx context.Context, w WorkRun) (string, error) {
	u, err := p.WorkURL(ctx, w)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("The %s failed: %s. [Run](%s)", w.Name(), strings.TrimSuffix(Safe(w.Reason), "."), u), nil
}

// liveLines are the Now, Next and Last lines of a review. The round that
// the summary shows is not repeated as Now.
func (p *Publisher) liveLines(ctx context.Context, tx pgx.Tx, reviewID, shown uuid.UUID) ([]string, error) {
	var lines []string
	var id uuid.UUID
	var head string
	var started *time.Time
	err := tx.QueryRow(ctx, `SELECT id, head_sha, started_at FROM rounds WHERE review_id = $1 AND status IN ('running', 'publishing') ORDER BY created_at DESC LIMIT 1`,
		reviewID).Scan(&id, &head, &started)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return nil, err
	case id != shown:
		line := "**Now:** review of `" + sha7(head) + "`"
		if started != nil {
			line += ", started " + clock(*started)
		}
		lines = append(lines, line)
	}
	running, err := p.works(ctx, tx, reviewID, "running")
	if err != nil {
		return nil, err
	}
	for _, w := range running {
		line := "**Now:** " + w.Name()
		if w.StartedAt == nil {
			line += ", waits for a free agent slot"
		} else {
			line += ", started " + clock(*w.StartedAt)
		}
		lines = append(lines, line+" by "+Safe("@"+w.Actor))
	}
	var waits string
	err = tx.QueryRow(ctx, `SELECT head_sha, waits_for FROM rounds WHERE review_id = $1 AND status = 'queued' ORDER BY created_at DESC LIMIT 1`, reviewID).Scan(&head, &waits)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return nil, err
	default:
		line := "**Next:** review of `" + sha7(head) + "`"
		if waits != "" {
			line += ". " + waits
		}
		lines = append(lines, line)
	}
	queued, err := p.works(ctx, tx, reviewID, "queued")
	if err != nil {
		return nil, err
	}
	for _, w := range queued {
		lines = append(lines, "**Next:** "+w.Name()+", queued by "+Safe("@"+w.Actor))
	}
	// The last failed run shows until a round starts after it.
	last, err := scanWork(tx.QueryRow(ctx, `SELECT `+workCols+` FROM agent_work w WHERE w.review_id = $1 AND w.status = 'failed'
		AND w.finished_at > coalesce((SELECT max(started_at) FROM rounds WHERE review_id = $1), '-infinity') ORDER BY w.finished_at DESC LIMIT 1`, reviewID))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return nil, err
	default:
		line, err := p.FailedLine(ctx, last)
		if err != nil {
			return nil, err
		}
		lines = append(lines, "**Last:** "+line)
	}
	return lines, nil
}

func (p *Publisher) works(ctx context.Context, tx pgx.Tx, reviewID uuid.UUID, status string) ([]WorkRun, error) {
	rows, err := tx.Query(ctx, `SELECT `+workCols+` FROM agent_work w WHERE w.review_id = $1 AND w.status = $2 ORDER BY w.created_at`, reviewID, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkRun
	for rows.Next() {
		w, err := scanWork(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// commitsOf decodes rounds.commits.
func commitsOf(raw []byte) *Commits {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var c Commits
	if json.Unmarshal(raw, &c) != nil {
		return nil
	}
	return &c
}
