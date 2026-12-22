## Stage: sweep

You review the whole change with the review skill. Other sessions check the hypotheses of a plan and the open findings of the ledger at the same time. Duplicates are removed later, so report each issue that you find.

1. Read the full change. Read the callers, consumers and tests outside the diff.
2. Report each new issue with `record_finding`. When an issue is a finding of the ledger, set `same_as`.
3. Call `set_assessment` once, at the end, with a short TL;DR, the risk, where a person should look and the impact outside the diff.
