package web

// A pull request's card says what the PR is and why it waits (#185):
// one sentence on where it stands, built from chuck's own facts; each of
// the checks chuck ran on it, by name, with the criterion as approved and
// the checker's note; chuck's review at a glance; the issue it builds; and
// what the PR says it changes, in its own words. The description, the
// checker's notes and a regression's name are a builder's or a worker's
// text: they are clipped, labeled as theirs and rendered as text by
// html/template, and nothing here decides anything.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// noteClip bounds one check's note and checkText one criterion's text.
const (
	noteClip  = 1200
	checkText = 500
)

// prView is the part of a PR's card about the PR itself.
type prView struct {
	Owner, Name string
	Number      int
	Builds      int // the issue it serves, or 0
	BuildsTitle string
	Size        string // "+452 −83 · 13 files · 11 commits"; "" before chuck read it
	Review      string // one line on chuck's newest posted review
	ReviewURL   string // chuck's review comment, only when it is on this PR
	// Checked is one line on the newest finished validate run, and Checks
	// its criteria and regressions that did not pass, then those that did.
	Checked string
	// Unfinished is set when the newest validate run ended with no
	// verdict, so Checks is empty rather than an older run's.
	Unfinished bool
	Checks     []checkRow
	Passed     []checkRow
	RunURL     string // that run's page, with its evidence and whole verdict
	// DescBy is whose words Desc is: the builder's name, or "".
	DescBy string
	Desc   string
	// Powers is the powers check's newest report (#196); nil before one.
	Powers *powersView
	// Warden is the warden's newest report (#200); nil when the PR does
	// not change the kernel, or before one.
	Warden *wardenView
}

// checkRow is one criterion or regression a validate run reported.
type checkRow struct {
	Mark  string // pass, fail, unsure or missing: the row's color
	Label string // the mark in words
	Name  string // AC-n, or the regression's name
	Text  string // the criterion as approved; "" for a regression
	Note  string
}

// Empty is a view with nothing to show.
func (v prView) Empty() bool {
	return v.Builds == 0 && v.Size == "" && v.Review == "" && v.Checked == "" && v.Desc == "" && v.Powers == nil && v.Warden == nil
}

// criterionLine is a checklist line of an issue body: its id and its text.
var criterionLine = regexp.MustCompile(`(?m)^[ \t]*[-*][ \t]*\[[ xX]\][ \t]*(AC-[0-9]+)[ \t]*:[ \t]*(.*)$`)

// criteriaText maps each AC-n of an issue body to the text on its line.
func criteriaText(body string) map[string]string {
	out := map[string]string{}
	for _, m := range criterionLine.FindAllStringSubmatch(body, -1) {
		if _, ok := out[m[1]]; !ok {
			out[m[1]] = clip(checkText, m[2])
		}
	}
	return out
}

// newestRun is the newest run of stage, whatever its status.
func newestRun(runs []memory.Run, stage config.Stage) (memory.Run, bool) {
	var best *memory.Run
	for i := range runs {
		r := &runs[i]
		if r.Stage == string(stage) && (best == nil || r.ID > best.ID) {
			best = r
		}
	}
	if best == nil {
		return memory.Run{}, false
	}
	return *best, true
}

// newestVerdict decodes into v the verdict of the newest run of stage
// that has one, and returns that run. A stored verdict was checked
// against its schema when it arrived; one that does not decode now is
// left out, not shown raw.
func newestVerdict(runs []memory.Run, stage config.Stage, v any) (memory.Run, bool) {
	var best *memory.Run
	for i := range runs {
		r := &runs[i]
		if r.Stage == string(stage) && r.VerdictJSON != "" && (best == nil || r.ID > best.ID) {
			best = r
		}
	}
	if best == nil || json.Unmarshal([]byte(best.VerdictJSON), v) != nil {
		return memory.Run{}, false
	}
	return *best, true
}

