package main

import (
	"strings"
	"testing"
	"time"
)

// fakeDelivery records what reaches the agent and from whom, instead of
// delivering it.
type fakeDelivery struct {
	texts   []string
	senders []string
}

func stubDelivery(t *testing.T) *fakeDelivery {
	t.Helper()
	d := &fakeDelivery{}
	orig := deliverComments
	deliverComments = func(_ rigInfo, text string, from rigSender) error {
		d.texts = append(d.texts, text)
		d.senders = append(d.senders, from.name)
		return nil
	}
	t.Cleanup(func() { deliverComments = orig })
	return d
}

func stubAsks(t *testing.T, asks ...rectoAsk) {
	t.Helper()
	orig := readAsks
	readAsks = func(string) ([]rectoAsk, error) { return asks, nil }
	t.Cleanup(func() { readAsks = orig })
}

var pushAsk = rectoAsk{Doc: "brief", ID: "push", Kind: "ask", Mark: "m111111111111", Question: "Push both?\nThey're tested.", Choices: []string{"go", "hold"}}

func askAnchorFor(a rectoAsk) commentAnchor {
	return commentAnchor{Kind: "ask", Section: a.Mark, Label: "Ask " + a.ID + ": " + firstLine(a.Question)}
}

func TestAWindowAnswerSettlesItsAskAndARepeatIsRefused(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	stubDelivery(t)
	stubAsks(t, pushAsk)

	first, err := addComment(basedir, askAnchorFor(pushAsk), "", "Choice: go", "")
	if err != nil {
		t.Fatal(err)
	}
	if first.Via != viaWindow {
		t.Errorf("an ask's answer from serve is via %q, want %q", first.Via, viaWindow)
	}
	// Held isn't decided: Paul can still discard it.
	if c := currentAnswer(readComments(basedir), pushAsk.Mark); c != nil {
		t.Fatalf("a held answer decided its ask")
	}
	if _, err := sendComments(rig, nil); err != nil {
		t.Fatal(err)
	}
	if c := currentAnswer(readComments(basedir), pushAsk.Mark); c == nil || c.ID != first.ID {
		t.Fatalf("decided by %+v, want %s", c, first.ID)
	}
	_, err = addComment(basedir, askAnchorFor(pushAsk), "", "Choice: GO", "")
	if err == nil || !strings.Contains(err.Error(), `already has that answer: "go" in the web window`) {
		t.Fatalf("repeat answer: %v, want a refusal naming the first", err)
	}
}

func TestADifferentLaterAnswerIsACorrectionTheAgentMustStopFor(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	d := stubDelivery(t)
	stubAsks(t, pushAsk)

	if _, err := relayAnswer(rig, "push", "", "go", rigSender{name: "cos-1"}); err != nil {
		t.Fatal(err)
	}
	hold, err := addComment(basedir, askAnchorFor(pushAsk), "", "Choice: hold", "")
	if err != nil {
		t.Fatalf("a different later answer was refused: %v", err)
	}
	if _, err := sendComments(rig, nil); err != nil {
		t.Fatal(err)
	}
	if len(d.texts) != 2 || !strings.Contains(d.texts[1], "PAUL CHANGED HIS ANSWER. It was \"go\" (relayed by cos-1") {
		t.Fatalf("correction delivered as %q", d.texts)
	}
	cur := currentAnswer(readComments(basedir), pushAsk.Mark)
	if cur == nil || cur.ID != hold.ID || cur.Supersedes == "" {
		t.Fatalf("standing answer %+v, want %s superseding the go", cur, hold.ID)
	}
}

