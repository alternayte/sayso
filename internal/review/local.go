package review

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alternayte/sayso/internal/guidance"
	"github.com/alternayte/sayso/internal/repos"
	"github.com/alternayte/sayso/internal/runner"
	builtinskill "github.com/alternayte/sayso/skills"
)

// LocalBranchBody tells the CLI what to review a branch against.
type LocalBranchBody struct {
	Repository    string `json:"repository"`
	Mode          string `json:"mode"`
	DefaultBranch string `json:"default_branch"`
	PullRequest   int    `json:"pull_request,omitempty" doc:"The open pull request of the branch"`
	BaseRef       string `json:"base_ref" doc:"The base branch of the open pull request, else the default branch"`
}

// LocalStage is the assembled prompt of one stage of the local pass.
type LocalStage struct {
	Text   string `json:"text"`
	SHA256 string `json:"sha256"`
}

// LocalSkill is the resolved review skill of the base commit.
type LocalSkill struct {
	Source  string            `json:"source" enum:"repository,skael,builtin"`
	Name    string            `json:"name"`
	Version string            `json:"version,omitempty"`
	Commit  string            `json:"commit,omitempty"`
	Path    string            `json:"path,omitempty"`
	Files   map[string]string `json:"files" doc:"The files of the skill folder by relative path. A repository skill has only SKILL.md: the other files are at the base commit."`
}

// LocalFinding is one entry of the ledger of the open pull request.
type LocalFinding struct {
	ID          string `json:"id" doc:"S-<n>"`
	Status      string `json:"status"`
	Severity    string `json:"severity"`
	Category    string `json:"category"`
	Title       string `json:"title"`
	Body        string `json:"body"`
	Path        string `json:"path"`
	StartLine   int    `json:"start_line"`
	EndLine     int    `json:"end_line"`
	PreExisting bool   `json:"pre_existing"`
}

// LocalPack is what the local pass of a coding agent reads: the prompts of
// the sweep and the challenge, as a round assembles them, the effective
// settings of the base commit and the ledger of the open pull request.
type LocalPack struct {
	Repository           string                `json:"repository"`
	Mode                 string                `json:"mode"`
	BaseSHA              string                `json:"base_sha"`
	PullRequest          int                   `json:"pull_request,omitempty"`
	ContractVersion      string                `json:"contract_version"`
	GlobalVersion        string                `json:"global_version,omitempty"`
	RepositoryVersion    string                `json:"repository_version,omitempty"`
	Execution            bool                  `json:"execution"`
	ChallengeMinSeverity string                `json:"challenge_min_severity,omitempty"`
	Ignore               []string              `json:"ignore"`
	Nits                 string                `json:"nits"`
	Block                bool                  `json:"block"`
	Skill                LocalSkill            `json:"skill"`
	Stages               map[string]LocalStage `json:"stages" doc:"sweep and challenge"`
	Ledger               []LocalFinding        `json:"ledger"`
	Warnings             []string              `json:"warnings"`
	SHA256               string                `json:"sha256" doc:"The SHA-256 of the pack without this field. The ETag of the response."`
}

// localRepo finds a repository that the caller may read and refuses one in
// off mode.
func (a *ServiceAPI) localRepo(ctx context.Context, full string) (repos.Repository, error) {
	_, mode, err := a.repository(ctx, full)
	if err != nil {
		return repos.Repository{}, err
	}
	repo, err := repos.New(a.Pool).ByFullName(ctx, full)
	if err != nil {
		return repos.Repository{}, err
	}
	if mode == "off" {
		return repo, huma.Error422UnprocessableEntity("Sayso is off for " + repo.FullName + ": a maintainer sets the mode on the repository page")
	}
	return repo, nil
}

