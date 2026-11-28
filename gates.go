package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A gate is something a rig is waiting on Paul for: an ask (a decision) or a
// do (an action) on its Recto pages that nobody has answered yet. Recto owns
// the asks and rig owns the answers, so the board joins the two: every ask
// `recto asks` reports, minus the ones the rig's comment log shows answered.
// That's the board's "waiting on you" without reading anyone's pane.

// rigGate is one open ask on a board row.
type rigGate struct {
	Doc      string `json:"doc"`
	Ask      string `json:"ask"`
	Kind     string `json:"kind"` // ask | do
	Mark     string `json:"mark,omitempty"`
	Question string `json:"question"`
	Pick     string `json:"pick,omitempty"`
}

// readGroupAsks lists several rigs' asks in one `recto asks` call, keyed by
// basedir, with any rig recto couldn't read under errs. It's one process for
// the whole board, never one per row. Swapped out in tests.
var readGroupAsks = func(basedirs []string) (map[string][]rectoAsk, map[string]string, error) {
	return rectoAsks(basedirs, boardAsksTimeout)
}

// boardAsksTimeout bounds the board's wait on Recto. A host's board answers
// another host within that host's three-second budget, so a stuck Recto has
// to cost much less than that: it shows as gates_error on each row rather
// than dropping the whole host off the other board.
const boardAsksTimeout = time.Second

