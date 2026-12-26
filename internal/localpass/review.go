package localpass

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Review runs the review commands in one working tree.
type Review struct {
	Git    Git
	Client *Client
	Login  string
	Out    io.Writer
	// Repository overrides the repository of the remote origin.
	Repository string
	// Poll is the wait between two reads of a result; 0 means 5 seconds.
	Poll time.Duration
}

// state is what the CLI keeps in the git directory of a working tree: the
// newest early review of the branch.
type state struct {
	Early *earlyState `json:"early,omitempty"`
}

type earlyState struct {
	ID         string    `json:"id"`
	Repository string    `json:"repository"`
	Branch     string    `json:"branch"`
	BaseRef    string    `json:"base_ref"`
	Base       string    `json:"base"`
	Tree       string    `json:"tree"`
	At         time.Time `json:"at"`
}

func (r *Review) dir(ctx context.Context) (string, error) {
	g, err := r.Git.GitDir(ctx)
	if err != nil {
		return "", err
	}
	return filepath.Join(g, "sayso"), nil
}

func (r *Review) loadState(ctx context.Context) (state, error) {
	var s state
	d, err := r.dir(ctx)
	if err != nil {
		return s, err
	}
	b, err := os.ReadFile(filepath.Join(d, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

func (r *Review) saveState(ctx context.Context, s state) error {
	d, err := r.dir(ctx)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(d, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(d, "state.json"), b, 0o600)
}

// target is the repository, branch and base of the working tree.
type target struct {
	repo, branch string
	info         Branch
	base         string
}

func (r *Review) target(ctx context.Context) (target, error) {
	var t target
	var err error
	t.repo = r.Repository
	if t.repo == "" {
		if t.repo, err = r.Git.Repository(ctx); err != nil {
			return t, err
		}
	}
	if t.branch, err = r.Git.Branch(ctx); err != nil {
		return t, err
	}
	if t.info, err = r.Client.Branch(ctx, t.repo, t.branch); err != nil {
		return t, err
	}
	t.repo = t.info.Repository
	if t.base, err = r.Git.MergeBase(ctx, t.info.BaseRef); err != nil {
		return t, err
	}
	return t, nil
}

func (r *Review) printf(format string, a ...any) { _, _ = fmt.Fprintf(r.Out, format, a...) }

// Local writes the local pack into the git directory and prints a summary.
func (r *Review) Local(ctx context.Context) error {
	t, err := r.target(ctx)
	if err != nil {
		return err
	}
	d, err := r.dir(ctx)
	if err != nil {
		return err
	}
	packDir := filepath.Join(d, "pack")
	var cached *Pack
	if b, err := os.ReadFile(filepath.Join(packDir, "pack.json")); err == nil {
		var p Pack
		if json.Unmarshal(b, &p) == nil && p.Repository == t.repo && p.BaseSHA == t.base && p.PullRequest == t.info.PullRequest {
			cached = &p
		}
	}
	etag := ""
	if cached != nil {
		etag = cached.SHA256
	}
	p, changed, err := r.Client.Pack(ctx, t.repo, t.base, t.info.PullRequest, etag)
	var apiErr *APIError
	switch {
	case err != nil && cached != nil && !errors.As(err, &apiErr):
		r.printf("Warning: the instance did not answer (%v). The pack below is the cached copy.\n\n", err)
		p, changed = cached, false
	case err != nil:
		return err
	case !changed:
		p = cached
	}
	if err := writePack(packDir, p); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(packDir, "candidates.md"))

	r.printf("Local pack of %s: %s\n", p.Repository, packDir)
	if changed {
		r.printf("The pack changed since the last local pass.\n")
	} else {
		r.printf("The pack is the same as for the last local pass.\n")
	}
	r.printf("\nBase commit: %s (merge base with origin/%s)\n", p.BaseSHA, t.info.BaseRef)
	if p.PullRequest > 0 {
		r.printf("Pull request: #%d. ledger.md has its %d findings.\n", p.PullRequest, len(p.Ledger))
	} else {
		r.printf("Pull request: none yet. The ledger is empty.\n")
	}
	r.printf("Mode: %s\n", p.Mode)
	exec := "off: read the code, and do not run commands or write files"
	if p.Execution {
		exec = "on: you can write tests in .sayso-tests/ and run them"
	}
	r.printf("Execution: %s\n", exec)
	if len(p.Ignore) > 0 {
		r.printf("Ignore paths: %s\n", strings.Join(p.Ignore, ", "))
	}
	if p.ChallengeMinSeverity != "" {
		r.printf("Challenge minimum severity: %s\n", p.ChallengeMinSeverity)
	}
	if !p.Block {
		r.printf("Findings never block in this repository.\n")
	}
	r.printf("Review skill: %s %s", p.Skill.Source, p.Skill.Name)
	if p.Skill.Version != "" {
		r.printf(" version %s", p.Skill.Version)
	}
	r.printf("\nVersions: contract %s, global guidance %s, repository guidance %s\n", p.ContractVersion, orNone(p.GlobalVersion), orNone(p.RepositoryVersion))
	for _, w := range p.Warnings {
		r.printf("Warning: %s\n", w)
	}
	r.printf("\nFiles: sweep.md, challenge.md, ledger.md, skill/. Write the candidates to %s.\n", filepath.Join(packDir, "candidates.md"))
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// writePack replaces the pack folder with the files of p.
func writePack(dir string, p *Pack) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "skill"), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	files := map[string][]byte{"pack.json": raw, "ledger.md": []byte(ledgerText(p))}
	for _, stage := range []string{"sweep", "challenge"} {
		s, ok := p.Stages[stage]
		if !ok {
			return fmt.Errorf("the pack has no %s stage: update the Sayso instance", stage)
		}
		files[stage+".md"] = []byte(s.Text + "\n")
	}
	for name, text := range p.Skill.Files {
		clean := path.Clean(name)
		if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
			return fmt.Errorf("the skill file %q leaves the skill folder", name)
		}
		files[path.Join("skill", clean)] = []byte(text)
	}
	for name, b := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func ledgerText(p *Pack) string {
	var b strings.Builder
	if p.PullRequest == 0 {
		b.WriteString("# Ledger\n\nThe branch has no open pull request. The ledger is empty.\n")
		return b.String()
	}
	fmt.Fprintf(&b, "# Ledger of pull request #%d\n\n", p.PullRequest)
	if len(p.Ledger) == 0 {
		b.WriteString("The ledger is empty.\n")
		return b.String()
	}
	b.WriteString("A finding with the status dismissed, conceded, withdrawn or resolved_by_human was answered by a person or by Sayso. Do not raise it again.\n")
	for _, f := range p.Ledger {
		fmt.Fprintf(&b, "\n## %s: %s\n\n- status: %s\n- severity: %s\n- category: %s\n- location: %s:%d-%d\n", f.ID, f.Title, f.Status, f.Severity, f.Category, f.Path, f.StartLine, f.EndLine)
		if f.PreExisting {
			b.WriteString("- pre_existing: yes\n")
		}
		if body := strings.TrimSpace(f.Body); body != "" {
			b.WriteString("\n" + body + "\n")
		}
	}
	return b.String()
}

// Early starts an early review of the working tree and returns at once.
func (r *Review) Early(ctx context.Context, title string) error {
	t, err := r.target(ctx)
	if err != nil {
		return err
	}
	if t.info.Mode != "comment" && t.info.Mode != "gate" {
		return fmt.Errorf("the mode of %s is %s: Sayso reviews a patch early only in comment or gate mode", t.repo, t.info.Mode)
	}
	snap, err := r.Git.Snapshot(ctx, t.base)
	if err != nil {
		return err
	}
	if len(snap.Patch) == 0 {
		return fmt.Errorf("the working tree has no change against origin/%s", t.info.BaseRef)
	}
	st, err := r.loadState(ctx)
	if err != nil {
		return err
	}
	var previous string
	if e := st.Early; e != nil && e.Repository == t.repo && e.Branch == t.branch {
		if e.Base == t.base && e.Tree == snap.Tree {
			r.printf("Early review %s already covers this tree. Run sayso review status to see its state.\n", e.ID)
			return nil
		}
		previous = e.ID
	}
	if title == "" {
		if title = r.Git.Subject(ctx, t.base); title == "" {
			title = t.branch
		}
		if title == "" {
			title = "Local change"
		}
	}
	sum := sha256.Sum256(snap.Patch)
	key := sha256.Sum256([]byte(strings.Join([]string{r.Login, t.repo, t.branch, t.base, snap.Tree, previous}, "\x00")))
	id, status, err := r.Client.RequestEarly(ctx, "local/"+hex.EncodeToString(key[:16]), EarlyRequest{
		Repository: t.repo, BaseSHA: t.base, TreeSHA: snap.Tree, Patch: snap.Patch, PatchSHA256: hex.EncodeToString(sum[:]),
		Title: title, PreviousID: previous, Branch: t.branch,
	})
	if err != nil {
		return err
	}
	st.Early = &earlyState{ID: id, Repository: t.repo, Branch: t.branch, BaseRef: t.info.BaseRef, Base: t.base, Tree: snap.Tree, At: time.Now().UTC()}
	if err := r.saveState(ctx, st); err != nil {
		return err
	}
	r.printf("Early review %s is %s.\n", id, status)
	if previous != "" {
		r.printf("It replaces early review %s.\n", previous)
	}
	if t.info.PullRequest > 0 {
		r.printf("It starts from the ledger of pull request #%d.\n", t.info.PullRequest)
	}
	r.printf("Do not wait for it. Do not change files now: after a change, run sayso review --early again.\n")
	r.printf("A push is safe now. Commit all files of the working tree. Run sayso review status to see the state.\n")
	return nil
}

var terminal = map[string]bool{"done": true, "failed": true, "cancelled": true, "budget_exceeded": true, "skipped": true}

// Status prints the state of the newest early review of the branch and
// whether a push reuses it. With wait, it waits for the result.
func (r *Review) Status(ctx context.Context, wait bool) error {
	st, err := r.loadState(ctx)
	if err != nil {
		return err
	}
	branch, err := r.Git.Branch(ctx)
	if err != nil {
		return err
	}
	e := st.Early
	if e == nil || e.Branch != branch {
		return errors.New("this branch has no early review: run sayso review --early")
	}
	same := false
	if mb, err := r.Git.line(ctx, "merge-base", "HEAD", "origin/"+e.BaseRef); err == nil && mb == e.Base {
		snap, err := r.Git.Snapshot(ctx, e.Base)
		if err != nil {
			return err
		}
		same = snap.Tree == e.Tree
	}
	res, err := r.Client.Early(ctx, e.ID)
	if err != nil {
		return err
	}
	poll := r.Poll
	if poll == 0 {
		poll = 5 * time.Second
	}
	for wait && !terminal[res.Status] {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
		if res, err = r.Client.Early(ctx, e.ID); err != nil {
			return err
		}
	}
	r.printResult(res)
	r.printf("\n")
	switch {
	case !same:
		r.printf("The tree changed, a push gets a normal round. Run sayso review --early again to review the new tree early.\n")
	case res.Status == "queued" || res.Status == "running" || res.Status == "publishing":
		r.printf("A push now reuses the running early review. The pull request gets its result, with no second round.\n")
	case res.Status == "done" && res.Posted != nil:
		r.printf("Sayso posted this result on pull request #%d.\n", res.Posted.PullRequest)
	case res.Status == "done":
		r.printf("A push now reuses this result. The pull request gets it, with no second round.\n")
	default:
		r.printf("The early review has no result, so a push gets a normal round.\n")
	}
	return nil
}

func (r *Review) printResult(res Result) {
	r.printf("Early review %s: %s", res.ID, res.Status)
	if res.WaitsFor != "" {
		r.printf(" (waits for %s)", res.WaitsFor)
	}
	r.printf("\n")
	if res.Reason != "" {
		r.printf("Reason: %s\n", res.Reason)
	}
	if res.RoundURL != "" {
		r.printf("Round: %s\n", res.RoundURL)
	}
	if res.Status != "done" {
		return
	}
	r.printf("Verdict: %s. Risk: %s.\n", res.Verdict, res.Risk)
	open := []Finding{}
	for _, f := range res.Findings {
		if f.Status == "open" {
			open = append(open, f)
		}
	}
	sort.SliceStable(open, func(i, j int) bool { return severityRank[open[i].Severity] < severityRank[open[j].Severity] })
	if len(open) == 0 {
		r.printf("No open findings.\n")
		return
	}
	r.printf("\nOpen findings:\n")
	for _, f := range open {
		flags := ""
		if f.Blocking {
			flags += ", blocking"
		}
		if f.PreExisting {
			flags += ", pre-existing"
		}
		r.printf("\n%s [%s%s] %s:%d-%d %s\n", f.ID, f.Severity, flags, f.Path, f.StartLine, f.EndLine, f.Title)
		if body := strings.TrimSpace(f.Body); body != "" {
			r.printf("%s\n", indent(body))
		}
	}
}

var severityRank = map[string]int{"blocker": 0, "major": 1, "minor": 2, "nit": 3}

func indent(s string) string {
	return "  " + strings.ReplaceAll(s, "\n", "\n  ")
}