// prViewOf is what a PR's card shows of the PR. issues are the repo's
// issues by number; runs are the PR's own.
func prViewOf(rp memory.Repo, it memory.Item, issues map[int]memory.Item, runs []memory.Run) prView {
	v := prView{Owner: rp.Owner, Name: rp.Name, Number: it.Number, Builds: it.IssueNumber}
	issue := issues[it.IssueNumber]
	if v.Builds != 0 {
		v.BuildsTitle = clip(titleClip, issue.Title)
	}
	if s := it.PR; s.Additions+s.Deletions+s.Files > 0 {
		v.Size = fmt.Sprintf("+%d −%d · %s · %s", s.Additions, s.Deletions, plural(s.Files, "file"), plural(s.Commits, "commit"))
	}
	var r loop.ReviewVerdict
	if _, ok := newestVerdict(runs, config.StageReview, &r); ok && r.Outcome == "posted" {
		// Worded from the count alone: a zero count is not a clean
		// review (loop.holds holds one whose comment does not say so),
		// so the card never calls it clean.
		v.Review = "chuck's review counted no findings"
		if r.FindingsCount > 0 {
			v.Review = "chuck's review counted " + plural(r.FindingsCount, "finding")
		}
		if sha := shortSHA(r.ReviewedSHA); sha != "" {
			v.Review += " at " + sha
		}
		// The link is the verdict's word, so it is offered only when it
		// points into this PR's own conversation on GitHub.
		prefix := fmt.Sprintf("https://github.com/%s/%s/pull/%d#", rp.Owner, rp.Name, it.Number)
		if strings.HasPrefix(r.CommentURL, prefix) && checkURL(r.CommentURL) {
			v.ReviewURL = r.CommentURL
		}
	}
	var vv loop.ValidateVerdict
	// The newest validate run answers for the PR, so an older run's rows
	// never stand in for one that ended without a verdict (timed out,
	// lost its Machine, sent one that was refused) or is still going.
	if run, ok := newestRun(runs, config.StageValidate); ok {
		switch {
		case run.VerdictJSON != "":
			if json.Unmarshal([]byte(run.VerdictJSON), &vv) == nil {
				v.RunURL = fmt.Sprintf("/r/%s/%s/runs/%d", rp.Owner, rp.Name, run.ID)
				v.Checked, v.Checks, v.Passed = checksOf(&vv, issue)
			}
		case run.Status != memory.RunLaunching && run.Status != memory.RunRunning:
			v.RunURL = fmt.Sprintf("/r/%s/%s/runs/%d", rp.Owner, rp.Name, run.ID)
			v.Checked = "chuck's newest check after merge did not finish"
			v.Unfinished = true
		}
	}
	if it.Builder != "" {
		v.DescBy = it.Builder
	}
	v.Desc = tidyDesc(it.PR.Body)
	return v
}

// checkURL is a URL made only of characters a link can carry as text: no
// space, quote or angle bracket.
func checkURL(s string) bool {
	return !strings.ContainsAny(s, " \t\n\"'<>`\\")
}

// checksOf lays out a validate verdict against the issue as approved:
// every criterion the issue lists, reported or not, then the regressions.
func checksOf(v *loop.ValidateVerdict, issue memory.Item) (line string, open, passed []checkRow) {
	texts := criteriaText(issue.Criteria)
	ids := loop.IssueCriteria(issue.Criteria)
	got := map[string]loop.Check{}
	for _, c := range v.Criteria {
		if _, ok := got[c.ID]; !ok {
			got[c.ID] = c
		}
		if !containsStr(ids, c.ID) {
			ids = append(ids, c.ID) // reported but not on the approved issue
		}
	}
	var fail, unsure, missing, pass int
	add := func(r checkRow) {
		switch r.Mark {
		case "pass":
			pass++
			passed = append(passed, r)
			return
		case "fail":
			fail++
		case "missing":
			missing++
		default:
			unsure++
		}
		open = append(open, r)
	}
	for _, id := range ids {
		c, ok := got[id]
		r := checkRow{Name: id, Text: texts[id], Note: clipKeep(noteClip, c.Notes)}
		if !ok {
			r.Mark, r.Label = "missing", "Not reported"
		} else {
			r.Mark, r.Label = markOf(c.Result)
		}
		add(r)
	}
	for _, c := range v.Regressions {
		r := checkRow{Name: clip(checkText, c.Name), Note: clipKeep(noteClip, c.Notes)}
		r.Mark, r.Label = markOf(c.Result)
		add(r)
	}
	var parts []string
	if fail > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", fail))
	}
	if unsure > 0 {
		parts = append(parts, fmt.Sprintf("%d could not be decided", unsure))
	}
	if missing > 0 {
		parts = append(parts, fmt.Sprintf("%d not reported", missing))
	}
	if pass > 0 {
		parts = append(parts, fmt.Sprintf("%d passed", pass))
	}
	line = "chuck's checks after merge"
	if sha := shortSHA(v.TestedSHA); sha != "" {
		line += " (tested " + sha + ")"
	}
	if len(parts) > 0 {
		line += ": " + strings.Join(parts, ", ")
	}
	return line, open, passed
}