// rectoAsks runs `recto asks` for some rigs.
func rectoAsks(basedirs []string, timeout time.Duration) (asks map[string][]rectoAsk, errs map[string]string, err error) {
	args := []string{"asks"}
	for _, b := range basedirs {
		args = append(args, "--group", b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "recto", args...).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return nil, nil, fmt.Errorf("recto asks: %s", strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, nil, fmt.Errorf("recto asks: %w", err)
	}
	var doc struct {
		Asks   []rectoAsk `json:"asks"`
		Errors []struct {
			Group string `json:"group"`
			Error string `json:"error"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, nil, fmt.Errorf("recto asks printed something rig can't read: %w", err)
	}
	asks, errs = map[string][]rectoAsk{}, map[string]string{}
	for _, a := range doc.Asks {
		group := a.Group
		if len(basedirs) == 1 {
			group = basedirs[0] // a recto from before asks named their group
		}
		asks[group] = append(asks[group], a)
	}
	for _, e := range doc.Errors {
		errs[e.Group] = e.Error
	}
	return asks, errs, nil
}

// openGates is a rig's asks that still wait on Paul.
func openGates(asks []rectoAsk, cs []rigComment) []rigGate {
	var out []rigGate
	for _, a := range asks {
		section := a.Mark
		if section == "" {
			section = a.ID
		}
		if currentAnswer(cs, section) != nil {
			continue
		}
		out = append(out, rigGate{Doc: a.Doc, Ask: a.ID, Kind: a.Kind, Mark: a.Mark, Question: a.Question, Pick: a.Pick})
	}
	return out
}

// applyGates fills in each local rig's open gates, and any asks that left
// its pages unanswered. A rig on another host arrives with its own, from
// that host's board. When Recto can't be asked, every row says so rather
// than reading as "nothing waiting", and GatesRead stays false, which is
// also how a row from a host too old to read gates arrives.
func applyGates(statuses []rigStatus) {
	var dirs []string
	for _, s := range statuses {
		if s.remote == nil && s.Building == "" && s.Path != "" {
			dirs = append(dirs, s.Path)
		}
	}
	if len(dirs) == 0 {
		return
	}
	asks, errs, err := readGroupAsks(dirs)
	for i := range statuses {
		s := &statuses[i]
		if s.remote != nil || s.Building != "" || s.Path == "" {
			continue
		}
		switch {
		case err != nil:
			s.GatesError = err.Error()
		case errs[s.Path] != "":
			s.GatesError = errs[s.Path]
		default:
			cs := readComments(s.Path)
			s.Gates = openGates(asks[s.Path], cs)
			s.OpenGates = len(s.Gates)
			s.GatesRead = true
			dropped, err := observeGates(s.Path, asks[s.Path], cs)
			if err != nil {
				s.GatesError = err.Error()
			}
			s.DroppedGates = dropped
		}
	}
}

// gatesFor is one local rig's open gates, and the asks that left its pages
// unanswered.
func gatesFor(basedir string) (open, dropped []rigGate, err error) {
	asks, errs, err := readGroupAsks([]string{basedir})
	if err != nil {
		return nil, nil, err
	}
	if e := errs[basedir]; e != "" {
		return nil, nil, fmt.Errorf("recto asks: %s", e)
	}
	cs := readComments(basedir)
	dropped, err = observeGates(basedir, asks[basedir], cs)
	return openGates(asks[basedir], cs), dropped, err
}

// An ask that leaves a rig's pages without an answer is usually withdrawn
// on purpose, but it's also what a missed pane answer looks like: the agent
// acted on what Paul typed, never ran `rig answer`, and rewrote its briefing.
// So rig remembers the asks it has seen open, in .rig/gates.jsonl, and one
// that disappears unanswered stays on the board as dropped until the rig
// says it withdrew it (`rig gates --withdraw`). Rewording an ask isn't
// dropping it: the same id on the same page is the same question.

type gateEvent struct {
	V        int       `json:"v"`
	At       time.Time `json:"at"`
	Type     string    `json:"type"` // seen | dropped | withdraw
	Doc      string    `json:"doc"`
	Ask      string    `json:"ask"`
	Kind     string    `json:"kind,omitempty"`
	Mark     string    `json:"mark,omitempty"`
	Question string    `json:"question,omitempty"`
}

type gateSeen struct {
	gateEvent
	status string // open | dropped | withdrawn
}

func gatesLogPath(basedir string) string {
	return filepath.Join(basedir, ".rig", "gates.jsonl")
}

func gateKey(doc, ask string) string { return doc + "\x00" + ask }

// foldGateLog reads the lifecycle log into each ask's latest state.
func foldGateLog(raw []byte) map[string]*gateSeen {
	state := map[string]*gateSeen{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		var ev gateEvent
		if line == "" || json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		k := gateKey(ev.Doc, ev.Ask)
		switch ev.Type {
		case "seen":
			state[k] = &gateSeen{gateEvent: ev, status: "open"}
		case "dropped":
			if st := state[k]; st != nil {
				st.status = "dropped"
			}
		case "withdraw":
			st := state[k]
			if st == nil {
				st = &gateSeen{gateEvent: ev}
				state[k] = st
			}
			st.status = "withdrawn"
			if ev.Mark != "" {
				st.Mark = ev.Mark
			}
		}
	}
	return state
}

// withGateLog runs fn on the folded log under its lock, appending whatever
// events fn returns.
func withGateLog(basedir string, fn func(state map[string]*gateSeen) ([]gateEvent, error)) error {
	if err := os.MkdirAll(filepath.Join(basedir, ".rig"), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(gatesLogPath(basedir), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }()
	raw, err := os.ReadFile(gatesLogPath(basedir))
	if err != nil {
		return err
	}
	events, err := fn(foldGateLog(raw))
	if err != nil {
		return err
	}
	var buf []byte
	for _, ev := range events {
		ev.V = 1
		if ev.At.IsZero() {
			ev.At = time.Now()
		}
		line, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		buf = append(append(buf, line...), '\n')
	}
	if len(buf) > 0 {
		_, err = f.Write(buf)
	}
	return err
}

// observeGates records which asks are open on a rig's pages now, notes any
// that vanished unanswered, and returns those dropped ones. It only writes
// when something changed, so a board polled every few seconds costs a read.
func observeGates(basedir string, asks []rectoAsk, cs []rigComment) ([]rigGate, error) {
	var dropped []rigGate
	err := withGateLog(basedir, func(state map[string]*gateSeen) ([]gateEvent, error) {
		var events []gateEvent
		present := map[string]bool{}
		for _, a := range asks {
			k := gateKey(a.Doc, a.ID)
			present[k] = true
			section := a.Mark
			if section == "" {
				section = a.ID
			}
			if currentAnswer(cs, section) != nil {
				continue
			}
			st := state[k]
			if st != nil && st.status == "withdrawn" && st.Mark == a.Mark {
				continue // withdrawn and about to be deleted
			}
			if st == nil || st.status != "open" || st.Mark != a.Mark {
				ev := gateEvent{Type: "seen", Doc: a.Doc, Ask: a.ID, Kind: a.Kind, Mark: a.Mark, Question: firstLine(a.Question)}
				events = append(events, ev)
				state[k] = &gateSeen{gateEvent: ev, status: "open"}
			}
		}
		for k, st := range state {
			if st.status == "open" && !present[k] {
				section := st.Mark
				if section == "" {
					section = st.Ask
				}
				if currentAnswer(cs, section) == nil {
					events = append(events, gateEvent{Type: "dropped", Doc: st.Doc, Ask: st.Ask, Mark: st.Mark})
					st.status = "dropped"
				} else {
					st.status = "answered" // gone after its answer: nothing to show
				}
			}
			if st.status == "dropped" {
				dropped = append(dropped, rigGate{Doc: st.Doc, Ask: st.Ask, Kind: st.Kind, Mark: st.Mark, Question: st.Question})
			}
		}
		return events, nil
	})
	slices.SortFunc(dropped, func(a, b rigGate) int { return strings.Compare(a.Doc+a.Ask, b.Doc+b.Ask) })
	return dropped, err
}

// withdrawGate records that the rig dropped an ask on purpose: one on its
// pages now, before it's deleted, or one already on the board as dropped.
func withdrawGate(basedir, ask string, asks []rectoAsk) error {
	return withGateLog(basedir, func(state map[string]*gateSeen) ([]gateEvent, error) {
		var hits []gateEvent
		seen := map[string]bool{}
		for _, a := range asks {
			if a.ID == ask {
				hits = append(hits, gateEvent{Type: "withdraw", Doc: a.Doc, Ask: a.ID, Mark: a.Mark})
				seen[gateKey(a.Doc, a.ID)] = true
			}
		}
		for k, st := range state {
			if st.Ask == ask && st.status == "dropped" && !seen[k] {
				hits = append(hits, gateEvent{Type: "withdraw", Doc: st.Doc, Ask: st.Ask, Mark: st.Mark})
			}
		}
		switch len(hits) {
		case 0:
			return nil, fmt.Errorf("no ask %q on this rig's pages or dropped from them", ask)
		case 1:
			return hits, nil
		default:
			var docs []string
			for _, h := range hits {
				docs = append(docs, h.Doc)
			}
			return nil, fmt.Errorf("ask %s is on more than one page (%s); rename one before withdrawing", ask, strings.Join(docs, ", "))
		}
	})
}

func runGates(args []string) error {
	hint, rex := false, false
	withdraw := ""
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--hint":
			hint = true
		case a == "--rex":
			rex = true
		case a == "--withdraw" && i+1 < len(args):
			withdraw = args[i+1]
			i++
		default:
			return fmt.Errorf("usage: rig gates [--hint] [--rex] [--withdraw ASK]")
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	basedir, err := findBasedir(cwd)
	if err != nil {
		return fmt.Errorf("rig gates runs inside a rig: %w", err)
	}
	if withdraw != "" {
		asks, err := readAsks(basedir)
		if err != nil {
			return err
		}
		if err := withdrawGate(basedir, withdraw, asks); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "rig: ask %s withdrawn; it won't show as dropped once it leaves the pages\n", withdraw)
		return nil
	}
	gates, dropped, err := gatesFor(basedir)
	if err != nil {
		return err
	}
	if rex {
		if err := syncRexGates(basedir, gates); err != nil {
			return err
		}
	}
	switch {
	case hint && len(gates) > 0:
		// A hook's output reaches the agent with Paul's prompt, so it's
		// written to the agent: what's open, and what to do if he's
		// answering one of them.
		var b strings.Builder
		b.WriteString("Open asks on this rig's pages:")
		for _, g := range gates {
			fmt.Fprintf(&b, " %s (%s);", g.Ask, firstLine(g.Question))
		}
		b.WriteString(" if Paul's message answers one, record it with `rig answer ID \"<his words>\"` before acting on it.")
		fmt.Println(strings.TrimSuffix(b.String(), ";"))
	case !hint && !rex:
		for _, g := range gates {
			kind := ""
			if g.Kind == "do" {
				kind = " (to do)"
			}
			fmt.Printf("%s%s: %s\n", g.Ask, kind, firstLine(g.Question))
		}
		for _, g := range dropped {
			fmt.Printf("%s (dropped unanswered from %s): %s\n", g.Ask, g.Doc, g.Question)
		}
	}
	return nil
}

// Rex shows a terminal's program status records in its session picker and
// tab headers, so each open gate becomes a child record, gate/<ask>, on the
// agent's terminal: blocked on a question for an ask, blocked for a to-do.
// The agent's own status is the root record, which rig reads as
// agent_status and these never touch. Nothing in Rex's API sets a record
// from outside, so rig writes the escape sequence to the agent's terminal
// device, the way the agent itself would. The records are a display; the
// gate itself lives in the comment log and Recto's pages.

// gateRecordID turns an ask id into a record id Rex accepts, or "" when it
// can't. Ask ids are short words in practice.
func gateRecordID(ask string) string {
	if ask == "" || len(ask) > 32 {
		return ""
	}
	for _, r := range ask {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_.+-", r)
		if !ok {
			return ""
		}
	}
	return "gate/" + ask
}

// gateRecords is the escape sequences that make a terminal's gate records
// match gates: clear the whole gate subtree, then one record per gate.
func gateRecords(gates []rigGate) string {
	var b strings.Builder
	b.WriteString("\x1b]7501;state=clear:id=gate\x1b\\")
	for _, g := range gates {
		id := gateRecordID(g.Ask)
		if id == "" {
			continue
		}
		pairs := "state=blocked:id=" + id + ":app=rig"
		if g.Kind != "do" {
			pairs += ":kind=question"
		}
		title := "ask " + g.Ask
		if g.Kind == "do" {
			title = "to do " + g.Ask
		}
		pairs += ":title=" + statusText(title) + ":msg=" + statusText(firstLine(g.Question))
		b.WriteString("\x1b]7501;" + pairs + "\x1b\\")
	}
	return b.String()
}

// statusText is a free-text value as the protocol carries it: one line, no
// control characters, base64.
func statusText(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return ' '
		}
		return r
	}, s)
	return base64.RawStdEncoding.EncodeToString([]byte(s))
}

