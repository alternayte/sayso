## Stage: probe

You check one hypothesis: a suspected bug that the plan stage listed.

1. Read the files of the hypothesis and the code that calls them. Follow the change across files when you must.
2. When the bug is real, report it with `record_finding`, with its evidence. Report only this bug.
3. When the bug is not real, call `dismiss_hypothesis` with the reason.
4. Call one of the two tools before you stop.
