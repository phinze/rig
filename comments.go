package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Comments are what the person sends the agent from the web window: a
// selection on the page (a diff span, a tour passage, any text) plus what
// they want done about it. Recto renders the page and says what a selection
// is anchored to; rig delivers the comment and tracks where it stands, the
// agent marking each one with `rig ack`.
//
// Comments scatter and answers gather. A comment is held until sent, so a
// reading pass can leave several and send them as one message. The agent
// doesn't answer each in kind: an ack only says "on it" or "handled", and
// anything worth reading goes in the rig's briefing, the one page recto
// renders to organize the person's attention.
//
// The log is .rig/comments.jsonl, append-only events folded into each
// comment's current state. Serve and `rig ack` write it from different
// processes, so each append takes a lock, the same as the message log.
//
// Answers to asks live in this log too, anchored to the ask's mark
// ({kind: "ask", section: mark}), and the log is the record of what was
// decided (see decisions.go). Answers given outside the window (in the rig's
// pane, or relayed by another rig) enter through `rig answer`, so every
// surface reads one record of decisions.

// commentStates, in the order a request moves through them.
const (
	commentHeld    = "held"
	commentSent    = "sent"
	commentFailed  = "failed" // delivery failed; still sendable
	commentStarted = "start"
	commentDone    = "done"
)

// Surfaces where an ask can be answered. The window and chief-of-staff pages
// post through serve; pane and relayed answers enter through `rig answer`.
const (
	viaWindow = "window"
	viaCoS    = "cos-page"
	viaPane   = "pane"
	viaRelay  = "relay"
)

// commentAnchor is what a comment is about, as the page described it. Label
// is the human-readable form shown to both sides; the rest lets a page find
// the spot again.
type commentAnchor struct {
	Kind    string `json:"kind"`              // diff | tour | text
	Repo    string `json:"repo,omitempty"`    // the repo's dir in the rig; empty for the rig as a whole
	Path    string `json:"path,omitempty"`    // file, for a diff anchor
	Start   int    `json:"start,omitempty"`   // new-side lines, for a diff anchor
	End     int    `json:"end,omitempty"`     //
	Section string `json:"section,omitempty"` // heading, for a tour anchor; the view shown, for a diff anchor
	Label   string `json:"label"`
	// Stamp is Recto's record of a diff anchor's lines (the change that owns
	// them, the commit it was, the lines there, their text), taken when the
	// comment is made, so the window can mark the lines after an amend moves
	// them and the agent knows which change they belong to. Opaque to rig.
	Stamp json.RawMessage `json:"stamp,omitempty"`
}

