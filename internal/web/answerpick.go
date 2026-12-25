package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// The answer form (#163): on a card whose issue intake stopped with
// questions, each question is a set of choices to tap, the recommended
// one picked already, with Something else to type in, and one Send my
// answers answers them all through the same sign-in as a typed answer
// (#134). The browser sends only which choice it picked and the person's
// own words; the answer written on the issue is built here from the
// questions as chuck holds them, and refused if they are not the ones
// the form showed.

// pickForm is what a card's answer form needs besides its questions.
type pickForm struct {
	Asked  string // the fingerprint of the questions the form shows
	Effect string
}

// questionClip is how much of a question the written answer repeats, so
// intake can tell which question each answer is for.
const questionClip = 200

// maxComposed bounds the answer the form builds, in characters: every
// question's line and choice, every Something else and the note.
const maxComposed = 8 * maxAnswer

// intakeAsks lays out the questions a verdict asks, as the inbox shows
// them, with the fingerprint that names that exact list.
func intakeAsks(v loop.IntakeVerdict) ([]ask, string) {
	if v.Outcome != "needs_clarification" {
		return nil, ""
	}
	qs := v.Questions[:min(len(v.Questions), listClip)]
	h := sha256.New()
	var out []ask
	for _, q := range qs {
		q = clip(detailClip, q)
		h.Write([]byte(q))
		h.Write([]byte{0})
		out = append(out, parseAsk(q))
	}
	if len(out) == 0 {
		return nil, ""
	}
	return out, hex.EncodeToString(h.Sum(nil))[:24]
}

// itemAsks is intakeAsks for the latest intake verdict on it, if any.
func (p *Pages) itemAsks(ctx context.Context, rp memory.Repo, it memory.Item) ([]ask, string, error) {
	vs, err := p.Store.LatestVerdicts(ctx, rp.ID, string(config.StageIntake))
	if err != nil {
		return nil, "", err
	}
	s, ok := vs[it.ID]
	if !ok {
		return nil, "", nil
	}
	var v loop.IntakeVerdict
	if json.Unmarshal([]byte(s.JSON), &v) != nil {
		return nil, "", nil
	}
	asks, fp := intakeAsks(v)
	return asks, fp, nil
}

// pickField and otherField name question i's choice and its Something
// else box on the form.
func pickField(i int) string  { return "pick-" + strconv.Itoa(i) }
func otherField(i int) string { return "other-" + strconv.Itoa(i) }

// composeAnswer builds the answer the form's choices make, one block per
// question: the question, clipped and on one line, then the answer. A
// Something else that is not empty wins over the choice picked: chuck.js
// empties the box when another choice is tapped and picks Something else
// when the box is typed in, so with the script the two agree, and without
// it typed words are not dropped. A question with neither is written as
// skipped. It is an error when nothing at all was answered, when a
// choice is not one the question offers, or when the person's own words
// are too long.
func composeAnswer(asks []ask, form url.Values) (string, error) {
	var b strings.Builder
	answered := false
	for i, a := range asks {
		other := cleanAnswer(form.Get(otherField(i)))
		if err := checkLen(other, fmt.Sprintf("question %d's own answer", i+1)); err != nil {
			return "", err
		}
		line := ""
		switch pick := form.Get(pickField(i)); {
		case other != "":
			line = other
		case pick == "" || pick == "other":
			line = "(skipped)"
		default:
			for _, c := range a.Choices() {
				if c.Value != pick {
					continue
				}
				switch {
				case c.Value == "rec":
					line = "Your recommendation: " + c.Text
				case c.Key != "":
					line = "(" + c.Key + ") " + c.Text
				default:
					line = c.Text + "."
				}
			}
			if line == "" {
				return "", fmt.Errorf("question %d has no choice %q", i+1, pick)
			}
		}
		answered = answered || line != "(skipped)"
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "Q%d: %s\nA: %s", i+1, clip(questionClip, a.Question), line)
	}
	note := cleanAnswer(form.Get("note"))
	if err := checkLen(note, "the note"); err != nil {
		return "", err
	}
	if note != "" {
		answered = true
		b.WriteString("\n\nAlso: " + note)
	}
	if !answered {
		return "", errors.New("pick or write at least one answer")
	}
	if utf8.RuneCountInString(b.String()) > maxComposed {
		return "", errors.New("the answer is too long")
	}
	return b.String(), nil
}

// cleanAnswer is the person's words as a form sent them, trimmed, with
// the browser's line ends made plain.
func cleanAnswer(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
}

func checkLen(s, what string) error {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > maxAnswer {
		return fmt.Errorf("%s is at most %d characters", what, maxAnswer)
	}
	return nil
}
