package web

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// A refused press says why it changed nothing and what to do instead. The
// words are worked out when the press is refused and kept here, in
// memory, under a random token the redirect carries (?refused=<token>),
// for the person who pressed and only for a while. The URL carries no
// text, so no link can put words on chuck's page; an unknown or expired
// token, or a page from before chuck restarted, shows the plain notice.

// refusal is the notice a refused press leaves on the page it goes back to.
type refusal struct {
	Why string // what stopped it, as a sentence
	Do  string // what the person can do about it, as a sentence
}

const (
	refusalTTL  = 15 * time.Minute
	refusalKeep = 256 // notices held at once; the oldest goes first
)

type heldRefusal struct {
	login string
	note  refusal
	at    time.Time
	seq   uint64 // order of refusal, so the oldest goes first even within one clock tick
}

// plainRefusal is the notice when chuck no longer holds the reason.
var plainRefusal = refusal{
	Why: "That action did not apply to the current state, so nothing changed.",
	Do:  "What you see now is where it stands.",
}

// refuse sends the browser back to back with a notice saying why.
func (p *Pages) refuse(w http.ResponseWriter, r *http.Request, back string, note refusal) {
	sess, _ := SessionFrom(r.Context())
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		http.Redirect(w, r, back+"?refused=1", http.StatusSeeOther)
		return
	}
	tok := hex.EncodeToString(b)
	now := p.now()
	p.refusalsMu.Lock()
	if p.refusals == nil {
		p.refusals = map[string]heldRefusal{}
	}
	for k, v := range p.refusals {
		if now.Sub(v.at) > refusalTTL {
			delete(p.refusals, k)
		}
	}
	for len(p.refusals) >= refusalKeep {
		oldest := ""
		for k, v := range p.refusals {
			if oldest == "" || v.seq < p.refusals[oldest].seq {
				oldest = k
			}
		}
		delete(p.refusals, oldest)
	}
	p.refusalSeq++
	p.refusals[tok] = heldRefusal{login: sess.Login, note: note, at: now, seq: p.refusalSeq}
	p.refusalsMu.Unlock()
	http.Redirect(w, r, back+"?refused="+tok, http.StatusSeeOther)
}

// refusedNotice is the notice for a page reached from a refused press, or
// nil when it was not.
func (p *Pages) refusedNotice(r *http.Request) *refusal {
	q := r.URL.Query()
	if !q.Has("refused") {
		return nil
	}
	sess, _ := SessionFrom(r.Context())
	p.refusalsMu.Lock()
	held, ok := p.refusals[q.Get("refused")]
	p.refusalsMu.Unlock()
	if !ok || held.login != sess.Login || p.now().Sub(held.at) > refusalTTL {
		n := plainRefusal
		return &n
	}
	n := held.note
	return &n
}

var (
	reWIP        = regexp.MustCompile(`^WIP limit (\d+) reached`)
	reRunOpen    = regexp.MustCompile(`^run (\d+) is still open`)
	reDevTurn    = regexp.MustCompile(`^waiting for #(\d+) to finish on dev`)
	reNotOpenRun = regexp.MustCompile(`^run (\d+) is not the open run (\d+)`)
	reItemIs     = regexp.MustCompile(`^item is ([a-z-]+)`)
	reAlready    = regexp.MustCompile(`^PR already ([a-z-]+)`)
)

