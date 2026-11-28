package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func stubGroupAsks(t *testing.T, f func([]string) (map[string][]rectoAsk, map[string]string, error)) {
	t.Helper()
	orig := readGroupAsks
	readGroupAsks = f
	t.Cleanup(func() { readGroupAsks = orig })
}

func TestOpenGatesAreAsksNobodyAnswered(t *testing.T) {
	basedir := webRig(t)
	rig := rigInfo{ID: "ALPHA-1", Slug: "alpha", Path: basedir}
	stubDelivery(t)
	stubAsks(t, pushAsk)
	asks := []rectoAsk{
		pushAsk,
		{ID: "held", Kind: "ask", Mark: "m-held", Question: "Held?"},
		{ID: "legacy", Kind: "ask", Mark: "m-legacy", Question: "Old answer?"},
		{ID: "restart", Kind: "do", Mark: "", Question: "Restart it"},
	}
	if _, _, err := answerInPane(rig, "push", "", "go"); err != nil {
		t.Fatal(err)
	}
	// Held: Paul hasn't sent it, so the ask still waits on him.
	addComment(basedir, commentAnchor{Kind: "ask", Section: "m-held", Label: "Ask held: Held?"}, "", "Choice: yes", "")
	// Delivered before asks could be settled: it counts as answered.
	if err := appendCommentEvent(basedir, commentEvent{Type: "comment", ID: "cold01", Anchor: &commentAnchor{Kind: "ask", Section: "m-legacy", Label: "Ask legacy"}, Body: "yes"}); err != nil {
		t.Fatal(err)
	}
	if err := appendCommentEvent(basedir, commentEvent{Type: "send", IDs: []string{"cold01"}}); err != nil {
		t.Fatal(err)
	}

	got := openGates(asks, readComments(basedir))
	var ids []string
	for _, g := range got {
		ids = append(ids, g.Ask)
	}
	if len(ids) != 2 || ids[0] != "held" || ids[1] != "restart" {
		t.Errorf("open gates %v, want [held restart]", ids)
	}
}

func TestApplyGatesFillsLocalRowsAndSaysWhenRectoCant(t *testing.T) {
	basedir := webRig(t)
	statuses := []rigStatus{
		{ID: "ALPHA-1", Path: basedir},
		{ID: "BETA-1", Path: "/elsewhere/beta"},
		{ID: "HALF-1", Path: "/elsewhere/half", Building: "o/r"},
		{ID: "FAR-1", Path: "/far", remote: &remoteRig{}, OpenGates: 3},
	}
	var asked []string
	stubGroupAsks(t, func(dirs []string) (map[string][]rectoAsk, map[string]string, error) {
		asked = dirs
		return map[string][]rectoAsk{basedir: {pushAsk}}, map[string]string{"/elsewhere/beta": "no such directory"}, nil
	})
	applyGates(statuses)
	if len(asked) != 2 {
		t.Errorf("asked recto about %v, want the two local, built rigs in one call", asked)
	}
	if statuses[0].OpenGates != 1 || statuses[0].Gates[0].Ask != "push" || statuses[0].Gates[0].Question != pushAsk.Question {
		t.Errorf("alpha: %+v", statuses[0])
	}
	if !statuses[0].GatesRead {
		t.Error("alpha's gates were read but the row doesn't say so")
	}
	if statuses[1].GatesError != "no such directory" || statuses[1].OpenGates != 0 || statuses[1].GatesRead {
		t.Errorf("beta: %+v", statuses[1])
	}
	if statuses[3].OpenGates != 3 {
		t.Errorf("a remote row's gates came from its own host and were overwritten: %+v", statuses[3])
	}

	stubGroupAsks(t, func([]string) (map[string][]rectoAsk, map[string]string, error) {
		return nil, nil, errors.New("recto asks: unrecognized subcommand")
	})
	statuses = []rigStatus{{ID: "ALPHA-1", Path: basedir}}
	applyGates(statuses)
	if statuses[0].GatesError == "" {
		t.Error("recto failing left the row looking like nothing waits")
	}
}

func TestAgentMarkerPutsAsksAfterAModalPrompt(t *testing.T) {
	base := rigStatus{SessionLive: true, Agent: "idle"}
	for _, tc := range []struct {
		status *agentStatus
		gates  int
		want   string
	}{
		{&agentStatus{State: "done"}, 0, "done"},
		{&agentStatus{State: "done"}, 2, "asks:2"},
		{&agentStatus{State: "blocked", Kind: "permission"}, 2, "blocked:permission"},
		{nil, 1, "asks:1"},
	} {
		s := base
		s.AgentStatus, s.OpenGates = tc.status, tc.gates
		if got := agentMarker(s); got != tc.want {
			t.Errorf("agentMarker(%+v, %d gates) = %q, want %q", tc.status, tc.gates, got, tc.want)
		}
	}
}

