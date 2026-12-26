# AGENTS.md

## What this is
Sayso is a self-hosted GitHub pull request reviewer that runs an agent with skills and MCP tools against the whole repository and posts a verdict, a risk level and targeted comments.
One Go binary serves the api, worker and relay roles, and a separate agent image runs the Node agent runtime.

## Run
- `just build` builds the binary into bin/. `just` lists all recipes.
- bin/sayso serve needs SAYSO_DATABASE_URL, SAYSO_SECRET_KEY and a Temporal server. Migrations run at start.

## Test
- `just check` is the gate. It runs the same recipes as `just ci`, which public CI runs. It needs Docker.
- `just test` runs the unit and integration tests against PostgreSQL and Temporal testcontainers.
- `checks/agents-md.sh` checks this file.

## Stack rules
- The repository is public. Specs, the build prompt, the ledger and decisions live in the private build directory, .build, which is its own git repository. A clone without it still builds.
- Never name a private file in a commit, a PR or a tracked file.
- Tracked files and commit messages contain no employer names, internal hostnames, people or real data. Test data uses only the synthetic acme fixtures.
- Workflows run on Temporal. PostgreSQL is the only application datastore, and workflow payloads hold IDs only.
- The UI tooling uses Bun. The agent runtime uses Node 22.
- Take UI components from shadcn into `ui/src/components/ui` and restyle them with the classes in `ui/DESIGN.md`. Write a component from scratch only when shadcn has none.
- The page CSP allows a style element only with the nonce of that page. Never add 'unsafe-inline'.
- The agent process never holds a model key, a GitHub write token or an MCP credential. It reaches models and MCP servers only through the API proxies with a run token.
- Sayso never submits APPROVE or REQUEST_CHANGES, never merges, and never pushes to a branch it did not create.
- Licence is MIT. Add no GPL, AGPL, SSPL or BSL dependency.
- Keep code readable and maintainable. Do not comment a function whose name and signature already say what it does.
- Write docs, UI copy, bot comments and commit messages in ASD-STE100 style.

## Domain words
- review: the long-lived record and workflow of one pull request.
- round: one review of one head commit, with one agent run. Avoid: job.
- agent run: one execution of the agent runtime in a runner. Avoid: bot run.
- stage: one agent session inside an agent run.
- hypothesis: one suspected bug that the plan stage lists, with the files to read and the reason. Avoid: suspect, lead.
- plan stage: the stage that lists the hypotheses of a round. Avoid: planner.
- probe: a stage that checks one hypothesis. Avoid: worker, sub-agent.
- sweep: the free-form review stage that runs with the probes. Avoid: catch-all.
- ledger stage: the stage that checks every open finding of the ledger. Avoid: ledger check.
- reminder: the one follow-up prompt that a stage gets in the same session when it ends without its required tool calls. Avoid: nudge, retry.
- finding: one issue the agent reports, with severity, location and evidence.
- pre-existing finding: a finding whose bug exists at the base commit and that the pull request did not introduce. Avoid: legacy finding, old bug.
- ledger: all findings of a review with their status history.
- verdict: the outcome of a round, published as a check run.
- risk: the risk level of a change, with reasons.
- provider: a model endpoint with API type, base URL, key and headers.
- profile: a named model choice for a stage, an ordered list of provider and model targets with parameters.
- steering signal: a human action that shows the agent was wrong or incomplete.
- mode: the per-repository setting that controls what Sayso publishes.
- local pass: the review that a developer's coding agent runs on the developer's machine with the local pack: a sweep, then a challenge in a fresh subagent. Avoid: local review, pre-review, dry run.
- local pack: the rules of the instance for one repository that the local pass reads: the contract, the guidance layers, the review skill, the effective .sayso.yml and the ledger of the open pull request. Avoid: bundle, export, config dump.
- personal token: a token that belongs to one user and has that user's repository access, used by the sayso CLI. Avoid: user key, PAT, API key.
