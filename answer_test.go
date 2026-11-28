package main

import (
	"strings"
	"testing"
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

func TestAWindowAnswerSettlesItsAskAndASecondIsRefused(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	stubDelivery(t)

	first, err := addComment(basedir, askAnchorFor(pushAsk), "", "Choice: go", "")
	if err != nil {
		t.Fatal(err)
	}
	if first.Via != viaWindow {
		t.Errorf("an ask's answer from serve is via %q, want %q", first.Via, viaWindow)
	}
	// Held isn't decided: Paul can still discard it.
	if s := settledAnswer(readComments(basedir), pushAsk.Mark); s != nil {
		t.Fatalf("a held answer settled its ask")
	}
	if _, err := sendComments(rig, nil); err != nil {
		t.Fatal(err)
	}
	s := settledAnswer(readComments(basedir), pushAsk.Mark)
	if s == nil || s.ID != first.ID {
		t.Fatalf("settled by %+v, want %s", s, first.ID)
	}

	_, err = addComment(basedir, askAnchorFor(pushAsk), "", "Choice: hold", "")
	if err == nil || !strings.Contains(err.Error(), `already settled: "go" in the web window`) {
		t.Fatalf("second answer: %v, want a refusal naming the first", err)
	}
}

func TestAHeldAnswerIsRefusedOnceThePaneSettledTheAsk(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	d := stubDelivery(t)
	stubAsks(t, pushAsk)

	held, err := addComment(basedir, askAnchorFor(pushAsk), "", "Choice: hold", "")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := addComment(basedir, commentAnchor{Kind: "text", Label: "something"}, "", "and this", "")
	if _, err := answerInPane(rig, "push", "go"); err != nil {
		t.Fatal(err)
	}

	// The unrelated comment still goes; the stale answer doesn't.
	if _, err := sendComments(rig, nil); err != nil {
		t.Fatal(err)
	}
	if len(d.texts) != 1 || strings.Contains(d.texts[0], held.ID) || !strings.Contains(d.texts[0], other.ID) {
		t.Fatalf("delivered %q, want only %s", d.texts, other.ID)
	}
	for _, c := range readComments(basedir) {
		if c.ID == held.ID && (c.State != commentFailed || !strings.Contains(c.Error, "in the rig's pane")) {
			t.Errorf("stale answer is %s (%q), want failed naming the pane", c.State, c.Error)
		}
	}
}

func TestAPaneAnswerIsSettledAndHandledAtOnce(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	d := stubDelivery(t)
	stubAsks(t, rectoAsk{ID: "other", Kind: "ask", Mark: "m2"}, pushAsk)

	c, err := answerInPane(rig, "push", "GO")
	if err != nil {
		t.Fatal(err)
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

	if _, err := answerInPane(rig, "push", "hold"); err == nil {
		t.Error("a second pane answer was accepted")
	}
	if _, err := answerInPane(rig, "pusj", "go"); err == nil || !strings.Contains(err.Error(), "they have: other, push") {
		t.Errorf("unknown ask: %v, want the asks that are there", err)
	}
}

func TestARelayedAnswerReachesTheAgentAsTheRelayersAndSettles(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	d := stubDelivery(t)
	stubAsks(t, pushAsk)
	cos := rigSender{name: "cos-2026-11-28", addr: "rig:cos-2026-11-28"}

	c, err := relayAnswer(rig, "push", "go, but skip the docs commit", cos)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.texts) != 1 || d.senders[0] != cos.name {
		t.Fatalf("delivered %q from %q", d.texts, d.senders)
	}
	if !strings.Contains(d.texts[0], "cos-2026-11-28 relayed Paul's answer") || !strings.Contains(d.texts[0], "go, but skip the docs commit") {
		t.Errorf("relay message reads %q", d.texts[0])
	}
	s := settledAnswer(readComments(basedir), pushAsk.Mark)
	if s == nil || s.ID != c.ID || s.Via != viaRelay || s.From != cos.name {
		t.Fatalf("settled by %+v", s)
	}

	// The dj case: Paul already answered in the pane, so cos's relay of
	// the same go is refused with the decision it would have duplicated.
	_, err = relayAnswer(rig, "push", "go", cos)
	if err == nil || !strings.Contains(err.Error(), "relayed by cos-2026-11-28") {
		t.Errorf("second relay: %v", err)
	}
}

func TestTwoAnswersInOneSendLetTheLaterDecide(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	stubDelivery(t)
	addComment(basedir, askAnchorFor(pushAsk), "", "Choice: go", "")
	later, _ := addComment(basedir, askAnchorFor(pushAsk), "", "Choice: hold", "")
	if _, err := sendComments(rig, nil); err != nil {
		t.Fatal(err)
	}
	if s := settledAnswer(readComments(basedir), pushAsk.Mark); s == nil || s.ID != later.ID {
		t.Errorf("settled by %+v, want the later answer %s", s, later.ID)
	}
}