func TestOnlyOneWriterWinsARace(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	stubAsks(t, pushAsk)
	// The window's answer is mid-delivery when the pane records the same go.
	// The pane has to wait for the send to finish, then see it as decided.
	pane := make(chan error, 1)
	orig := deliverComments
	deliverComments = func(rigInfo, string, rigSender) error {
		go func() { _, _, err := answerInPane(rig, "push", "", "go"); pane <- err }()
		select {
		case <-pane:
			t.Error("the pane answer didn't wait for the window's send to finish")
		case <-time.After(100 * time.Millisecond):
		}
		return nil
	}
	t.Cleanup(func() { deliverComments = orig })
	addComment(basedir, askAnchorFor(pushAsk), "", "Choice: go", "")
	if _, err := sendComments(rig, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-pane:
		if err == nil || !strings.Contains(err.Error(), "already has that answer") {
			t.Errorf("pane answer after the window's: %v, want refused as a repeat", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pane answer never finished")
	}
}

func TestAHeldAnswerIsRefusedOnceThePaneSettledTheSameWay(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	d := stubDelivery(t)
	stubAsks(t, pushAsk)

	held, err := addComment(basedir, askAnchorFor(pushAsk), "", "Choice: go", "")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := addComment(basedir, commentAnchor{Kind: "text", Label: "something"}, "", "and this", "")
	if _, _, err := answerInPane(rig, "push", "", "go"); err != nil {
		t.Fatal(err)
	}
	// The unrelated comment still goes; the repeat doesn't.
	if _, err := sendComments(rig, nil); err != nil {
		t.Fatal(err)
	}
	if len(d.texts) != 1 || strings.Contains(d.texts[0], held.ID) || !strings.Contains(d.texts[0], other.ID) {
		t.Fatalf("delivered %q, want only %s", d.texts, other.ID)
	}
	for _, c := range readComments(basedir) {
		if c.ID == held.ID && (c.State != commentFailed || !strings.Contains(c.Error, "in the rig's pane")) {
			t.Errorf("repeat is %s (%q), want failed naming the pane", c.State, c.Error)
		}
	}
}

func TestAnAnswerToAnAskNoLongerAskedIsRefused(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	d := stubDelivery(t)
	stubAsks(t, rectoAsk{Doc: "brief", ID: "push", Kind: "ask", Mark: "m-reworded", Question: "Push all three?"})
	addComment(basedir, askAnchorFor(pushAsk), "", "Choice: go", "")
	_, err := sendComments(rig, nil)
	if err == nil || !strings.Contains(err.Error(), "no longer on the rig's pages") || len(d.texts) != 0 {
		t.Fatalf("send: %v, delivered %q", err, d.texts)
	}
}

func TestOldDeliveredAnswersStillDecide(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	stubAsks(t, pushAsk)
	// An answer from before asks were settled: delivered, no settle event.
	appendCommentEvent(basedir, commentEvent{Type: "comment", ID: "cold01", Anchor: &commentAnchor{Kind: "ask", Section: pushAsk.Mark, Label: "Ask push: Push both?"}, Body: "Choice: go"})
	appendCommentEvent(basedir, commentEvent{Type: "send", IDs: []string{"cold01"}})
	if _, _, err := answerInPane(rig, "push", "", "go"); err == nil {
		t.Error("a repeat of an old delivered answer was accepted")
	}
	if g := openGates([]rectoAsk{pushAsk}, readComments(basedir)); len(g) != 0 {
		t.Errorf("the board shows an answered ask open: %+v", g)
	}
}

func TestAPaneAnswerIsSettledAndHandledAtOnce(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	d := stubDelivery(t)
	stubAsks(t, rectoAsk{ID: "other", Kind: "ask", Mark: "m2"}, pushAsk)

	c, old, err := answerInPane(rig, "push", "", "GO")
	if err != nil || old != nil {
		t.Fatal(err, old)
	}
	if len(d.texts) != 0 {
		t.Errorf("a pane answer was delivered to the agent that recorded it: %q", d.texts)
	}
	got := readComments(basedir)
	if len(got) != 1 {
		t.Fatalf("got %d comments, want 1", len(got))
	}
	g := got[0]
	if g.ID != c.ID || !g.Settled || g.State != commentDone || g.Via != viaPane || g.Body != "Choice: go" {
		t.Errorf("pane answer folded to %+v", g)
	}
	if g.Anchor.Section != pushAsk.Mark || g.Anchor.Label != "Ask push: Push both?" {
		t.Errorf("anchor %+v, want the ask's mark and the window's label", g.Anchor)
	}
	// Changing his mind in the pane replaces it, and says what it replaced.
	if _, old, err := answerInPane(rig, "push", "", "hold"); err != nil || old == nil || old.ID != c.ID {
		t.Errorf("second pane answer: old %+v, err %v", old, err)
	}
	if _, _, err := answerInPane(rig, "pusj", "", "go"); err == nil || !strings.Contains(err.Error(), "they have: other, push") {
		t.Errorf("unknown ask: %v, want the asks that are there", err)
	}
}

func TestAnAnswerNamesTheVersionItSaw(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	stubDelivery(t)
	stubAsks(t, pushAsk,
		rectoAsk{Doc: "brief", ID: "ask1", Kind: "ask", Mark: "mb"},
		rectoAsk{Doc: "plan", ID: "ask1", Kind: "ask", Mark: "mp"})

	if _, err := relayAnswer(rig, "push", "m-old", "go", rigSender{name: "cos-1"}); err == nil || !strings.Contains(err.Error(), "reworded since that version") {
		t.Errorf("stale mark: %v", err)
	}
	if _, err := relayAnswer(rig, "ask1", "", "yes", rigSender{name: "cos-1"}); err == nil || !strings.Contains(err.Error(), "brief (--mark mb), plan (--mark mp)") {
		t.Errorf("ambiguous id: %v", err)
	}
	if _, err := relayAnswer(rig, "ask1", "mp", "yes", rigSender{name: "cos-1"}); err != nil {
		t.Errorf("id with its mark: %v", err)
	}
}

func TestARelayedAnswerReachesTheAgentAsTheRelayersAndSettles(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	d := stubDelivery(t)
	stubAsks(t, pushAsk)
	cos := rigSender{name: "cos-2026-11-28", addr: "rig:cos-2026-11-28"}

	c, err := relayAnswer(rig, "push", pushAsk.Mark, "go, but skip the docs commit", cos)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.texts) != 1 || d.senders[0] != cos.name {
		t.Fatalf("delivered %q from %q", d.texts, d.senders)
	}
	if !strings.Contains(d.texts[0], "cos-2026-11-28 relayed Paul's answer") || !strings.Contains(d.texts[0], "go, but skip the docs commit") {
		t.Errorf("relay message reads %q", d.texts[0])
	}
	cur := currentAnswer(readComments(basedir), pushAsk.Mark)
	if cur == nil || cur.ID != c.ID || cur.Via != viaRelay || cur.From != cos.name {
		t.Fatalf("decided by %+v", cur)
	}
	// The dj case: the same go again is refused, naming the decision.
	_, err = relayAnswer(rig, "push", "", "go, but skip the docs commit", cos)
	if err == nil || !strings.Contains(err.Error(), "relayed by cos-2026-11-28") {
		t.Errorf("repeat relay: %v", err)
	}
}

func TestTwoAnswersInOneSendDeliverOnlyTheLater(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	d := stubDelivery(t)
	stubAsks(t, pushAsk)
	earlier, _ := addComment(basedir, askAnchorFor(pushAsk), "", "Choice: go", "")
	later, _ := addComment(basedir, askAnchorFor(pushAsk), "", "Choice: hold", "")
	if _, err := sendComments(rig, nil); err != nil {
		t.Fatal(err)
	}
	if len(d.texts) != 1 || strings.Contains(d.texts[0], earlier.ID) || !strings.Contains(d.texts[0], later.ID) {
		t.Errorf("delivered %q, want only the later answer", d.texts)
	}
	if c := currentAnswer(readComments(basedir), pushAsk.Mark); c == nil || c.ID != later.ID {
		t.Errorf("decided by %+v, want %s", c, later.ID)
	}
}
