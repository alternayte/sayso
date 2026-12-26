package runner

// The runner protocol (Appendix B). The worker stores a Spec without
// credentials when it creates a run. GET /spec adds the clone token, the
// model and MCP proxy entries and the Skael agent key.

// Stages of an agent run (§8.7).
const (
	StageReview    = "review"
	StageChallenge = "challenge"
	StageReply     = "reply"
	StageFix       = "fix"
	// StageFixCheck challenges each fix against the patched tree.
	StageFixCheck = "fix_check"
	// The review of a round runs as a plan stage, then probes, a sweep and
	// a ledger stage in parallel (fast review spec). They use the review
	// profile.
	StagePlan   = "plan"
	StageProbe  = "probe"
	StageSweep  = "sweep"
	StageLedger = "ledger"
)

// Spec is everything the agent runtime needs for one run.
type Spec struct {
	RunID      string         `json:"run_id"`
	Kind       string         `json:"kind" enum:"round,reply,fix,noop"`
	Stages     []string       `json:"stages"`
	Repository SpecRepository `json:"repository"`
	BaseSHA    string         `json:"base_sha"`
	HeadSHA    string         `json:"head_sha"`
	// PreviousHeadSHA is the head of the last completed round of the
	// review. The plan stage focuses on the commits after it.
	PreviousHeadSHA string            `json:"previous_head_sha,omitempty"`
	PullRequest     SpecPullRequest   `json:"pull_request"`
	Ledger          []LedgerEntry     `json:"ledger"`
	Overlay         Overlay           `json:"overlay"`
	Skill           Skill             `json:"skill"`
	Skael           *Skael            `json:"skael,omitempty"`
	Profiles        map[string]string `json:"profiles" doc:"Profile of each stage."`
	Models          []SpecModel       `json:"models" doc:"Targets of the profiles, in fallback order per profile."`
	MCP             []SpecMCP         `json:"mcp"`
	Extensions      []SpecExtension   `json:"extensions"`
	Feeds           []SpecFeed        `json:"feeds"`
	Limits          Limits            `json:"limits"`
	Prompts         Prompts           `json:"prompts"`
	Execution       bool              `json:"execution" doc:"False: no stage may run a command or write a file (SI-21)."`
	Reply           *ReplyInput       `json:"reply,omitempty"`
	Fix             *FixInput         `json:"fix,omitempty"`
	// EarlyReview is set for a round on a patch that has no pull request
	// yet. HeadSHA is then empty: the run builds the head from the base and
	// the patch (issue #40).
	EarlyReview *SpecEarlyReview `json:"early_review,omitempty"`
}

// SpecEarlyReview is the patch of an early review. The run reads it from
// GET /patches/head, applies it to the base before any stage, restore or
// setup step, and fails when the tree of the result is not TreeSHA.
type SpecEarlyReview struct {
	TreeSHA string `json:"tree_sha"`
	// Previous: GET /patches/previous holds the patch of the earlier
	// attempt. The plan stage then focuses on the change from it.
	Previous bool `json:"previous"`
}

type SpecRepository struct {
	FullName      string `json:"full_name"`
	CloneURL      string `json:"clone_url"`
	DefaultBranch string `json:"default_branch"`
	// Token is a read-only installation token for this repository only.
	// The API mints it for each spec request and never stores it.
	Token string `json:"token,omitempty"`
}

type SpecPullRequest struct {
	Number       int      `json:"number"`
	Title        string   `json:"title"`
	Body         string   `json:"body"`
	Labels       []string `json:"labels"`
	Author       string   `json:"author"`
	DiffStat     string   `json:"diff_stat"`
	ChangedFiles []string `json:"changed_files"`
}

// LedgerEntry is one finding of the review that the agent must check.
type LedgerEntry struct {
	ID             string `json:"id" doc:"S-<seq>"`
	Severity       string `json:"severity"`
	Category       string `json:"category"`
	Title          string `json:"title"`
	Body           string `json:"body,omitempty" doc:"What is wrong, as the finding says it."`
	Evidence       string `json:"evidence,omitempty" doc:"The evidence at the commit where the finding was raised."`
	Path           string `json:"path"`
	StartLine      int    `json:"start_line"`
	EndLine        int    `json:"end_line"`
	Status         string `json:"status"`
	LastHumanReply string `json:"last_human_reply,omitempty"`
	// LastAppReply is the last reply of another GitHub App in the thread,
	// for example the coding agent that wrote the change. It is a claim
	// for the agent to check against the code, not evidence.
	LastAppReply   string `json:"last_app_reply,omitempty"`
	LastAppReplyBy string `json:"last_app_reply_by,omitempty"`
}