// explain turns the reason the loop gave for refusing a press into the
// notice the person reads. items are the repo's items, to name what holds
// the slots when the repo is at its WIP limit.
func explain(reason string, rp memory.Repo, it *memory.Item, items []memory.Item) refusal {
	name := rp.Owner + "/" + rp.Name
	if m := reWIP.FindStringSubmatch(reason); m != nil {
		limit, _ := strconv.Atoi(m[1])
		held := slotHolders(items, it)
		if len(held) == 0 {
			return refusal{Why: fmt.Sprintf("Nothing changed: %s builds and reviews %s at a time, and that many are in progress.", name, plural(limit, "item")),
				Do: "Press it again once a slot frees."}
		}
		verb := "are"
		if len(held) == 1 {
			verb = "is"
		}
		why := fmt.Sprintf("Nothing changed: %s builds and reviews %s at a time, and %d %s in progress: %s.", name, plural(limit, "item"), len(held), verb, strings.Join(held, ", "))
		do := "Press it again once one of them finishes."
		if need := len(held) - limit + 1; need > 1 {
			do = fmt.Sprintf("Press it again once %d of them finish.", need)
		}
		return refusal{Why: why, Do: do}
	}
	if m := reDevTurn.FindStringSubmatch(reason); m != nil {
		return refusal{Why: "Nothing changed: #" + m[1] + " is on dev now, and merged PRs take turns there, so each check tests its own merge.",
			Do: "Press it again once #" + m[1] + " finishes on dev."}
	}
	if m := reRunOpen.FindStringSubmatch(reason); m != nil {
		return refusal{Why: "Nothing changed: run " + m[1] + " is still open for this item.",
			Do: "Cancel that run on this item's page first, then press again."}
	}
	if m := reNotOpenRun.FindStringSubmatch(reason); m != nil {
		return refusal{Why: "Nothing changed: the page showed run " + m[1] + ", but run " + m[2] + " is the one open now.",
			Do: "Check the run below and cancel it if you still want to."}
	}
	if m := reItemIs.FindStringSubmatch(reason); m != nil {
		return stale(m[1])
	}
	if m := reAlready.FindStringSubmatch(reason); m != nil {
		return stale(m[1])
	}
	switch {
	case strings.HasSuffix(reason, " by a non-human"):
		return refusal{Why: "Nothing changed: chuck takes presses only from the people its config lists as humans, and you are not one.",
			Do: "Ask whoever runs chuck to add your GitHub login to humans."}
	case strings.HasPrefix(reason, "waiting for a signed push"):
		return refusal{Why: "Nothing changed: the PR's newest push is not one chuck can tie to its builder, so it waits for the builder's next push before it reviews again.",
			Do: "Nothing to press: it moves on when the builder pushes."}
	case strings.HasPrefix(reason, "nothing to re-queue to"):
		return refusal{Why: "Nothing changed: chuck has no step to send this item back to.",
			Do: "Close it out, or start it again from GitHub."}
	case strings.HasPrefix(reason, "cannot re-queue: PR no longer open"):
		return refusal{Why: "Nothing changed: the PR has closed, or its head or base moved since chuck reviewed it.",
			Do: "The builder marks it ready again for a fresh review."}
	case reason == "no builder to send it back to":
		return refusal{Why: "Nothing changed: this PR has no builder to send it back to.",
			Do: "Fix it on GitHub, or close it out."}
	case reason == "no run is open":
		return refusal{Why: "Nothing changed: no run is open for this item any more.",
			Do: "What you see now is where it stands."}
	case reason == "no stage is pending" || strings.Contains(reason, " is pending, not "):
		return refusal{Why: "Nothing changed: that stage is not the one waiting to run any more.",
			Do: "What you see now is where it stands."}
	case reason == "not in the loop":
		return refusal{Why: "Nothing changed: this item is not in chuck's loop.",
			Do: "Start intake on it to bring it in."}
	}
	return refusal{Why: "Nothing changed: chuck refused it (" + clip(300, reason) + ").",
		Do: "What you see now is where it stands."}
}

// stale is the notice for a press on a page the item has moved on from.
func stale(state string) refusal {
	return refusal{Why: "Nothing changed: this item had already moved on to " + state + ", so that button no longer applied.",
		Do: "What you see now is where it stands; press again only if the button is still here."}
}

// readOnly is the notice for a press in a repo the loop is off for.
func readOnly(rp memory.Repo) refusal {
	return refusal{Why: "Nothing changed: chuck's loop is off for " + rp.Owner + "/" + rp.Name + ", so its buttons do nothing.",
		Do: "It turns on again once the default branch has a valid .claude/loop.json."}
}

// movedOn is the notice for a press a step-up route refused before it
// reached the loop: the item is not in the state the button is for.
func movedOn(rp memory.Repo, it memory.Item) refusal {
	if !rp.Enabled {
		return readOnly(rp)
	}
	return stale(it.State)
}

// slotHolders names the items holding a WIP slot, other than it, lowest
// number first: "#34 building", "#78 review".
func slotHolders(items []memory.Item, it *memory.Item) []string {
	var held []memory.Item
	for _, x := range items {
		if it != nil && x.ID == it.ID {
			continue
		}
		if loop.State(x.State).HoldsSlot() {
			held = append(held, x)
		}
	}
	sort.Slice(held, func(i, j int) bool { return held[i].Number < held[j].Number })
	parts := make([]string, 0, len(held))
	for _, x := range held {
		parts = append(parts, fmt.Sprintf("#%d %s", x.Number, x.State))
	}
	return parts
}
