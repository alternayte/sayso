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

A key can call only the operations on this page. Every other operation gets 403. This includes each operation that changes a setting, a mode, a finding or a round.

## Test the connection

```http
GET /api/v1/service/connection?repository=acme/payments
```

```json
{ "version": "0.5.0", "repository": "acme/payments", "mode": "comment" }
```

`version` is the version of the running binary, the same text as `sayso version`. The `repository` parameter is optional. A repository that Sayso does not know gives 404: install the GitHub App on it.

## Read the result of a head

```http
GET /api/v1/service/reviews/acme/payments/42/heads/<head sha>
```

The result is the newest round on that head:

| Field | Meaning |
|---|---|
| `status` | `none` when the head has no round yet. Otherwise the round status: `queued`, `running`, `publishing`, `done`, `failed`, `cancelled`, `budget_exceeded` or `skipped`. |
| `reason` | Why the round failed, was cancelled or was skipped. |
| `waits_for` | What a queued round waits for: the debounce, a fix or reply run, or an agent run slot. |
| `mode` | The mode of the repository. A blocking verdict fails the check only in `gate`. |
| `verdict` | `blocking`, `changes_suggested` or `looks_good`, when the round is done. |
| `risk` | `low`, `medium`, `high` or `critical`. |
| `override` | When a maintainer used `/sayso override`: the login, the reason and the time. The check is then `success`, and the verdict stays as it was. |
| `round_url` | The round page. |
| `findings` | Each open finding of the ledger, also one that this round did not check, and each finding that this round closed. |

Each finding has `id` (`S-<n>`), `status`, `severity`, `category`, `blocking`, `pre_existing`, `evidence` (`kind`, `detail`, `test_path`), `challenge` (`outcome`, `reason`), `path`, `start_line`, `end_line`, `title` and `body`.

The challenge outcome is `not_challenged` when the challenge stage did not check the finding: a finding below `challenge_min_severity`, or a repeat of a ledger entry.
