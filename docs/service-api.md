# Service API

A program, for example a coding agent that opens pull requests, reads Sayso results with a service key. A service key is not a user and has no role.

## Service keys

An admin manages keys on **Settings > Service keys**.

1. Enter a name for the program. Select the repositories that the key covers, or select none to cover every repository. Then select **Create key**.
2. Copy the key. Sayso shows it only once. Sayso stores only its SHA-256.
3. To stop a key, select **Revoke**. The next request with the key gets 401.

A key without a repository list covers each repository of the install. A key with a list gets 403 for every other repository. A key has no expiry date. The audit log records who created and who revoked each key.

Send the key in the `Authorization` header to the API at `SAYSO_BASE_URL`. The relay does not carry these calls.

```http
Authorization: Bearer sayso_sk_...
```

Each release holds `service.openapi.json`, the OpenAPI document of the operations on this page. Compare your client with it.

A key can call only the operations on this page. Every other operation gets 403. This includes each operation that changes a setting, a mode, a finding or a round.

## Test the connection

```http
GET /api/v1/service/connection?repository=acme/payments
```

```json
{ "version": "0.6.0", "app_slug": "sayso-acme", "repository": "acme/payments", "mode": "comment" }
```

`version` is the version of the running binary, the same text as `sayso version`. Sayso refuses a request with a field that its version does not know, so read the version before you send a newer field. `app_slug` is the GitHub App that posts the reviews. The `repository` parameter is optional. A repository that Sayso does not know gives 404: install the GitHub App on it.

## Read the result of a head

```http
GET /api/v1/service/reviews/acme/payments/42/heads/<head sha>
```

The result is the newest round on that head:

| Field | Meaning |
|---|---|
| `status` | `none` when the head has no round yet. A head that waits for a running early review has the status of that review. Otherwise the round status: `queued`, `running`, `publishing`, `done`, `failed`, `cancelled`, `budget_exceeded` or `skipped`. |
| `reason` | Why the round failed, was cancelled or was skipped. |
| `blocked_by` | With status `none` or `skipped`: the rule that stops the round. `skip_label` is the `sayso:skip` label, `paused` is `/sayso pause`, `draft` is a draft pull request, and `budget` is a spent monthly budget. `reason` holds the same as a sentence. |
| `cost_usd` | The model cost of the round in USD. |
| `waits_for` | What a queued round waits for: the debounce, a fix or reply run, or an agent run slot. |
| `mode` | The mode of the repository. A blocking verdict fails the check only in `gate`. |
| `verdict` | `blocking`, `changes_suggested` or `looks_good`, when the round is done. |
| `risk` | `low`, `medium`, `high` or `critical`. |
| `override` | When a maintainer used `/sayso override`: the login, the reason and the time. The check is then `success`, and the verdict stays as it was. |
| `round_url` | The round page. |
| `findings` | Each open finding of the ledger, also one that this round did not check, and each finding that this round closed. A posted early review also closes what its earlier attempts closed. |

Each finding has `id` (`S-<n>`), `status`, `severity`, `category`, `blocking`, `pre_existing`, `evidence` (`kind`, `detail`, `test_path`), `challenge` (`outcome`, `reason`), `path`, `start_line`, `end_line`, `title` and `body`.

A finding that an answer contested has `answer` when the round is done: `outcome` is `withdrawn` or `kept`, and `reason` says what the code shows.

The challenge outcome is `not_challenged` when the challenge stage did not check the finding: a finding below `challenge_min_severity`, or a repeat of a ledger entry.

## Early review

An early review is a round on a patch that has no pull request yet. A program asks for it before it opens the pull request, and repairs what Sayso finds. When a pull request head later has the same content, Sayso posts the stored result on it and starts no second round.

### Request an early review

```http
POST /api/v1/service/early-reviews
Idempotency-Key: <run id>/<attempt>
```

```json
{
  "repository": "acme/payments",
  "base_sha": "<sha>",
  "tree_sha": "<sha>",
  "patch": "<base64>",
  "patch_sha256": "<hex>",
  "title": "Split keeps the remainder",
  "run_url": "https://factoree.example.test/runs/<id>",
  "previous_id": "<early review id>",
  "pull_request": 42,
  "description": "Goal: Split keeps the remainder.\n\nRequirements:\n- The parts add up to the total.",
  "answers": [
    {
      "finding": "S-3",
      "reason": "The caller checks the total before it calls Split.",
      "citations": [{ "path": "pay/charge.go", "line": 41 }]
    }
  ]
}
```

Sayso answers `202` with `{ "id": "...", "status": "queued" }`.