// agentTTY is the terminal device a rig's agent runs on.
var agentTTY = func(basedir string, m manifest) (string, error) {
	rs := sessionFor(basedir, m)
	var pid int
	var err error
	switch m.Agent {
	case "", "claude":
		pid, err = claudeAgentPID(rs, basedir, m)
	default:
		pid, err = agentPanePID(rs, basedir, m, m.Agent)
	}
	if err != nil {
		return "", err
	}
	out, err := exec.Command("ps", "-o", "tty=", "-p", strconv.Itoa(pid)).Output()
	tty := strings.TrimSpace(string(out))
	if err != nil || tty == "" || tty == "?" || tty == "??" {
		return "", fmt.Errorf("the agent (pid %d) has no terminal", pid)
	}
	return "/dev/" + tty, nil
}

// syncRexGates makes the agent's terminal show gates as Rex records. A rig
// on another multiplexer has nowhere to show them and is left alone.
func syncRexGates(basedir string, gates []rigGate) error {
	m, err := readManifest(basedir)
	if err != nil {
		return err
	}
	if m.Backend != "rex" {
		return nil
	}
	tty, err := agentTTY(basedir, m)
	if err != nil {
		return fmt.Errorf("showing gates in Rex: %w", err)
	}
	f, err := os.OpenFile(tty, os.O_WRONLY|syscall.O_NOCTTY, 0)
	if err != nil {
		return fmt.Errorf("showing gates in Rex: %w", err)
	}
	defer func() { _ = f.Close() }()
	_, err = f.WriteString(gateRecords(gates))
	return err
}

// refreshRexGates resyncs a rig's Rex records after its gates changed (an
// answer settled one), best effort: the records are a display, and the
// agent's next turn resyncs them through its hook anyway.
func refreshRexGates(basedir string) {
	if m, err := readManifest(basedir); err != nil || m.Backend != "rex" {
		return
	}
	if gates, _, err := gatesFor(basedir); err == nil {
		_ = syncRexGates(basedir, gates)
	}
}
