# Local pass

A developer runs the Sayso review from a coding agent before a push. The aim is a pull request that gets no new findings.

1. The local pass runs on the machine of the developer, with the model of the coding agent and the rules of the Sayso instance. It has a sweep in the session of the agent and a challenge in one fresh subagent.
2. When the work is complete and the local pass is clean, the agent starts one early review on the instance and continues to work.
3. When the pushed head has the same tree as the early review, the pull request gets the stored result. Sayso starts no second round. A push is always safe, also while the early review runs.

The local pass finds less than a round: it has no plan stage, no probes, no MCP servers and no challenge profile. The early review is the full round.

## Install

Download the `sayso` binary of the release for your platform: darwin or linux, amd64 or arm64. It is the same binary as the server.

```sh
sayso login --url https://sayso.acme.test
```

1. The command opens the **Approve the CLI sign-in** page in the browser. Sign in with GitHub if the browser asks.
2. Select **Approve**. The page sends a one-time code to the CLI on `127.0.0.1`. The CLI swaps the code for a personal token.
3. The command writes the instance and the token to `~/.config/sayso/credentials.json`, readable only by you.
4. The command installs the `sayso-review` skill in `~/.claude/skills/sayso-review/` for Claude Code and in `~/.agents/skills/sayso-review/` for Codex and Cursor.

Each `sayso review` command writes the skill again when the binary has a newer version of it.

### A machine with no browser

1. Open **My tokens** in the Sayso UI. Type a name for the machine and select **Create token**.
2. Copy the token. Sayso shows it only once.
3. Set `SAYSO_URL` to the instance and `SAYSO_TOKEN` to the token. The variables win over the credentials file.

## Personal tokens

- A personal token acts as you, with your Sayso role. When you leave the organization, the token stops working at the next role check.
- A token expires after 90 days. Run `sayso login` again to get a new one.
- **My tokens** lists your tokens. Select **Revoke** to stop a token at once.
- The audit log records each new token and each revoke.
- An early review needs write permission on the repository on GitHub. The local pack needs only the `viewer` role.

## Commands

Run the commands in a working tree of the repository. The repository comes from the remote `origin`. Use `--repository owner/name` when the remote is not on GitHub.

| Command | Result |
|---|---|
| `sayso review --local` | Writes the local pack to `.git/sayso/pack/` of the working tree and prints the settings. |
| `sayso review --early` | Starts an early review of the working tree and returns at once with its ID. |
| `sayso review status` | Prints the state and the result of the early review of the branch, and whether a push reuses it. |
| `sayso review status --wait` | Waits for the result first. |

### The local pack

`sayso review --local` finds the base branch: the base of the open pull request of the branch, else the default branch. It fetches that branch from `origin` and uses the merge base with `HEAD` as the base commit. The rules come from the base commit, as for a round.

| File | Content |
|---|---|
| `sweep.md` | The prompt of the sweep stage: the contract, the global, repository and file guidance, and the review skill. |
| `challenge.md` | The prompt of the challenge stage. |
| `ledger.md` | The findings of the open pull request, with their status. |
| `skill/` | The files of the review skill. A repository skill has only `SKILL.md`. Its other files are at the base commit. |
| `pack.json` | The whole pack, with the version of each layer. |

The CLI keeps the pack. The next `sayso review --local` gets a new pack only when a version changed. When the instance does not answer, the CLI uses the kept pack and prints a warning.

In `off` mode, the CLI says that Sayso is off for the repository. The pack works in `shadow`, `comment` and `gate`.

### The early review

`sayso review --early` writes the working tree into a temporary index, with the untracked files that `.gitignore` does not exclude. It sends the patch from the base commit to that tree, the tree SHA and the branch. The real index does not change.

- With an open pull request on the branch, the early review starts from its ledger, including what people dismissed.
- A second `sayso review --early` on the same branch replaces the first one. The finding IDs stay the same.
- The same tree again starts nothing.
- Early reviews work only in `comment` and `gate` mode.

Commit all files of the working tree. Sayso posts the stored result only when the pushed tree is the same. `sayso review status` tells you one of these:

- the result of the early review
- "A push now reuses the running early review"
- "The tree changed, a push gets a normal round"

The **Early reviews** page shows each early review with the login of the person who asked for it.

## The skill

The `sayso-review` skill tells the coding agent to:

1. Run `sayso review --local`.
2. Do the sweep in its session, and write each finding to `candidates.md` in the pack folder.
3. Start one fresh subagent for the challenge. The subagent drops a finding that matches a ledger entry that a person answered.
4. Fix the kept findings and run the local pass again until it is clean.
5. Run `sayso review --early` and continue to work. A push is safe at any time.