// Overlay is the effective .sayso.yml of the base commit (Appendix E).
type Overlay struct {
	Instructions      string   `json:"instructions,omitempty"`
	Ignore            []string `json:"ignore,omitempty"`
	Nits              string   `json:"nits,omitempty"`
	Block             bool     `json:"block"`
	Toolchain         string   `json:"toolchain" enum:"auto,none"`
	Restore           string   `json:"restore" enum:"auto,none"`
	Setup             []string `json:"setup,omitempty"`
	MaxInlineComments int      `json:"max_inline_comments,omitempty"`
}

// Skill is the resolved review skill (§8.4).
type Skill struct {
	Source  string `json:"source" enum:"repository,skael,builtin"`
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Commit  string `json:"commit,omitempty"`
	// Path of the skill file in /work/base for source repository.
	Path string `json:"path,omitempty"`
	// Files of the skill folder for source builtin, by relative path.
	Files map[string]string `json:"files,omitempty"`
}

// Skael is the Skael set of a run (§14.1).
type Skael struct {
	URL       string `json:"url"`
	AgentKey  string `json:"agent_key,omitempty"`
	Set       string `json:"set"`
	SkillName string `json:"skill_name"`
	Hook      bool   `json:"hook"`
	// ExternalRunID is the round ID. The runtime reports activations under it.
	ExternalRunID string `json:"external_run_id,omitempty"`
}

// SpecModel is one model target as pi needs it. BaseURL is the model proxy.
type SpecModel struct {
	Profile       string         `json:"profile"`
	Provider      string         `json:"provider"`
	Model         string         `json:"model"`
	API           string         `json:"api,omitempty"`
	BaseURL       string         `json:"base_url,omitempty"`
	Compat        map[string]any `json:"compat,omitempty"`
	ContextWindow int            `json:"context_window,omitempty"`
	MaxTokens     int            `json:"max_tokens,omitempty"`
	Reasoning     string         `json:"reasoning,omitempty"`
	Temperature   *float64       `json:"temperature,omitempty"`
}

// SpecMCP is one MCP server through the MCP proxy.
type SpecMCP struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
}

// SpecExtension is one enabled pi extension.
type SpecExtension struct {
	Name    string            `json:"name"`
	Package string            `json:"package"`
	Env     map[string]string `json:"env,omitempty"`
}

// SpecFeed is one package feed of a run (§8.11). URL is the package proxy,
// except in inject mode, where the credential reaches the run.
type SpecFeed struct {
	Name       string   `json:"name"`
	Kind       string   `json:"kind" enum:"npm,nuget,pypi,maven,goproxy,github"`
	Mode       string   `json:"mode" enum:"proxy,inject"`
	URL        string   `json:"url"`
	MatchURLs  []string `json:"match_urls"`
	Repos      []string `json:"repos"`
	Credential string   `json:"credential,omitempty"`
	Username   string   `json:"username,omitempty"`
	AuthStyle  string   `json:"auth_style,omitempty"`
}

// Limits of a run (§8.8).
type Limits struct {
	MaxFindings          int    `json:"max_findings"`
	MaxToolCallsPerStage int    `json:"max_tool_calls_per_stage"`
	TimeoutSeconds       int    `json:"timeout_seconds"`
	SetupTimeoutSeconds  int    `json:"setup_timeout_seconds"`
	ChallengeMinSeverity string `json:"challenge_min_severity" enum:"blocker,major,minor,nit"`
	MaxParallelSessions  int    `json:"max_parallel_sessions" doc:"Most stage sessions of a run that run at the same time."`
}

// Prompts are the guidance layers of §8.9. The contract layer is part of
// the runtime.
type Prompts struct {
	Global     PromptLayer `json:"global"`
	Repository PromptLayer `json:"repository"`
	File       PromptLayer `json:"file"`
}

// PromptLayer is one guidance text with its version or commit.
type PromptLayer struct {
	Version string `json:"version,omitempty"`
	Text    string `json:"text,omitempty"`
}

// ReplyInput is the input of a reply run.
type ReplyInput struct {
	Finding LedgerEntry `json:"finding"`
	Thread  []Comment   `json:"thread"`
	Diff    string      `json:"diff"`
	Action  string      `json:"action,omitempty" enum:",clarify"`
}

// FixInput is the input of a fix run: one or more findings, in the order
// of their commits.
type FixInput struct {
	Findings []FixTarget `json:"findings" minItems:"1"`
}