// openPull returns the open pull request of a branch of the repository
// itself, with its base branch, or 0.
func (a *ServiceAPI) openPull(ctx context.Context, repo repos.Repository, branch string) (int, string, error) {
	if branch == "" {
		return 0, "", nil
	}
	rows, err := a.Pool.Query(ctx, `SELECT pr_number FROM reviews WHERE repository_id = $1 AND kind = 'pull' AND state IN ('open', 'paused') AND head_ref = $2
		ORDER BY created_at DESC`, repo.ID, branch)
	if err != nil {
		return 0, "", err
	}
	numbers, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil || len(numbers) == 0 {
		return 0, "", err
	}
	gh, err := a.Activities.GitHub(ctx, repo.InstallationID, repo.FullName)
	if err != nil {
		return 0, "", err
	}
	// A fork can have a branch with the same name: only a head in the
	// repository itself counts.
	for _, n := range numbers {
		pr, err := gh.Client.GetPull(ctx, gh.Token, gh.Inst, repo.FullName, n)
		if err != nil {
			return 0, "", err
		}
		if pr.State == "open" && pr.Head.Repo != nil && pr.Head.Repo.ID == repo.GithubID {
			return n, pr.Base.Ref, nil
		}
	}
	return 0, "", nil
}

func (a *ServiceAPI) localBranch(ctx context.Context, full, branch string) (LocalBranchBody, error) {
	repo, err := a.localRepo(ctx, full)
	if err != nil {
		return LocalBranchBody{}, err
	}
	out := LocalBranchBody{Repository: repo.FullName, Mode: repo.Mode, DefaultBranch: repo.DefaultBranch, BaseRef: repo.DefaultBranch}
	n, base, err := a.openPull(ctx, repo, branch)
	if err != nil {
		return out, err
	}
	if n > 0 {
		out.PullRequest, out.BaseRef = n, base
	}
	return out, nil
}

func (a *ServiceAPI) localPack(ctx context.Context, full, base string, pull int) (LocalPack, error) {
	repo, err := a.localRepo(ctx, full)
	if err != nil {
		return LocalPack{}, err
	}
	act := a.Activities
	gh, err := act.GitHub(ctx, repo.InstallationID, repo.FullName)
	if err != nil {
		return LocalPack{}, err
	}
	// The rules come from the base commit, as for a round: a change cannot
	// change the rules of its own review.
	if _, err := gh.Client.GetCommit(ctx, gh.Token, gh.Inst, repo.FullName, base); err != nil {
		return LocalPack{}, huma.Error422UnprocessableEntity("the base commit " + base + " is not on GitHub: push the base branch first")
	}
	eff, skill, sk, err := act.repoConfig(ctx, gh, repo, base)
	if err != nil {
		return LocalPack{}, err
	}
	pack := LocalPack{Repository: repo.FullName, Mode: repo.Mode, BaseSHA: base, ContractVersion: guidance.ContractVersion(), Execution: eff.Execution,
		ChallengeMinSeverity: eff.ChallengeMin, Ignore: eff.Ignore, Nits: eff.Nits, Block: eff.Block, Warnings: append([]string{}, eff.Warnings...),
		Stages: map[string]LocalStage{}, Ledger: []LocalFinding{}}
	if pack.Ignore == nil {
		pack.Ignore = []string{}
	}
	ls := LocalSkill{Source: skill.Source, Name: skill.Name, Version: skill.Version, Commit: skill.Commit, Path: skill.Path, Files: skill.Files}
	switch skill.Source {
	case "repository":
		b, _, err := act.reader(gh, repo.FullName)(ctx, skill.Path, base)
		if err != nil {
			return LocalPack{}, err
		}
		ls.Files = map[string]string{"SKILL.md": string(b)}
	case "skael":
		files, version, err := act.Skills.PullSkael(ctx, sk)
		if err != nil {
			// A run falls back to the built-in skill when the pull fails, and
			// so does the local pass.
			pack.Warnings = append(pack.Warnings, "The Skael pull failed, so the pack has the built-in skill: "+err.Error())
			ls.Source, ls.Name = "builtin", builtinskill.BuiltinName
		} else {
			ls.Files, ls.Version = files, version
		}
	}
	pack.Skill = ls
	global, err := act.Guidance.Layer(ctx, nil)
	if err != nil {
		return LocalPack{}, err
	}
	repoLayer, err := act.Guidance.Layer(ctx, &repo.ID)
	if err != nil {
		return LocalPack{}, err
	}
	pack.GlobalVersion, pack.RepositoryVersion = global.Version, repoLayer.Version
	prompts := runner.Prompts{Global: global, Repository: repoLayer, File: runner.PromptLayer{Version: base, Text: eff.Instructions}}
	for _, stage := range []string{"sweep", "challenge"} {
		as := guidance.Assemble(prompts, eff.Instructions, eff.Execution, stage, ls.Files["SKILL.md"])
		pack.Stages[stage] = LocalStage{Text: as.Text, SHA256: as.SHA256}
	}
	if pull > 0 {
		var reviewID uuid.UUID
		err := a.Pool.QueryRow(ctx, `SELECT id FROM reviews WHERE repository_id = $1 AND pr_number = $2 AND kind = 'pull'`, repo.ID, pull).Scan(&reviewID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return LocalPack{}, err
		}
		if err == nil {
			pack.PullRequest = pull
			rows, err := a.Pool.Query(ctx, `SELECT 'S-' || seq, status, severity, category, title, body, path, start_line, end_line, pre_existing
				FROM findings WHERE review_id = $1 ORDER BY seq`, reviewID)
			if err != nil {
				return LocalPack{}, err
			}
			if pack.Ledger, err = pgx.CollectRows(rows, pgx.RowToStructByPos[LocalFinding]); err != nil {
				return LocalPack{}, err
			}
		}
	}
	sort.Strings(pack.Warnings)
	b, err := json.Marshal(pack)
	if err != nil {
		return LocalPack{}, err
	}
	sum := sha256.Sum256(b)
	pack.SHA256 = hex.EncodeToString(sum[:])
	return pack, nil
}

