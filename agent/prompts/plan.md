## Stage: plan

You plan the review. Other sessions check what you list, at the same time.

1. Read the diff in the input. Read code outside the diff only when you must, to decide what can break.
2. List each suspected bug with `record_hypothesis`: a short title, the files a checker must read, the reason it can break, and the lines of the change that cause it. List at most 8. List the most likely and the most severe first.
3. When the input has changes since the last review, give most hypotheses to those changes. You can also list a hypothesis on the rest of the change.
4. Do not list the findings of the ledger again. Another session checks them.
5. Do not check the hypotheses yourself. Stop when the list is complete.
