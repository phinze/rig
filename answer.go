package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// `rig answer` records an answer Paul gave outside the window: either typed in
// the asking rig's own pane, or told to another rig (like the chief of staff)
// that relays his words. It lands in the rig's comment log beside window
// answers, so every surface reads the same decision (see decisions.go): a
// repeat of the standing answer is refused, and a different one is recorded
// as Paul changing his mind.
//
// Recto owns the asks and the version mark on each one. An answer names the
// ask by id and, when the caller saw a particular version (cos reading the
// board), by mark too, so a question reworded since Paul saw it isn't
// answered with words meant for the old one.

// rectoAsk is an ask from `recto asks` JSON output.
type rectoAsk struct {
	Doc      string   `json:"doc"`
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Mark     string   `json:"mark"`
	Question string   `json:"question"`
	Choices  []string `json:"choices"`
	Pick     string   `json:"pick"`
	Group    string   `json:"group"` // the basedir it came from, when several were asked
}

// readAsks lists one rig's asks, failing when Recto can't read them rather
// than answering "none". Overridden in tests.
var readAsks = func(basedir string) ([]rectoAsk, error) {
	asks, errs, err := rectoAsks([]string{basedir}, 10*time.Second)
	if err != nil {
		return nil, err
	}
	if e := errs[basedir]; e != "" {
		return nil, fmt.Errorf("recto asks: %s", e)
	}
	return asks[basedir], nil
}

func runAnswer(args []string) error {
	const usage = "usage: rig answer [RIG] ASK ANSWER [--mark MARK] (Paul's words; quote them as one argument)"
	var pos []string
	mark := ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--":
			pos = append(pos, args[i+1:]...)
			i = len(args)
		case args[i] == "--mark" && i+1 < len(args):
			mark = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--mark="):
			mark = strings.TrimPrefix(args[i], "--mark=")
		default:
			pos = append(pos, args[i])
		}
	}
	own := ""
	if cwd, err := os.Getwd(); err == nil && forwardedSender == nil {
		if basedir, err := findBasedir(cwd); err == nil {
			own = basedir
		}
	}
	var query, ask, text string
	switch len(pos) {
	case 2:
		if own == "" {
			return fmt.Errorf("outside a rig, name the rig whose ask this answers\n%s", usage)
		}
		ask, text = pos[0], pos[1]
	case 3:
		query, ask, text = pos[0], pos[1], pos[2]
	default:
		return fmt.Errorf("%s", usage)
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("an answer needs Paul's words\n%s", usage)
	}

	var target rigInfo
	if query == "" {
		m, err := readManifest(own)
		if err != nil {
			return err
		}
		target = rigInfo{ID: m.ID, Path: own}
	} else {
		t, err := resolveTarget(query)
		if err != nil {
			return err
		}
		if t.remote != nil {
			argv := []string{"answer", t.remote.row.ID, ask, text}
			if mark != "" {
				argv = append(argv, "--mark", mark)
			}
			return forward(*t.remote, argv...)
		}
		target = *t.local
	}

	// Running inside the target rig means Paul answered in its pane, since
	// nothing else in that directory takes his input. Any other caller is
	// relaying.
	if target.Path == own {
		c, old, err := answerInPane(target, ask, mark, text)
		if err != nil {
			return err
		}
		refreshRexGates(target.Path)
		if old != nil {
			// The agent recording this is the one that has to change course.
			fmt.Println(correctionNote(old))
			fmt.Fprintf(os.Stderr, "rig: ask %s now %q, replacing %q (%s)\n", ask, answerWords(&c), answerWords(old), c.ID)
			return nil
		}
		fmt.Fprintf(os.Stderr, "rig: ask %s settled in the pane (%s)\n", ask, c.ID)
		return nil
	}
	sender := currentSender()
	c, err := relayAnswer(target, ask, mark, text, sender)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "rig: ask %s on %s settled, relayed for Paul (%s)\n", ask, target.ID, c.ID)
	refreshRexGates(target.Path)
	return nil
}