| Field | Use |
|---|---|
| `base_sha` | A commit that exists on GitHub. |
| `patch` | A git patch from the base to the full change, base64. It can hold binary files (`git diff --binary`). At most 10 MB. |
| `patch_sha256` | Sayso refuses the request when it does not match the patch. |
| `tree_sha` | The tree of the base plus the patch. The run fails before a stage, a restore or a setup step starts when its tree is different. |
| `title` | The agent reads it as data, in place of a pull request title. |
| `run_url` | Optional. An `http` or `https` link to the run that asks. The Early reviews page shows it. |
| `previous_id` | Optional. The early review of an earlier attempt. The new one starts with its ledger, and the IDs (`S-<n>`) stay the same. The plan stage focuses on the change from the earlier patch. |
| `pull_request` | Optional. The pull request that the patch will update. The early review starts with its ledger, including what people dismissed, and takes new IDs from its counter. |
| `description` | Optional. The goal and the requirements of the change, at most 20,000 characters. The agent reads it as data, in place of a pull request description. The round page shows it. |
| `answers` | Optional. Answers that contest findings of `previous_id` or of the pull request. |
| `branch` | Optional. The branch of the patch. Without `pull_request`, Sayso uses the open pull request of this branch in the repository itself. |

### Contest a finding

An answer names one open finding, with a reason and 1 to 10 code lines. The answer is a claim. The ledger stage reads the code lines and decides:

- `withdrawn`: the code shows that the finding is wrong. A later round raises it again only with new test evidence.
- `kept`: the finding stands. This is also the outcome when the round did not check the answer.

You need no new commit to contest a finding. When the head of the pull request already has the content of the early review, Sayso posts the result on that head.

A finding takes one answer. Sayso ignores an answer on a finding that is not open or that has a decided answer. A request with `answers` needs `previous_id` or `pull_request`.

The same `Idempotency-Key` with the same content returns the same early review and starts nothing. The same key with other content gets 409.

A new request with the same `run_url`, or one that names a queued or running early review in `previous_id`, cancels that early review. Its reason is "Cancelled for a newer attempt".

Finding IDs come from one sequence per pull request. An early review with `pull_request`, or with an earlier attempt that had one, takes its new IDs from that sequence. An early review with no pull request numbers its own findings. They get their final IDs from the sequence of the pull request when Sayso posts the early review there, and the result then shows the final IDs.

Sayso refuses a request for a repository in `off` or `shadow` mode, and when the monthly budget is spent. A person, with a personal token of the `sayso` CLI or a session, needs write permission on the repository on GitHub, as for `/sayso review`. Without it, the request gets 403. See [local-pass.md](local-pass.md). A key with a repository list gets 403 for a request on another repository, and 404 when it reads an early review of another repository. The round budget, `max_concurrent_rounds` and the admission queue apply as for each round. Sayso stores the patch as run data, with the retention of its store.

During an early review, Sayso writes nothing to GitHub: no branch, commit, check run, comment or reaction. The early review does not change the ledger of a pull request until Sayso posts it.

### Read an early review

```http
GET /api/v1/service/early-reviews/<id>
```

The result has the fields of the result of a head, and also `posted`: the pull request and the head where Sayso posted it, or `null`. A failed, cancelled or over-budget early review has its `reason` and no verdict.

### Cancel an early review

```http
POST /api/v1/service/early-reviews/<id>/cancel
```

Sayso answers `202`. A key can cancel only an early review that it requested. An early review that ended gives 409.

### On the pull request

When a pull request opens or gets a new head, Sayso compares its merge base and the tree of its head with the finished early reviews of the repository. When both match:

- Sayso posts the stored review, the summary and the check run on that head, with no debounce, no admission wait and no agent run. The mode at that time decides what Sayso posts.
- Each open finding gets an inline comment. A finding that the patch fixed before the pull request shows as fixed. When its thread exists on the pull request, Sayso replies and resolves it.
- A finding that a person dismissed or resolved on the pull request keeps that status.
- A draft pull request gets the result too. When it becomes ready for review, no second round starts.
- A pull request with the `sayso:skip` label or a paused review gets no result. After the label goes or the review resumes, the next reconciler run posts the result if the head still matches.
- `/sayso review` and a check rerun start a new round.

When the pull request opens while its early review still runs, the check run shows the early review in progress, and Sayso posts the result when it ends. When the early review fails, is cancelled or spends its budget, the head gets a normal round. A draft gets no normal round: its check shows why the early review ended.

When GitHub does not accept a part of the post, the reconciler starts the post again until GitHub has every part.

Maintainers see each early review on the **Early reviews** page and can cancel a queued or running one.
