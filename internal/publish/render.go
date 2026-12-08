// Package publish writes the outcome of a round to GitHub: the summary
// comment, one review with inline comments, replies, thread states and the
// check run (§10). It never submits APPROVE or REQUEST_CHANGES (SI-07).
package publish

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/alternayte/sayso/internal/findings"
	"github.com/alternayte/sayso/internal/runner"
)

// Markers find what Sayso posted before (§10.5).
const (
	SummaryMarker = "<!-- sayso:summary -->"
	findingMarker = "<!-- sayso:finding:%s -->"
)

// FindingMarker is the marker at the end of an inline comment.
func FindingMarker(id string) string { return fmt.Sprintf(findingMarker, id) }

var (
	mention = regexp.MustCompile(`(^|[^\w` + "`" + `])@([A-Za-z0-9](?:[A-Za-z0-9-]{0,38})(?:/[A-Za-z0-9_-]+)?)`)
	// at is any @ before a login character, whatever comes before it.
	at = regexp.MustCompile(`@([A-Za-z0-9])`)
)

// wordJoiner after an @ stops GitHub from reading a mention. Code formatting
// alone does not: a stray backtick in agent text can end the code span.
const wordJoiner = "\u2060"

// Safe makes agent text safe to post (SI-16): HTML is escaped, so no raw
// HTML or comment marker reaches GitHub; every @ before a login character
// gets a word joiner, so it notifies nobody, and a mention that stands
// alone is in code formatting.
func Safe(s string) string {
	s = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
	s = mention.ReplaceAllString(s, "$1`@$2`")
	return at.ReplaceAllString(s, "@"+wordJoiner+"$1")
}

// Code is agent text as one inline code span: no backtick and no line
// break can end the span, and no mention notifies (SI-16).
func Code(s string) string {
	s = strings.Join(strings.Fields(strings.ReplaceAll(s, "`", "")), " ")
	return "`" + at.ReplaceAllString(s, "@"+wordJoiner+"$1") + "`"
}

// Sha7 is the short form of a commit SHA.
func Sha7(sha string) string { return sha7(sha) }

func sha7(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// StatusLine is the first line of the summary (§10.2).
func StatusLine(status, head, reason string, paused bool) string {
	switch {
	case paused:
		return "Paused"
	case status == "queued":
		return "Review of " + sha7(head) + " queued"
	case status == "running" || status == "publishing":
		return "Reviewing " + sha7(head) + "…"
	case status == "skipped":
		return "No review of " + sha7(head) + ": " + Safe(reason)
	case status == "done":
		return "Reviewed " + sha7(head)
	case status == "cancelled":
		return Safe(reason)
	case status == "budget_exceeded":
		return "Review failed: the round budget is spent"
	default:
		return "Review failed: " + Safe(reason)
	}
}

// Summary is the data of the summary comment.
type Summary struct {
	Status     string
	HeadSHA    string
	Reason     string
	Paused     bool
	Verdict    string
	Assessment *runner.Assessment
	// Open are the open findings of the review.
	Open []findings.Finding
	// Since are the findings that changed in this round, by change.
	Fixed, Withdrawn, Dismissed, Reopened []findings.Finding
	// Links maps a finding ID to the URL of its inline comment or its file line.
	Links    map[string]string
	RoundURL string
	// ModelsURL is Settings → Models, linked when a stage has no model.
	ModelsURL string
	Skill     *runner.SkillRef
	Profiles  map[string]string
	// ToolLimitStages are the stages that reached the tool-call limit.
	ToolLimitStages []string
	// Unchecked are open findings that the round did not check.
	Unchecked []findings.Finding
	// Live are the Now, Next and Last lines of the review.
	Live []string
	// Commits are the commits since the last round.
	Commits *Commits
}

var verdictText = map[string]string{
	findings.VerdictBlocking:         "Blocking",
	findings.VerdictChangesSuggested: "Changes suggested",
	findings.VerdictLooksGood:        "Looks good",
}

// SortFindings orders blocking findings first, then by severity and seq.
// Pre-existing findings go after the findings of the change.
func SortFindings(fs []findings.Finding) { slices.SortStableFunc(fs, compareFindings) }

func compareFindings(a, b findings.Finding) int {
	if a.Blocking != b.Blocking {
		if a.Blocking {
			return -1
		}
		return 1
	}
	if a.PreExisting != b.PreExisting {
		if b.PreExisting {
			return -1
		}
		return 1
	}
	if d := findings.SeverityRank(a.Severity) - findings.SeverityRank(b.Severity); d != 0 {
		return d
	}
	return a.Seq - b.Seq
}

// severityText is the severity with the pre-existing marker.
func severityText(f findings.Finding) string {
	if f.PreExisting {
		return f.Severity + " · pre-existing"
	}
	return f.Severity
}

func cell(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(Safe(s), "|", "\\|"), "\n", " ")
}