// stampDiffAnchor asks Recto to stamp a diff anchor's lines in its repo, in
// the view the page showed them in, best effort: a git repository, an older
// recto, or lines that aren't there leave the comment as plain lines, which
// is how every comment used to work. A stamp whose lines don't hold what was
// selected (the code moved while the comment was being written) is dropped
// rather than kept pointing at something else.
var stampDiffAnchor = func(basedir string, a *commentAnchor, quote string) {
	if a.Kind != "diff" || a.Repo == "" || a.Path == "" || a.Start <= 0 || strings.Contains(a.Repo, "/") {
		return
	}
	end := a.End
	if end < a.Start {
		end = a.Start
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	args := []string{"stamp", fmt.Sprintf("%s:%d-%d", a.Path, a.Start, end)}
	if a.Section != "" {
		args = append(args, "--at", a.Section)
	}
	cmd := exec.CommandContext(ctx, "recto", args...)
	cmd.Dir = filepath.Join(basedir, a.Repo)
	out, err := cmd.Output()
	if err != nil || !json.Valid(out) || !stampMatchesQuote(out, quote) {
		return
	}
	a.Stamp = json.RawMessage(strings.TrimSpace(string(out)))
}

// stampMatchesQuote says whether a stamp's lines are the ones selected: some
// line of its snippet, of any substance, appears in the selection. A
// selection can start or end mid-line, so not every line has to.
func stampMatchesQuote(raw []byte, quote string) bool {
	var s struct {
		Snippet []string `json:"snippet"`
	}
	if json.Unmarshal(raw, &s) != nil {
		return false
	}
	if strings.TrimSpace(quote) == "" {
		return true
	}
	for _, line := range s.Snippet {
		if line = strings.TrimSpace(line); len(line) >= 4 && strings.Contains(quote, line) {
			return true
		}
	}
	return false
}

// stampChange is the change a stamped anchor's lines belong to, short.
func stampChange(raw json.RawMessage) string {
	var s struct {
		Change string `json:"change"`
	}
	if json.Unmarshal(raw, &s) != nil || s.Change == "" {
		return ""
	}
	if len(s.Change) > 8 {
		return s.Change[:8]
	}
	return s.Change
}

type commentEvent struct {
	V      int            `json:"v"`
	At     time.Time      `json:"at"`
	Type   string         `json:"type"` // comment | send | ack | discard | settle
	ID     string         `json:"id,omitempty"`
	IDs    []string       `json:"ids,omitempty"` // send
	Anchor *commentAnchor `json:"anchor,omitempty"`
	Quote  string         `json:"quote,omitempty"`
	Body   string         `json:"body,omitempty"`
	Client string         `json:"client,omitempty"`
	State  string         `json:"state,omitempty"` // ack
	Error  string         `json:"error,omitempty"` // send that failed
	Via    string         `json:"via,omitempty"`   // an ask's answer: where it was given
	From   string         `json:"from,omitempty"`  // a relayed answer: the rig that relayed it
	// Supersedes, on a settle, is the answer this one replaced: Paul changed
	// his mind.
	Supersedes string `json:"supersedes,omitempty"`
}

// rigComment is one comment folded to where it stands now.
type rigComment struct {
	ID      string        `json:"id"`
	State   string        `json:"state"`
	Anchor  commentAnchor `json:"anchor"`
	Quote   string        `json:"quote,omitempty"`
	Body    string        `json:"body"`
	Error   string        `json:"error,omitempty"` // why the last send failed
	Via     string        `json:"via,omitempty"`
	From    string        `json:"from,omitempty"`
	Settled bool          `json:"settled,omitempty"` // the answer that decided its ask
	// Supersedes is the earlier answer a settled one replaced.
	Supersedes string    `json:"supersedes,omitempty"`
	At         time.Time `json:"at"`
	Updated    time.Time `json:"updated"`
}

func commentsPath(basedir string) string {
	return filepath.Join(basedir, ".rig", "comments.jsonl")
}

func appendCommentEvent(basedir string, ev commentEvent) error {
	if err := os.MkdirAll(filepath.Join(basedir, ".rig"), 0o755); err != nil {
		return err
	}
	ev.V = 1
	if ev.At.IsZero() {
		ev.At = time.Now()
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(commentsPath(basedir), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }()
	_, err = f.Write(append(line, '\n'))
	return err
}

// readComments folds the log, oldest first. A line that doesn't parse is
// skipped: an appender killed mid-write leaves one, and the rest still count.
func readComments(basedir string) []rigComment {
	raw, err := os.ReadFile(commentsPath(basedir))
	if err != nil {
		return nil
	}
	var out []rigComment
	index := map[string]int{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		var ev commentEvent
		if line == "" || json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "comment":
			if ev.Anchor == nil || ev.ID == "" {
				continue
			}
			index[ev.ID] = len(out)
			out = append(out, rigComment{
				ID: ev.ID, State: commentHeld, Anchor: *ev.Anchor,
				Quote: ev.Quote, Body: ev.Body, Via: ev.Via, From: ev.From,
				At: ev.At, Updated: ev.At,
			})
		case "settle":
			if i, ok := index[ev.ID]; ok {
				out[i].Settled, out[i].Supersedes = true, ev.Supersedes
			}
		case "send":
			for _, id := range ev.IDs {
				if i, ok := index[id]; ok {
					c := &out[i]
					if ev.Error != "" {
						c.State, c.Error = commentFailed, ev.Error
					} else {
						c.State, c.Error = commentSent, ""
					}
					c.Updated = ev.At
				}
			}
		case "ack":
			if i, ok := index[ev.ID]; ok {
				out[i].State, out[i].Updated = ev.State, ev.At
			}
		case "discard":
			if i, ok := index[ev.ID]; ok {
				out = slices.Delete(out, i, i+1)
				delete(index, ev.ID)
				for id, j := range index {
					if j > i {
						index[id] = j - 1
					}
				}
			}
		}
	}
	return out
}

// newCommentID is short enough to type in `rig ack`, and unique in its rig.
func newCommentID(existing []rigComment) (string, error) {
	for range 20 {
		b := make([]byte, 3)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		id := "c" + hex.EncodeToString(b)[:5]
		if !slices.ContainsFunc(existing, func(c rigComment) bool { return c.ID == id }) {
			return id, nil
		}
	}
	return "", fmt.Errorf("couldn't find a free comment id")
}

func viaPhrase(via, from string) string {
	switch via {
	case viaPane:
		return "in the rig's pane"
	case viaRelay:
		return "relayed by " + from
	case viaCoS:
		return "on the chief of staff page"
	default:
		return "in the web window"
	}
}

// addComment records a held comment, refusing an answer that repeats the
// one already deciding its ask.
func addComment(basedir string, anchor commentAnchor, quote, body, client string) (rigComment, error) {
	return addAnswer(basedir, anchor, quote, body, client, "", "")
}

// addAnswer is addComment with provenance: via names the surface where an ask
// was answered, and from names the rig that relayed it.
func addAnswer(basedir string, anchor commentAnchor, quote, body, client, via, from string) (rigComment, error) {
	var c rigComment
	err := withDecisionLock(basedir, func() error {
		var err error
		c, err = addAnswerLocked(basedir, anchor, quote, body, client, via, from)
		return err
	})
	return c, err
}

func addAnswerLocked(basedir string, anchor commentAnchor, quote, body, client, via, from string) (rigComment, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return rigComment{}, fmt.Errorf("a comment needs something to say")
	}
	if strings.TrimSpace(anchor.Label) == "" {
		return rigComment{}, fmt.Errorf("a comment needs an anchor")
	}
	existing := readComments(basedir)
	if anchor.Kind == "ask" {
		if via == "" {
			via = viaWindow
		}
		// A different answer is Paul changing his mind, and goes through
		// as a correction when it's sent; the same one again is refused now.
		if cur := currentAnswer(existing, anchor.Section); cur != nil && sameAnswer(cur.Body, body) {
			return rigComment{}, duplicateError(cur)
		}
	}
	id, err := newCommentID(existing)
	if err != nil {
		return rigComment{}, err
	}
	stampDiffAnchor(basedir, &anchor, quote)
	ev := commentEvent{Type: "comment", ID: id, Anchor: &anchor, Quote: quote, Body: body, Client: client, Via: via, From: from, At: time.Now()}
	if err := appendCommentEvent(basedir, ev); err != nil {
		return rigComment{}, err
	}
	return rigComment{ID: id, State: commentHeld, Anchor: anchor, Quote: quote, Body: body, Via: via, From: from, At: ev.At, Updated: ev.At}, nil
}