// FixTarget is one finding of a fix run with its thread.
type FixTarget struct {
	Finding LedgerEntry `json:"finding"`
	Thread  []Comment   `json:"thread"`
}

// Comment is one comment of a thread.
type Comment struct {
	Author string `json:"author"`
	Body   string `json:"body"`
}

// Event is one runtime event in a batch (POST /events).
type Event struct {
	Seq        int64  `json:"seq" minimum:"0" maximum:"999999999"`
	At         string `json:"at" format:"date-time"`
	Stage      string `json:"stage,omitempty"`
	Type       string `json:"type" enum:"model_turn,tool_call,mcp_call,skill_load,finding,env,pkg_summary,note,error"`
	Name       string `json:"name,omitempty"`
	Status     string `json:"status,omitempty"`
	DurationMS int    `json:"duration_ms,omitempty" minimum:"0"`
	TokensIn   int64  `json:"tokens_in,omitempty" minimum:"0"`
	TokensOut  int64  `json:"tokens_out,omitempty" minimum:"0"`
	Preview    string `json:"preview,omitempty"`
	Payload    string `json:"payload,omitempty" doc:"Base64 of gzip JSON."`
}

// Result is result.json (Appendix C).
type Result struct {
	RunID         string         `json:"run_id"`
	Kind          string         `json:"kind" enum:"round,reply,fix,noop"`
	Harness       Harness        `json:"harness"`
	SkillRef      *SkillRef      `json:"skill_ref,omitempty"`
	SkaelManifest *SkaelManifest `json:"skael_manifest,omitempty"`
	Assessment    *Assessment    `json:"assessment,omitempty"`
	Findings      []Finding      `json:"findings,omitempty"`
	LedgerUpdates []LedgerUpdate `json:"ledger_updates,omitempty"`
	Reply         *ReplyResult   `json:"reply,omitempty"`
	// Patches are the fixes that passed fix_check, in commit order. Each
	// applies to the head commit with the patches before it.
	Patches      []Patch         `json:"patches,omitempty"`
	FixResults   []FixResult     `json:"fix_results,omitempty"`
	SkillsLoaded []SkillLoaded   `json:"skills_loaded,omitempty"`
	Usage        Usage           `json:"usage"`
	PromptRef    *PromptRef      `json:"prompt_ref,omitempty"`
	Environment  []EnvironmentOK `json:"environment,omitempty"`
	// Hypotheses are the suspected bugs of the plan stage with the outcome
	// of their probes.
	Hypotheses []Hypothesis `json:"hypotheses,omitempty"`
	// ToolLimitStages are the stages that reached max_tool_calls_per_stage
	// and recorded their output in the reminder. The review can be
	// incomplete.
	ToolLimitStages []string `json:"tool_limit_stages,omitempty"`
}

type Harness struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type SkillRef struct {
	Source  string `json:"source" enum:"repository,skael,builtin"`
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	SHA256  string `json:"sha256"`
}

type SkaelManifest struct {
	Set          string       `json:"set"`
	ResolutionID string       `json:"resolution_id"`
	Skills       []SkaelSkill `json:"skills"`
}

type SkaelSkill struct {
	Name    string `json:"name"`
	Version int    `json:"version"`
	SHA256  string `json:"sha256"`
}

type Assessment struct {
	TLDR        string        `json:"tldr" maxLength:"1200"`
	Risk        string        `json:"risk" enum:"low,medium,high,critical"`
	RiskReasons []string      `json:"risk_reasons"`
	WhereToLook []WhereToLook `json:"where_to_look" maxItems:"6"`
	Impact      []Impact      `json:"impact" maxItems:"6"`
}

type WhereToLook struct {
	Target string `json:"target"`
	Why    string `json:"why"`
}

type Impact struct {
	Area string `json:"area"`
	Why  string `json:"why"`
}

type Finding struct {
	CandidateID string     `json:"candidate_id"`
	Severity    string     `json:"severity" enum:"blocker,major,minor,nit"`
	Category    string     `json:"category"`
	Title       string     `json:"title" maxLength:"100"`
	Body        string     `json:"body" maxLength:"2000"`
	Path        string     `json:"path"`
	StartLine   int        `json:"start_line" minimum:"1"`
	EndLine     int        `json:"end_line" minimum:"1"`
	Evidence    Evidence   `json:"evidence"`
	Suggestion  string     `json:"suggestion,omitempty"`
	SameAs      string     `json:"same_as,omitempty"`
	Challenge   *Challenge `json:"challenge,omitempty"`
	PreExisting bool       `json:"pre_existing,omitempty" doc:"The bug exists at the base commit; the pull request did not introduce it."`
}

