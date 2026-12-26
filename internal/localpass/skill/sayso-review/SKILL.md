---
name: sayso-review
description: Review the current change with the rules of the Sayso instance before a push, then start a Sayso early review. Use when the work on a branch is complete, before you push or open a pull request, in a repository that Sayso reviews, and when the user asks for a Sayso review.
---

# Sayso local pass

Sayso reviews each pull request. This skill runs the same review rules on this machine first, so that the pull request gets no new findings. The local pass has two steps: a sweep in this session, then a challenge in one fresh subagent. After a clean local pass, start one early review on the Sayso instance. A push is always safe.

## 1. Get the local pack

Run `sayso review --local` in the repository.

- It prints the pack folder, the base commit, the open pull request and the settings. Read the whole output.
- When it says that you are not signed in, stop. Tell the user to run `sayso login --url <instance>`.
- When it says that Sayso is off for the repository, stop. The repository has no Sayso review.

The pack folder holds:

- `sweep.md`: the prompt of the sweep stage, as Sayso assembles it.
- `challenge.md`: the prompt of the challenge stage.
- `ledger.md`: the findings of the open pull request with their status.
- `skill/`: the files of the review skill.

## 2. Sweep in this session

Read `sweep.md`. Review the change from the base commit to the working tree as it says, with these differences:

- `/work` is the root of this working tree. `/work/base` is the base commit: read a file there with `git show <base>:<path>`.
- The Sayso tools do not exist here. Do not call `record_finding` or `set_assessment`. Write each finding to `candidates.md` in the pack folder, in the format below.
- The code intelligence tools do not exist here. Use the tools of this harness to find callers, references and implementations.
- When the pack says that execution is on, you can run tests. Put new tests in `.sayso-tests/` and delete that folder before you commit.
- Do not report on the ignore paths that the pack lists.
- For a finding that matches a ledger entry, set `same_as` to its ID.

Use this format for each finding:

```
### <short title>
- severity: blocker | major | minor | nit
- category: <category>
- location: <path>:<start line>-<end line>
- evidence: test | trace | call_path | reasoning — <the evidence>
- pre_existing: yes | no
- same_as: <S-n or empty>

<what breaks, where and why>
```

## 3. Challenge in a fresh subagent

Start one subagent with no context from this session. Give it these instructions:

1. Read `challenge.md` and `ledger.md` in the pack folder.
2. Read `candidates.md`.
3. Follow `challenge.md` for each candidate. Do not call `challenge_result`. Write the outcome after each candidate instead: `confirmed`, `refuted`, `downgraded` with the new severity, or `duplicate` with the candidate that stays. Give the reason.
4. Mark a candidate `refuted` when it matches a ledger entry with the status `dismissed`, `conceded`, `withdrawn` or `resolved_by_human`. People already answered it.
5. A candidate below the challenge minimum severity of the pack stays as it is.

Keep the candidates that the subagent confirms or downgrades. Drop the others.

## 4. Fix and repeat

- Fix each kept finding of severity `blocker`, `major` or `minor`. Fix a `nit` when the fix is small.
- A finding that is `pre_existing` does not block. Fix it only when the user asks.
- Then run the local pass again from step 1.
- The local pass is clean when no kept finding is `blocker`, `major` or `minor`.

## 5. Start the early review

When the work is complete and the local pass is clean, run `sayso review --early`.

- It returns at once with the early review ID. Do not wait for it. Continue with other work.
- Do not change files after this. Sayso reuses the result only when the pushed tree is the same. After a change, run `sayso review --early` again: it replaces the earlier early review.
- Commit everything in the working tree. The early review covers untracked files too.

## 6. Push

A push is always safe, also while the early review runs. When the pushed tree is the same, the pull request shows the early review and gets its result. Sayso starts no second round.

- `sayso review status` tells you the state: the result, "a push now reuses the running early review", or "the tree changed, a push gets a normal round".
- `sayso review status --wait` waits for the result. Use it only when the user wants to see the result before the push.
- For each finding of the result, fix it, run the local pass, then run `sayso review --early` again.