// maxQuote keeps one long selection from drowning the comments around it.
// The anchor still says where the rest is.
const maxQuote = 1500

// commentMessage is what the agent reads: what to do with these, then each
// comment with its id, anchor, the quoted selection, and what was said. An
// answer that changes an earlier one says so first, since the agent may
// already be acting on the earlier one.
func commentMessage(cs []rigComment, replaced map[string]*rigComment) string {
	var b strings.Builder
	if len(cs) == 1 && cs[0].Via == viaRelay {
		fmt.Fprintf(&b, "%s relayed Paul's answer to one of your asks, in his words. It's recorded\n", cs[0].From)
		b.WriteString("as settled, so act on it, then mark it `rig ack ID done`. What he should\n")
		b.WriteString("read about it goes in the briefing: `recto brief --group \"$RIG_BASEDIR\"`.\n")
		fmt.Fprintf(&b, "\n[%s] %s\n", cs[0].ID, cs[0].Anchor.Label)
		if old := replaced[cs[0].ID]; old != nil {
			b.WriteString(correctionNote(old) + "\n")
		}
		b.WriteString(cs[0].Body)
		return b.String()
	}
	if len(cs) == 1 {
		b.WriteString("Paul sent a comment from the web window, on something he selected there.\n")
	} else {
		fmt.Fprintf(&b, "Paul sent %d comments from the web window, each on something he selected there.\n", len(cs))
	}
	b.WriteString("Mark each by id so he can see where it stands: `rig ack ID start` when you\n")
	b.WriteString("take it up, `rig ack ID done` when it's handled. Don't answer each one in a\n")
	b.WriteString("message. What he should read (what each turned into, questions, decisions)\n")
	b.WriteString("goes in the briefing: `recto brief --group \"$RIG_BASEDIR\"`.\n")
	for _, c := range cs {
		fmt.Fprintf(&b, "\n[%s] %s\n", c.ID, c.Anchor.Label)
		// The line numbers were the diff's when he selected them; the change
		// says which work they belong to once later edits move them.
		if change := stampChange(c.Anchor.Stamp); change != "" {
			fmt.Fprintf(&b, "(lines in change %s)\n", change)
		}
		if q := strings.TrimSpace(c.Quote); q != "" {
			if len(q) > maxQuote {
				q = strings.TrimSpace(q[:maxQuote]) + " …"
			}
			for line := range strings.SplitSeq(q, "\n") {
				b.WriteString("> " + line + "\n")
			}
		}
		if old := replaced[c.ID]; old != nil {
			b.WriteString(correctionNote(old) + "\n")
		}
		b.WriteString(c.Body + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// correctionNote tells the agent an answer replaces one it already had.
func correctionNote(old *rigComment) string {
	return fmt.Sprintf("PAUL CHANGED HIS ANSWER. It was %q (%s at %s). Stop acting on that: if you already\n"+
		"started, pause and tell him what was done before going on with his new answer.",
		answerWords(old), viaPhrase(old.Via, old.From), answerWhen(old))
}

// webSender is who a comment comes from: the person, by way of the window.
// Its address isn't a rig, so `rig reply` can say to answer with ack instead.
var webSender = rigSender{name: "Paul (web window)", addr: "web"}

// deliverComments is the transport, swapped out in tests.
var deliverComments = func(target rigInfo, text string, from rigSender) error {
	return deliverRigMessage(target, text, "", from)
}

// sendComments delivers the given comments as one message from the window,
// or every sendable one when ids is empty, and records the outcome either
// way: a failed send stays visible and can be retried.
func sendComments(target rigInfo, ids []string) ([]rigComment, error) {
	return sendCommentsFrom(target, ids, webSender)
}

// sendCommentsFrom is sendComments with an explicit sender, used for relayed
// answers. It decides each ask's answer under the rig's decision lock.
func sendCommentsFrom(target rigInfo, ids []string, from rigSender) ([]rigComment, error) {
	var sent []rigComment
	err := withDecisionLock(target.Path, func() error {
		var err error
		sent, err = sendCommentsLocked(target, ids, from)
		return err
	})
	return sent, err
}

// sendCommentsLocked delivers what's picked, after sorting out the answers
// among it. Of several answers to one ask, only the last goes: the earlier
// ones are Paul changing his mind before sending, so they're dropped rather
// than handed to the agent to act on. An answer to an ask no longer on the
// rig's pages, or one repeating the standing answer, is refused and kept, so
// the window shows why. One that differs from the standing answer goes as a
// correction. The answers that go out settle their asks.
func sendCommentsLocked(target rigInfo, ids []string, from rigSender) ([]rigComment, error) {
	all := readComments(target.Path)
	var picked []rigComment
	lastForAsk := map[string]string{}
	for _, c := range all {
		sendable := c.State == commentHeld || c.State == commentFailed
		if !sendable || (len(ids) > 0 && !slices.Contains(ids, c.ID)) {
			continue
		}
		picked = append(picked, c)
		if c.Anchor.Kind == "ask" {
			lastForAsk[c.Anchor.Section] = c.ID
		}
	}

	var going []rigComment
	refused := map[string][]string{} // reason -> ids
	replaced := map[string]*rigComment{}
	for _, c := range picked {
		if c.Anchor.Kind != "ask" {
			going = append(going, c)
			continue
		}
		if lastForAsk[c.Anchor.Section] != c.ID {
			if err := appendCommentEvent(target.Path, commentEvent{Type: "discard", ID: c.ID}); err != nil {
				return nil, err
			}
			continue
		}
		on, err := askOnPages(target.Path, c.Anchor.Section)
		switch {
		case err != nil:
			reason := fmt.Sprintf("couldn't check the ask is still asked: %v", err)
			refused[reason] = append(refused[reason], c.ID)
			continue
		case !on:
			reason := fmt.Sprintf("ask %s is no longer on the rig's pages (it was reworded or removed); answer the current version", askName(&c))
			refused[reason] = append(refused[reason], c.ID)
			continue
		}
		if cur := currentAnswer(all, c.Anchor.Section); cur != nil {
			if sameAnswer(cur.Body, c.Body) {
				reason := duplicateError(cur).Error()
				refused[reason] = append(refused[reason], c.ID)
				continue
			}
			replaced[c.ID] = cur
		}
		going = append(going, c)
	}

	var firstRefusal error
	for reason, rids := range refused {
		if err := appendCommentEvent(target.Path, commentEvent{Type: "send", IDs: rids, Error: reason}); err != nil {
			return nil, err
		}
		if firstRefusal == nil {
			firstRefusal = fmt.Errorf("%s", reason)
		}
	}
	if len(going) == 0 {
		if firstRefusal != nil {
			return nil, firstRefusal
		}
		return nil, fmt.Errorf("nothing waiting to send")
	}
	sent := make([]string, len(going))
	for i, c := range going {
		sent[i] = c.ID
	}
	err := deliverComments(target, commentMessage(going, replaced), from)
	ev := commentEvent{Type: "send", IDs: sent}
	if err != nil {
		ev.Error = err.Error()
	}
	if logErr := appendCommentEvent(target.Path, ev); logErr != nil && err == nil {
		err = fmt.Errorf("delivered, but recording it failed: %w", logErr)
	}
	if err == nil {
		err = settleAnswers(target.Path, going, replaced)
	}
	return going, err
}

// settleAnswers records delivered answers as the ones now deciding their
// asks, naming any answer each replaced.
func settleAnswers(basedir string, delivered []rigComment, replaced map[string]*rigComment) error {
	for _, c := range delivered {
		if c.Anchor.Kind != "ask" {
			continue
		}
		ev := commentEvent{Type: "settle", ID: c.ID}
		if old := replaced[c.ID]; old != nil {
			ev.Supersedes = old.ID
		}
		if err := appendCommentEvent(basedir, ev); err != nil {
			return fmt.Errorf("delivered, but recording the decision failed: %w", err)
		}
	}
	return nil
}

// discardComment drops a comment that hasn't gone out.
func discardComment(basedir, id string) error {
	for _, c := range readComments(basedir) {
		if c.ID != id {
			continue
		}
		if c.State != commentHeld && c.State != commentFailed {
			return fmt.Errorf("%s has already been sent", id)
		}
		return appendCommentEvent(basedir, commentEvent{Type: "discard", ID: id})
	}
	return fmt.Errorf("no comment %s in this rig", id)
}

func runAck(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: rig ack ID start|done (what to say goes in the briefing: recto brief)")
	}
	id, state := args[0], args[1]
	switch state {
	case commentStarted, commentDone:
	default:
		return fmt.Errorf("rig ack: state is start or done, not %q", state)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	basedir, err := findBasedir(cwd)
	if err != nil {
		return fmt.Errorf("rig ack runs inside the rig whose comment it answers: %w", err)
	}
	for _, c := range readComments(basedir) {
		if c.ID != id {
			continue
		}
		if c.State == commentHeld || c.State == commentFailed {
			return fmt.Errorf("%s was never delivered, so there's nothing to answer", id)
		}
		if err := appendCommentEvent(basedir, commentEvent{Type: "ack", ID: id, State: state}); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "rig: %s is %s\n", id, state)
		return nil
	}
	return fmt.Errorf("no comment %s in this rig", id)
}