type Evidence struct {
	Kind     string `json:"kind" enum:"test,trace,call_path,reasoning"`
	Detail   string `json:"detail"`
	TestPath string `json:"test_path,omitempty"`
}

type Challenge struct {
	Outcome string `json:"outcome" enum:"confirmed,refuted,downgraded,duplicate"`
	Reason  string `json:"reason"`
	// DuplicateOf is the candidate that a duplicate repeats.
	DuplicateOf string `json:"duplicate_of,omitempty"`
}

// Hypothesis is one suspected bug that the plan stage lists, and the
// outcome of its probe.
type Hypothesis struct {
	ID        string   `json:"id" doc:"H<n>"`
	Title     string   `json:"title"`
	Files     []string `json:"files"`
	Reason    string   `json:"reason"`
	Path      string   `json:"path,omitempty"`
	StartLine int      `json:"start_line,omitempty"`
	EndLine   int      `json:"end_line,omitempty"`
	Outcome   string   `json:"outcome" enum:"finding,dismissed,incomplete"`
	// Detail is the reason of a dismissal or why the probe is incomplete.
	Detail       string   `json:"detail,omitempty"`
	CandidateIDs []string `json:"candidate_ids,omitempty"`
}

type LedgerUpdate struct {
	FindingID string `json:"finding_id"`
	Status    string `json:"status" enum:"still_open,fixed,withdrawn"`
	Reason    string `json:"reason"`
	Path      string `json:"path,omitempty"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
}

type ReplyResult struct {
	FindingID string `json:"finding_id"`
	Text      string `json:"text" maxLength:"1500"`
	Action    string `json:"action" enum:"concede,hold,clarify"`
}

type Patch struct {
	FindingID   string `json:"finding_id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Diff        string `json:"diff"`
}

// FixResult is the outcome of one finding of a fix run.
type FixResult struct {
	FindingID string `json:"finding_id"`
	Status    string `json:"status" enum:"fixed,skipped,dropped"`
	Reason    string `json:"reason,omitempty"`
}

type SkillLoaded struct {
	Name    string `json:"name"`
	Version int    `json:"version,omitempty"`
	Stage   string `json:"stage"`
	// Reported is true when the runtime reported the activation to Skael during the run.
	Reported bool `json:"reported,omitempty"`
}

type Usage struct {
	TokensIn  int64 `json:"tokens_in"`
	TokensOut int64 `json:"tokens_out"`
}

// PromptRef records the prompt layers of each stage (§8.9).
type PromptRef struct {
	Contract   string            `json:"contract"`
	Global     string            `json:"global,omitempty"`
	Repository string            `json:"repository,omitempty"`
	File       string            `json:"file,omitempty"`
	Skill      string            `json:"skill"`
	Execution  bool              `json:"execution"`
	Stages     map[string]string `json:"stages" doc:"SHA-256 of the assembled prompt of each stage."`
}

// EnvironmentOK is one toolchain, restore or setup step.
type EnvironmentOK struct {
	Step   string `json:"step"`
	Status string `json:"status" enum:"ok,failed,skipped"`
	Detail string `json:"detail,omitempty"`
}

// Complete is the body of POST /complete.
type Complete struct {
	ExitStatus string  `json:"exit_status" enum:"completed,failed,incomplete_output,limit_reached,cancelled"`
	Error      string  `json:"error,omitempty"`
	Result     *Result `json:"result,omitempty"`
}

// normalize turns nil lists into empty lists, so the runtime gets the
// arrays that the schema promises.
func (s *Spec) normalize() {
	if s.Stages == nil {
		s.Stages = []string{}
	}
	if s.Ledger == nil {
		s.Ledger = []LedgerEntry{}
	}
	if s.Models == nil {
		s.Models = []SpecModel{}
	}
	if s.MCP == nil {
		s.MCP = []SpecMCP{}
	}
	if s.Extensions == nil {
		s.Extensions = []SpecExtension{}
	}
	if s.Feeds == nil {
		s.Feeds = []SpecFeed{}
	}
	if s.Profiles == nil {
		s.Profiles = map[string]string{}
	}
	if s.PullRequest.Labels == nil {
		s.PullRequest.Labels = []string{}
	}
	if s.PullRequest.ChangedFiles == nil {
		s.PullRequest.ChangedFiles = []string{}
	}
}