func markOf(result string) (mark, label string) {
	switch result {
	case "pass":
		return "pass", "Passed"
	case "fail":
		return "fail", "Failed"
	}
	return "unsure", "Could not tell"
}

func containsStr(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

var (
	// closingLine is a line that only closes an issue: the card names the
	// issue already.
	closingLine = regexp.MustCompile(`(?im)^[ \t]*(close[sd]?|fix(e[sd])?|resolve[sd]?)[ \t]*:?[ \t]+#[0-9]+[ \t.]*$`)
	htmlComment = regexp.MustCompile(`(?s)<!--.*?-->`)
)

// tidyDesc is a PR description as its card shows it: without HTML
// comments, which GitHub does not show either, and without lines that
// only close an issue.
func tidyDesc(body string) string {
	body = htmlComment.ReplaceAllString(body, "")
	body = closingLine.ReplaceAllString(body, "")
	return strings.TrimSpace(body)
}

// prStatus is the one sentence on where a PR stands that heads its card,
// and a held merge's holds. reason is its newest transition's.
func prStatus(it memory.Item, reason string, v prView) (why string, holds []string) {
	switch loop.State(it.State) {
	case loop.StateAwaitingMerge:
		hs := holdsOf(clip(detailClip, reason))
		lead := "chuck will not merge it on its own"
		switch {
		case hs != nil:
			return lead + ". It needs you because:", hs
		case reason != "":
			return lead + ": " + reason, nil
		}
		return lead + ".", nil
	case loop.StateNeedsHuman:
		from := it.EscalatedFrom
		if (from == string(loop.StateValidating) || from == string(loop.StatePromoting)) && v.Unfinished {
			if reason == "" {
				return "It merged, but chuck's check after the merge did not finish.", nil
			}
			return "It merged, but chuck's check after the merge did not finish: " + reason, nil
		}
		if (from == string(loop.StateValidating) || from == string(loop.StatePromoting)) && v.Checked != "" {
			if n := len(v.Checks); n > 0 {
				return fmt.Sprintf("It merged. Checking it after the merge, chuck could not confirm %s, so it stopped for you. Each one is below.", plural(n, "thing")), nil
			}
			// No row failed, but the reason may name what was never
			// reported (a smoke flow, the e2e suite, the deployed sha),
			// so this never says the checks passed.
			if reason == "" {
				return "It merged and chuck checked it, then stopped for you.", nil
			}
			return "It merged, but chuck stopped after checking it: " + reason, nil
		}
		if reason == "" {
			return "chuck stopped and needs you.", nil
		}
		if w := stateWords[from]; w != "" {
			return fmt.Sprintf("chuck stopped while it was %s: %s", w, reason), nil
		}
		return "chuck stopped: " + reason, nil
	case loop.StateAwaitingProdApproval:
		return "It merged and passed its checks. Production waits for you.", nil
	}
	return "", nil
}

// stateWords says what an item in a state is doing, for a sentence.
var stateWords = map[string]string{
	string(loop.StateIntake):           "being read",
	string(loop.StateBuilding):         "being built",
	string(loop.StateChangesRequested): "being fixed",
	string(loop.StateInPR):             "waiting for its review",
	string(loop.StateReview):           "in review",
	string(loop.StateMerging):          "merging",
	string(loop.StateMerged):           "merged",
	string(loop.StateValidating):       "being checked after merge",
	string(loop.StatePromoting):        "being deployed",
}

// wordsOf is a state in words, or the state itself when it has none.
func wordsOf(state string) string {
	if w := stateWords[state]; w != "" {
		return w
	}
	return state
}

// stateLabel is a state in a few plain words, for an item's page.
func stateLabel(state string) string {
	switch loop.State(state) {
	case loop.StateNeedsHuman:
		return "Stuck, needs you"
	case loop.StateAwaitingMerge:
		return "Waiting for your merge"
	case loop.StateAwaitingApproval:
		return "Waiting for your approval"
	case loop.StateAwaitingProdApproval:
		return "Waiting for your deploy"
	case loop.StateReady:
		return "Approved, queued"
	case loop.StateUnstaffed:
		return "Approved, no builder"
	case loop.StateDone:
		return "Shipped"
	case loop.StateClosed:
		return "Closed"
	}
	if w := stateWords[state]; w != "" {
		return strings.ToUpper(w[:1]) + w[1:]
	}
	return state
}