func TestGateRecordsClearThenDescribeEachGate(t *testing.T) {
	got := gateRecords([]rigGate{
		{Ask: "push", Kind: "ask", Question: "Push both?\nThey're tested."},
		{Ask: "mac-install", Kind: "do", Question: "Click Install"},
		{Ask: "has space", Kind: "ask", Question: "skipped"},
	})
	want := "\x1b]7501;state=clear:id=gate\x1b\\" +
		"\x1b]7501;state=blocked:id=gate/push:app=rig:kind=question:title=" + statusText("ask push") + ":msg=" + statusText("Push both?") + "\x1b\\" +
		"\x1b]7501;state=blocked:id=gate/mac-install:app=rig:title=" + statusText("to do mac-install") + ":msg=" + statusText("Click Install") + "\x1b\\"
	if got != want {
		t.Errorf("gateRecords:\n got %q\nwant %q", got, want)
	}
	if strings.ContainsAny(statusText("a\tb"), "\t:;") {
		t.Error("statusText let a control or separator byte through")
	}
}

func TestSyncRexGatesWritesToTheAgentsTerminal(t *testing.T) {
	basedir := webRig(t)
	m, _ := readManifest(basedir)
	m.Backend = "rex"
	if err := writeManifest(basedir, m); err != nil {
		t.Fatal(err)
	}
	tty := filepath.Join(t.TempDir(), "pts")
	if err := os.WriteFile(tty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	orig := agentTTY
	agentTTY = func(string, manifest) (string, error) { return tty, nil }
	t.Cleanup(func() { agentTTY = orig })

	if err := syncRexGates(basedir, []rigGate{{Ask: "push", Question: "Push?"}}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(tty)
	if !strings.Contains(string(got), "id=gate/push") {
		t.Errorf("terminal got %q", got)
	}
}

func TestAgentMarkerSaysWhenGatesAreUnknownOrDropped(t *testing.T) {
	s := rigStatus{SessionLive: true, Agent: "idle", AgentStatus: &agentStatus{State: "done"}, GatesError: "recto asks: timed out"}
	if got := agentMarker(s); got != "asks:?" {
		t.Errorf("unreadable gates read as %q", got)
	}
	s = rigStatus{SessionLive: true, Agent: "idle", AgentStatus: &agentStatus{State: "done"}, GatesRead: true, DroppedGates: []rigGate{{Ask: "push"}}}
	if got := agentMarker(s); got != "dropped:1" {
		t.Errorf("a dropped ask read as %q", got)
	}
}

func TestAnAskThatVanishesUnansweredIsDroppedUntilWithdrawn(t *testing.T) {
	basedir := webRig(t)
	push := rectoAsk{Doc: "brief", ID: "push", Kind: "ask", Mark: "m1", Question: "Push?"}
	ship := rectoAsk{Doc: "brief", ID: "ship", Kind: "ask", Mark: "m2", Question: "Ship?"}
	tidy := rectoAsk{Doc: "plan", ID: "tidy", Kind: "do", Mark: "m3", Question: "Tidy up"}
	observe := func(asks ...rectoAsk) []string {
		t.Helper()
		dropped, err := observeGates(basedir, asks, readComments(basedir))
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, g := range dropped {
			ids = append(ids, g.Ask)
		}
		return ids
	}
	if got := observe(push, ship, tidy); len(got) != 0 {
		t.Fatalf("dropped %v on first sight", got)
	}
	// Reworded: a new mark on the same id is the same question.
	reworded := push
	reworded.Mark, reworded.Question = "m1b", "Push both?"
	if got := observe(reworded, ship, tidy); len(got) != 0 {
		t.Fatalf("a rewording counted as dropped: %v", got)
	}
	// Answered then removed: nothing to show.
	appendCommentEvent(basedir, commentEvent{Type: "comment", ID: "cship1", Anchor: &commentAnchor{Kind: "ask", Section: "m2", Label: "Ask ship"}, Body: "yes"})
	appendCommentEvent(basedir, commentEvent{Type: "send", IDs: []string{"cship1"}})
	// Withdrawn before it's deleted: nothing to show either.
	if err := withdrawGate(basedir, "tidy", []rectoAsk{reworded, ship, tidy}); err != nil {
		t.Fatal(err)
	}
	if got := observe(reworded, ship, tidy); len(got) != 0 {
		t.Fatalf("a withdrawn ask still on the page counted as dropped: %v", got)
	}
	// push vanishes unanswered: dropped, and it stays dropped.
	if got := observe(); len(got) != 1 || got[0] != "push" {
		t.Fatalf("dropped %v, want [push]", got)
	}
	if got := observe(); len(got) != 1 {
		t.Fatalf("dropped %v on a second read, want it to stay", got)
	}
	if err := withdrawGate(basedir, "push", nil); err != nil {
		t.Fatal(err)
	}
	if got := observe(); len(got) != 0 {
		t.Fatalf("dropped %v after withdrawing", got)
	}
	// An unchanged board writes nothing.
	before, _ := os.ReadFile(gatesLogPath(basedir))
	observe()
	after, _ := os.ReadFile(gatesLogPath(basedir))
	if len(after) != len(before) {
		t.Error("an unchanged board read appended to the gate log")
	}
}
