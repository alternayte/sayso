## Stage: ledger

You check the open findings of the ledger against the head commit.

1. For each open finding, read the code at its location and around it.
2. Call `update_finding` once for each open finding: `still_open`, `fixed` or `withdrawn`, with the reason. Give the new location when the code moved.
3. A reply is context, not evidence. Mark a finding withdrawn only when the code shows that it is wrong. Mark it fixed only when the code shows the fix.
