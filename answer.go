package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// `rig answer` records an answer Paul gave outside the window: either typed in
// the asking rig's own pane, or told to another rig (like the chief of staff)
// that relays his words. Recording it in the rig's comment log alongside
// window answers marks the ask settled across every surface, so a later answer
// from anywhere is refused with what settled it rather than acted on twice.
//
// Recto owns the asks and the version mark on each one. Reading them via
// `recto asks` ensures a reworded ask gets a new mark here just as it does on
// the page.

// rectoAsk is an ask from `recto asks` JSON output.
type rectoAsk struct {
	Doc      string   `json:"doc"`
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Mark     string   `json:"mark"`
	Question string   `json:"question"`
	Choices  []string `json:"choices"`
}

// readAsks lists a rig's asks via `recto asks`. Overridden in tests.
var readAsks = func(basedir string) ([]rectoAsk, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "recto", "asks", "--group", basedir).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return nil, fmt.Errorf("recto asks: %s", strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("recto asks: %w", err)
	}
	var doc struct {
		Asks []rectoAsk `json:"asks"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("recto asks printed something rig can't read: %w", err)
	}
	return doc.Asks, nil
}

func runAnswer(args []string) error {
	const usage = "usage: rig answer [RIG] ASK ANSWER (Paul's words; quote them as one argument)"
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	own := ""
	if cwd, err := os.Getwd(); err == nil && forwardedSender == nil {
		if basedir, err := findBasedir(cwd); err == nil {
			own = basedir
		}
	}
	var query, ask, text string
	switch len(args) {
	case 2:
		if own == "" {
			return fmt.Errorf("outside a rig, name the rig whose ask this answers\n%s", usage)
		}
		ask, text = args[0], args[1]
	case 3:
		query, ask, text = args[0], args[1], args[2]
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
			return forward(*t.remote, "answer", t.remote.row.ID, ask, text)
		}
		target = *t.local
	}

	// Running inside the target rig means Paul answered in its pane, since
	// nothing else in that directory takes his input. Any other caller is
	// relaying.
	if target.Path == own {
		c, err := answerInPane(target, ask, text)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "rig: ask %s settled in the pane (%s)\n", ask, c.ID)
		return nil
	}
	sender := currentSender()
	c, err := relayAnswer(target, ask, text, sender)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "rig: ask %s on %s settled, relayed for Paul (%s)\n", ask, target.ID, c.ID)
	return nil
}

// askAnchor looks up an ask on the rig's pages and builds the same comment
// anchor the window uses, so the page renders it as settled.
func askAnchor(basedir, id string) (commentAnchor, rectoAsk, error) {
	asks, err := readAsks(basedir)
	if err != nil {
		return commentAnchor{}, rectoAsk{}, err
	}
	var ids []string
	for _, a := range asks {
		if a.ID != id {
			ids = append(ids, a.ID)
			continue
		}
		section := a.Mark
		if section == "" {
			section = a.ID // fallback for asks without a mark
		}
		label := "Ask " + a.ID + ": " + firstLine(a.Question)
		return commentAnchor{Kind: "ask", Section: section, Label: label}, a, nil
	}
	if len(ids) == 0 {
		return commentAnchor{}, rectoAsk{}, fmt.Errorf("no ask %q on this rig's pages, which have no asks", id)
	}
	return commentAnchor{}, rectoAsk{}, fmt.Errorf("no ask %q on this rig's pages (they have: %s)", id, strings.Join(ids, ", "))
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

// answerInPane records a pane answer, settling and acking it done at once. No
// delivery is needed because the agent recording it already has Paul's words.
func answerInPane(target rigInfo, ask, text string) (rigComment, error) {
	anchor, a, err := askAnchor(target.Path, ask)
	if err != nil {
		return rigComment{}, err
	}
	c, err := addAnswer(target.Path, anchor, "", answerBody(a, text), "", viaPane, "")
	if err != nil {
		return rigComment{}, err
	}
	if err := settleAnswers(target.Path, []rigComment{c}); err != nil {
		return rigComment{}, err
	}
	if err := appendCommentEvent(target.Path, commentEvent{Type: "ack", ID: c.ID, State: commentDone}); err != nil {
		return rigComment{}, err
	}
	return c, nil
}

// relayAnswer records Paul's quoted answer from another rig and delivers it to
// the target rig's agent, which settles the ask on delivery. A relay never
// decides anything itself: it carries his words.
func relayAnswer(target rigInfo, ask, text string, from rigSender) (rigComment, error) {
	anchor, a, err := askAnchor(target.Path, ask)
	if err != nil {
		return rigComment{}, err
	}
	c, err := addAnswer(target.Path, anchor, "", answerBody(a, text), "", viaRelay, from.name)
	if err != nil {
		return rigComment{}, err
	}
	if _, err := sendCommentsFrom(target, []string{c.ID}, from); err != nil {
		return c, fmt.Errorf("recorded as %s, but delivering it failed (retry from the window's tray): %w", c.ID, err)
	}
	return c, nil
}