// askAnchor looks up an ask on the rig's pages and builds the same comment
// anchor the window uses, so the page renders it as settled. With a mark,
// that exact version has to still be there. Without one, the id has to name
// a single ask: Recto numbers unnamed asks per page, so ask1 can be on two.
func askAnchor(basedir, id, mark string) (commentAnchor, rectoAsk, error) {
	asks, err := readAsks(basedir)
	if err != nil {
		return commentAnchor{}, rectoAsk{}, err
	}
	var matches []rectoAsk
	var ids []string
	for _, a := range asks {
		if a.ID == id {
			matches = append(matches, a)
		} else {
			ids = append(ids, a.ID)
		}
	}
	var found *rectoAsk
	switch {
	case len(matches) == 0 && len(asks) == 0:
		return commentAnchor{}, rectoAsk{}, fmt.Errorf("no ask %q on this rig's pages, which have no asks", id)
	case len(matches) == 0:
		return commentAnchor{}, rectoAsk{}, fmt.Errorf("no ask %q on this rig's pages (they have: %s)", id, strings.Join(ids, ", "))
	case mark != "":
		for i := range matches {
			if matches[i].Mark == mark {
				found = &matches[i]
			}
		}
		if found == nil {
			return commentAnchor{}, rectoAsk{}, fmt.Errorf("ask %s was reworded since that version (now: %q); show Paul the current question", id, firstLine(matches[0].Question))
		}
	case len(matches) > 1:
		var where []string
		for _, a := range matches {
			where = append(where, a.Doc+" (--mark "+a.Mark+")")
		}
		return commentAnchor{}, rectoAsk{}, fmt.Errorf("ask %s is on more than one page: %s", id, strings.Join(where, ", "))
	default:
		found = &matches[0]
	}
	section := found.Mark
	if section == "" {
		section = found.ID // fallback for asks without a mark
	}
	label := "Ask " + found.ID + ": " + firstLine(found.Question)
	return commentAnchor{Kind: "ask", Section: section, Label: label}, *found, nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(line); len(r) > 80 {
		line = string(r[:80]) + "…"
	}
	return line
}

// answerBody formats choice matches with the same "Choice: " prefix the window
// uses so every surface parses them identically.
func answerBody(a rectoAsk, text string) string {
	text = strings.TrimSpace(text)
	choices := a.Choices
	if a.Kind == "do" {
		choices = []string{"done"}
	}
	for _, c := range choices {
		if strings.EqualFold(c, text) {
			return "Choice: " + c
		}
	}
	return text
}

// answerInPane records a pane answer, settling and acking it done at once.
// No delivery is needed because the agent recording it already has Paul's
// words. When it differs from the standing answer, it replaces it, and the
// replaced answer comes back so the agent can be told to change course.
func answerInPane(target rigInfo, ask, mark, text string) (rigComment, *rigComment, error) {
	anchor, a, err := askAnchor(target.Path, ask, mark)
	if err != nil {
		return rigComment{}, nil, err
	}
	var c rigComment
	var old *rigComment
	err = withDecisionLock(target.Path, func() error {
		var err error
		if c, err = addAnswerLocked(target.Path, anchor, "", answerBody(a, text), "", viaPane, ""); err != nil {
			return err
		}
		old = currentAnswer(readComments(target.Path), anchor.Section)
		replaced := map[string]*rigComment{}
		if old != nil {
			replaced[c.ID] = old
		}
		if err := settleAnswers(target.Path, []rigComment{c}, replaced); err != nil {
			return err
		}
		return appendCommentEvent(target.Path, commentEvent{Type: "ack", ID: c.ID, State: commentDone})
	})
	return c, old, err
}

// relayAnswer records Paul's quoted answer from another rig and delivers it to
// the target rig's agent, which settles the ask on delivery. A relay never
// decides anything itself: it carries his words.
func relayAnswer(target rigInfo, ask, mark, text string, from rigSender) (rigComment, error) {
	anchor, a, err := askAnchor(target.Path, ask, mark)
	if err != nil {
		return rigComment{}, err
	}
	var c rigComment
	err = withDecisionLock(target.Path, func() error {
		var err error
		if c, err = addAnswerLocked(target.Path, anchor, "", answerBody(a, text), "", viaRelay, from.name); err != nil {
			return err
		}
		if _, err := sendCommentsLocked(target, []string{c.ID}, from); err != nil {
			return fmt.Errorf("recorded as %s, but not delivered: %w", c.ID, err)
		}
		return nil
	})
	return c, err
}
