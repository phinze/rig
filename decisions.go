package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// An ask's answers live in the comment log, and one of them is the decision.
// The first answer delivered settles the ask. A later answer that says the
// same thing is a duplicate (cos relaying a go Paul already gave in the pane)
// and is refused. A later answer that says something different is Paul
// changing his mind: it supersedes the earlier one, and the agent is told to
// stop acting on what it had, because a "hold" after a "go" has to win.
//
// Deciding which of those an answer is means reading the log, maybe
// delivering, then recording the outcome, and serve and `rig answer` do that
// from different processes. decisionLock makes the whole sequence one step
// per rig, so two surfaces can't both see an ask unsettled and both win.

// withDecisionLock runs fn holding the rig's decision lock.
func withDecisionLock(basedir string, fn func() error) error {
	if err := os.MkdirAll(filepath.Join(basedir, ".rig"), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(basedir, ".rig", "decisions.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }()
	return fn()
}

// currentAnswer is the answer that stands for the ask at section: the latest
// one recorded as settling it, or, in a log from before answers were
// settled (or where recording the settle failed), the earliest delivered
// one. Nil means the ask is still open. The board and the refusal check
// both read this, so they can't disagree about whether an ask is answered.
func currentAnswer(cs []rigComment, section string) *rigComment {
	var settled, delivered *rigComment
	for i := range cs {
		c := &cs[i]
		if c.Anchor.Kind != "ask" || c.Anchor.Section != section {
			continue
		}
		if c.Settled {
			settled = c
		}
		if delivered == nil && c.State != commentHeld && c.State != commentFailed {
			delivered = c
		}
	}
	if settled != nil {
		return settled
	}
	return delivered
}

// sameAnswer says whether two answers say the same thing, ignoring case,
// spacing, and the "Choice: " label the window adds.
func sameAnswer(a, b string) bool {
	norm := func(s string) string {
		s = strings.TrimPrefix(strings.TrimSpace(s), "Choice: ")
		return strings.ToLower(strings.Join(strings.Fields(s), " "))
	}
	return norm(a) == norm(b)
}

// askName is the ask's id as its anchor label carries it ("Ask push: ...").
func askName(c *rigComment) string {
	ask := strings.TrimPrefix(c.Anchor.Label, "Ask ")
	if i := strings.Index(ask, ":"); i > 0 {
		ask = ask[:i]
	}
	return ask
}

func answerWords(c *rigComment) string {
	return strings.TrimPrefix(c.Body, "Choice: ")
}

func answerWhen(c *rigComment) string {
	return c.At.Local().Format("Mon 15:04")
}

// duplicateError tells whoever repeated an answer that it's already the
// decision, and how it was given.
func duplicateError(c *rigComment) error {
	return fmt.Errorf("ask %s already has that answer: %q %s at %s", askName(c),
		answerWords(c), viaPhrase(c.Via, c.From), answerWhen(c))
}

// askOnPages says whether the ask at section is still on the rig's pages:
// an answer to one that was reworded or removed answers a question nobody
// is asking any more, and mustn't be delivered as if it did.
func askOnPages(basedir, section string) (bool, error) {
	asks, err := readAsks(basedir)
	if err != nil {
		return false, err
	}
	for _, a := range asks {
		if a.Mark == section || (a.Mark == "" && a.ID == section) {
			return true, nil
		}
	}
	return false, nil
}
