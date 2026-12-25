package findings

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	AnswerWithdrawn = "withdrawn"
	AnswerKept      = "kept"
)

// Citation is one code line that an answer names.
type Citation struct {
	Path string `json:"path" minLength:"1" maxLength:"1000"`
	Line int    `json:"line" minimum:"1"`
}

// Answer contests a finding. It is a claim that the ledger stage checks
// against the code. Outcome is empty until a round decides.
type Answer struct {
	By        string     `json:"by"`
	Reason    string     `json:"reason"`
	Citations []Citation `json:"citations"`
	Outcome   string     `json:"outcome,omitempty"`
	Decision  string     `json:"decision,omitempty"`
}

// Claim is the text of the answer that the ledger stage reads.
func (a Answer) Claim() string {
	lines := make([]string, 0, len(a.Citations))
	for _, c := range a.Citations {
		lines = append(lines, fmt.Sprintf("%s:%d", c.Path, c.Line))
	}
	return a.Reason + " Code lines: " + strings.Join(lines, ", ") + "."
}

// SetAnswer stores an answer on an open finding of a review. A finding
// whose answer a round decided takes no second one.
func SetAnswer(ctx context.Context, tx pgx.Tx, reviewID uuid.UUID, label string, a Answer) error {
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE findings SET answer = $3, updated_at = now() WHERE review_id = $1 AND 'S-' || seq = $2 AND status = 'open'
		AND coalesce(answer->>'outcome', '') = ''`, reviewID, label, raw)
	return err
}

// decide stores the decision of a round on the answer of a finding.
func decide(ctx context.Context, tx pgx.Tx, f *Finding, outcome, reason string) error {
	if f.Answer == nil || (f.Answer.Outcome != "" && f.Answer.Outcome == outcome) {
		return nil
	}
	f.Answer.Outcome, f.Answer.Decision = outcome, reason
	raw, err := json.Marshal(f.Answer)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE findings SET answer = $2 WHERE id = $1`, f.ID, raw)
	return err
}