// RenderSummary renders the summary comment in the order of §10.2.
func RenderSummary(s Summary) string {
	var b strings.Builder
	b.WriteString(SummaryMarker + "\n")
	b.WriteString("**Sayso** · " + StatusLine(s.Status, s.HeadSHA, s.Reason, s.Paused) + "\n\n")
	if len(s.Live) > 0 {
		b.WriteString(strings.Join(s.Live, "\n") + "\n\n")
	}
	if s.Status == "failed" && strings.HasPrefix(s.Reason, "no_model_target") && s.ModelsURL != "" {
		b.WriteString("Give the profile a model target in [Settings → Models](" + s.ModelsURL + "), then run `/sayso review`.\n\n")
	}
	if s.Assessment != nil && s.Verdict != "" {
		fmt.Fprintf(&b, "**Verdict:** %s · **Risk:** %s", verdictText[s.Verdict], riskText(s.Assessment.Risk))
		if len(s.Assessment.RiskReasons) > 0 {
			b.WriteString(" — " + Safe(strings.Join(s.Assessment.RiskReasons, "; ")))
		}
		b.WriteString("\n\n")
		b.WriteString("**TL;DR:** " + Safe(s.Assessment.TLDR) + "\n\n")
		if line := toolLimitLine(s.ToolLimitStages); line != "" {
			b.WriteString(line + "\n\n")
		}
		if line := UncheckedLine(s.Unchecked); line != "" {
			b.WriteString(line + "\n\n")
		}
		if len(s.Assessment.WhereToLook) > 0 {
			b.WriteString("**Where to look**\n\n")
			for _, w := range s.Assessment.WhereToLook[:min(6, len(s.Assessment.WhereToLook))] {
				fmt.Fprintf(&b, "- %s: %s\n", Code(w.Target), Safe(w.Why))
			}
			b.WriteString("\n")
		}
		if len(s.Assessment.Impact) > 0 {
			b.WriteString("**Impact**\n\n")
			for _, i := range s.Assessment.Impact[:min(6, len(s.Assessment.Impact))] {
				fmt.Fprintf(&b, "- %s: %s\n", Code(i.Area), Safe(i.Why))
			}
			b.WriteString("\n")
		}
	}
	open := slices.Clone(s.Open)
	SortFindings(open)
	counts := map[string]int{}
	pre := 0
	for _, f := range open {
		if f.PreExisting {
			pre++
			continue
		}
		counts[f.Severity]++
	}
	fmt.Fprintf(&b, "**Findings:** %d blocker · %d major · %d minor · %d nit", counts["blocker"], counts["major"], counts["minor"], counts["nit"])
	if pre > 0 {
		fmt.Fprintf(&b, " · %d pre-existing", pre)
	}
	b.WriteString("\n\n")
	if len(open) > 0 {
		b.WriteString("| ID | Severity | Title | Link |\n|---|---|---|---|\n")
		for _, f := range open {
			sev := f.Severity
			if f.PreExisting {
				sev += " (pre-existing)"
			}
			if f.Blocking {
				sev += " (blocking)"
			}
			link := "—"
			if u := s.Links[f.ID.String()]; u != "" {
				link = fmt.Sprintf("[%s:%d](%s)", cell(f.Path), f.StartLine, u)
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", f.Label(), sev, cell(f.Title), link)
		}
		b.WriteString("\n")
	}
	since := []struct {
		name string
		fs   []findings.Finding
	}{{"Fixed", s.Fixed}, {"Withdrawn", s.Withdrawn}, {"Dismissed", s.Dismissed}, {"Reopened", s.Reopened}}
	var lines []string
	for _, g := range since {
		if len(g.fs) == 0 {
			continue
		}
		var ids []string
		for _, f := range g.fs {
			ids = append(ids, f.Label())
		}
		lines = append(lines, fmt.Sprintf("- %s: %s", g.name, strings.Join(ids, ", ")))
	}
	if len(lines) > 0 {
		b.WriteString("**Since last review**\n\n" + strings.Join(lines, "\n") + "\n\n")
	}
	if c := s.Commits; c != nil && len(c.List) > 0 {
		b.WriteString("**Commits since the last round**\n\n" + RenderCommits(*c) + "\n\n")
	}
	b.WriteString("---\n")
	var foot []string
	if s.RoundURL != "" {
		foot = append(foot, fmt.Sprintf("[Round](%s)", s.RoundURL))
	}
	if s.Skill != nil {
		v := s.Skill.Version
		if len(v) > 12 {
			v = sha7(v)
		}
		foot = append(foot, fmt.Sprintf("skill %s %s %s", s.Skill.Source, s.Skill.Name, v))
	}
	if len(s.Profiles) > 0 {
		var ps []string
		for _, k := range []string{"review", "challenge", "reply", "fix"} {
			if v := s.Profiles[k]; v != "" {
				ps = append(ps, k+": "+v)
			}
		}
		foot = append(foot, "profiles "+strings.Join(ps, ", "))
	}
	b.WriteString("<sub>" + strings.Join(foot, " · ") + "</sub>\n\n")
	b.WriteString("<sub>Commands: `/sayso review` · `/sayso pause` · `/sayso resume` · `/sayso dismiss S-<n> <reason>` · `/sayso override <reason>` · `/sayso fix S-<n> …` · `/sayso fix all` · `/sayso explain S-<n>`</sub>\n")
	return b.String()
}

// RenderFinding is the body of an inline comment (§10.3). A clipped
// comment covers fewer lines than the finding, so its suggestion is a plain
// code block: a suggestion block replaces exactly the commented lines.
func RenderFinding(f findings.Finding, clipped bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**%s · %s** %s\n\n", f.Label(), severityText(f), Safe(f.Title))
	if f.Body != "" {
		b.WriteString(Safe(f.Body) + "\n\n")
	}
	ev := "Evidence (" + Safe(f.Evidence.Kind) + ")"
	if f.Evidence.TestPath != "" {
		ev += ", " + Code(f.Evidence.TestPath)
	}
	b.WriteString("<details><summary>Why this was flagged</summary>\n\n_" + ev + ":_ " + Safe(f.Evidence.Detail) + "\n\n</details>\n\n")
	if f.Suggestion != "" {
		// A suggestion block is code; only the fence is escaped.
		code := strings.ReplaceAll(f.Suggestion, "```", "` ` `")
		if clipped {
			fmt.Fprintf(&b, "Suggested replacement for lines %d–%d:\n\n```\n%s\n```\n\n", f.StartLine, f.EndLine, code)
		} else {
			b.WriteString("```suggestion\n" + code + "\n```\n\n")
		}
	}
	b.WriteString(FindingMarker(f.ID.String()))
	return b.String()
}

// Check is the output of the check run.
type Check struct {
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
	Title      string `json:"title"`
	Summary    string `json:"summary"`
}

// Conclusion maps a round to a check conclusion (§10.4).
func Conclusion(mode, status, verdict string) string {
	switch {
	case status == "skipped":
		return "skipped"
	case status == "cancelled" || status == "failed" || status == "budget_exceeded":
		return "neutral"
	case verdict == findings.VerdictBlocking && mode == "gate":
		return "failure"
	case verdict == findings.VerdictLooksGood:
		return "success"
	default:
		return "neutral"
	}
}

// riskText is one of the four risk levels; other agent text never reaches
// GitHub in its place.
func riskText(r string) string {
	switch r {
	case "low", "medium", "high", "critical":
		return r
	}
	return "unknown"
}

// RenderCheck is the finished check run of a round.
// toolLimitLine says that the agent stopped at the tool-call limit, so the
// review can be incomplete. Empty when no stage reached it.
func toolLimitLine(stages []string) string {
	if len(stages) == 0 {
		return ""
	}
	noun := "stage"
	if len(stages) > 1 {
		noun = "stages"
	}
	return fmt.Sprintf("The agent reached the tool-call limit in the %s %s. The review can be incomplete.", strings.Join(stages, " and "), noun)
}

// UncheckedLine names the open findings that the round did not check (issue #28).
func UncheckedLine(fs []findings.Finding) string {
	if len(fs) == 0 {
		return ""
	}
	ids := make([]string, len(fs))
	for i, f := range fs {
		ids[i] = f.Label()
	}
	if len(ids) == 1 {
		return fmt.Sprintf("The agent did not check %s in this round. It keeps its status.", ids[0])
	}
	return fmt.Sprintf("The agent did not check %s in this round. They keep their status.", strings.Join(ids, ", "))
}

func RenderCheck(mode, status, verdict, reason string, a *runner.Assessment, limited []string, open []findings.Finding) Check {
	c := Check{Status: "completed", Conclusion: Conclusion(mode, status, verdict)}
	switch status {
	case "done":
		risk := ""
		if a != nil {
			risk = riskText(a.Risk)
		}
		c.Title = fmt.Sprintf("%s · risk %s", verdictText[verdict], risk)
		var b strings.Builder
		if a != nil {
			b.WriteString(Safe(a.TLDR) + "\n\n")
		}
		if line := toolLimitLine(limited); line != "" {
			b.WriteString(line + "\n\n")
		}
		var blocking []string
		for _, f := range open {
			if f.Blocking {
				blocking = append(blocking, fmt.Sprintf("- **%s** %s (%s)", f.Label(), Safe(f.Title), Code(fmt.Sprintf("%s:%d", f.Path, f.StartLine))))
			}
		}
		if len(blocking) > 0 {
			b.WriteString("**Blocking findings**\n\n" + strings.Join(blocking, "\n") + "\n")
		}
		c.Summary = b.String()
	case "budget_exceeded":
		c.Title, c.Summary = "Review stopped: budget spent", "The round budget is spent. Raise the budget of the profile or run `/sayso review`."
	case "skipped":
		c.Title, c.Summary = "Review skipped", "Sayso did not review this commit: "+Safe(reason)+"."
	case "cancelled":
		// Sayso writes this reason ("Cancelled by @login"); it is not agent text.
		c.Title, c.Summary = reason, reason
	default:
		c.Title, c.Summary = "Review failed", Safe(reason)
	}
	return c
}