// RegisterLocal adds the operations of the local pass: the branch lookup
// and the local pack.
func (a *ServiceAPI) RegisterLocal(api huma.API, view map[string]any) {
	tags := []string{"local pass"}
	huma.Register(api, huma.Operation{OperationID: "get-local-branch", Method: http.MethodGet, Path: "/local/branch", Tags: tags, Metadata: view,
		Summary: "Read what to review a branch against", Description: "Returns the mode, the open pull request of the branch and its base branch."},
		func(ctx context.Context, in *struct {
			Repository string `query:"repository" required:"true" doc:"owner/name"`
			Branch     string `query:"branch" maxLength:"255"`
		}) (*struct{ Body LocalBranchBody }, error) {
			out, err := a.localBranch(ctx, in.Repository, in.Branch)
			return &struct{ Body LocalBranchBody }{out}, err
		})
	huma.Register(api, huma.Operation{OperationID: "get-local-pack", Method: http.MethodGet, Path: "/local/pack", Tags: tags, Metadata: view,
		Summary: "Read the local pack", Description: "Returns the rules of the instance for one repository at a base commit. With If-None-Match and the same pack, the answer is 304."},
		func(ctx context.Context, in *struct {
			Repository  string `query:"repository" required:"true" doc:"owner/name"`
			Base        string `query:"base" required:"true" pattern:"^[0-9a-f]{40}$" doc:"The merge base of the change"`
			PullRequest int    `query:"pull_request" minimum:"0" doc:"The open pull request whose ledger the pack holds"`
			IfNoneMatch string `header:"If-None-Match"`
		}) (*struct {
			ETag string `header:"ETag"`
			Body LocalPack
		}, error) {
			pack, err := a.localPack(ctx, in.Repository, in.Base, in.PullRequest)
			if err != nil {
				return nil, err
			}
			etag := `"` + pack.SHA256 + `"`
			if strings.TrimSpace(in.IfNoneMatch) == etag {
				return nil, huma.Status304NotModified()
			}
			return &struct {
				ETag string `header:"ETag"`
				Body LocalPack
			}{etag, pack}, nil
		})
}
