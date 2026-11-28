package main

import (
	"errors"
	"fmt"
	"github.com/phinze/rig/internal/mux"
	"golang.org/x/term"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// runRadar is the live board over everything rig knows: switch and waiting
// folded into one TUI, meant to live in a popup. It renders immediately from
// local state (sessions, agent recency, park stamps), then fires the same
// per-branch gh fan-out ls --full uses and fills the PR/review cells in as
// they land. Local state re-ticks every couple seconds on top, so a rig going
// hot updates while you're looking at it.
//
// Enter does the right thing per row so you never pick a verb: a live rig
// switches after repairing its carousel when needed, and a parked one wakes.
//
// It doubles as the universal session picker: the hosting session appears first as non-selectable context, then other live rigs
// and non-rig tmux sessions share an MRU section, with review-priority parked
// rigs below. Each parent dangles its live agent windows as a HUD of what's in
// flight. You just type to fuzzy-filter, with verbs on modifier keys so they
// never fight the query: ctrl+n opens the shared new-rig wizard, ctrl+p parks or
// wakes the selected rig, ctrl+r refreshes, and esc clears a live query then
// quits. ctrl+q quits from anywhere, including mid-query.
//
// The hosting rig is the one row ctrl+p can't reach, and not only because it
// isn't a cursor stop: parking or tearing it down kills the session the popup
// is running in. ctrl+x opens a small leave menu instead — p parks, d tears
// down — that arms "do this once I've landed", and the next Enter (or a rig
// born from ctrl+n) picks where to land. The verb runs after the client has
// switched away, the same order `rig park` and `rig down` use from inside a
// rig. Down runs its teardown gate when armed, not when applied, so a
// refusal lands in the popup where you can read it rather than in a terminal
// you've just left.
func runRadar(args []string) error {
	if len(args) == 1 && args[0] == "--popup" {
		return openRadarPopup()
	}
	radarPaint = os.Getenv(radarPaintEnv)
	if len(args) != 0 {
		return fmt.Errorf("usage: rig radar [--popup]")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	choice, err := radarPick(home)
	if err != nil || choice == nil {
		return err
	}
	if err := radarFinish(choice.dest); err != nil {
		return err
	}
	// Blocking locks, like the CLI: the client is already elsewhere, so nothing
	// is waiting on this terminal, and a contended lock should wait rather than
	// leave the rig you just left still in flight.
	switch choice.leave {
	case leavePark:
		return setRigParked(choice.origin, true, false, nil)
	case leaveDown:
		return radarDownOrigin(choice.origin)
	}
	return nil
}

// radarDownOrigin is the back half of `rig down` run from the radar once the
// client has switched away. The gate ran when the verb was armed, but under no
// lock and before a pick that could take a while, so it runs again here the
// way runDown re-runs it after its own handoff. The popup is by construction
// inside the doomed session, so teardown takes the worker path.
func radarDownOrigin(basedir string) error {
	lock, m, err := acquireDownRig(basedir, false)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	// Move out of the basedir so RemoveAll can walk it cleanly.
	if err := os.Chdir(os.Getenv("HOME")); err != nil {
		return err
	}
	return finishDown(basedir, m, true)
}

// radarChoice is what the board hands back after a pick: where to go, and
// optionally a verb to apply to the hosting rig (by basedir) once the client is
// safely there. The verb has to trail the switch because it kills the session
// the popup runs in, and the switch has to trail the TUI because Bubble Tea
// still owns the terminal; so the board records the intent and runRadar
// sequences it.
type radarChoice struct {
	dest   rigStatus
	leave  string // "", leavePark, or leaveDown
	origin string
}

// Leave verbs for the hosting rig. Parking is one lock and a manifest stamp;
// down is a teardown, so it is gated before it is armed.
const (
	leavePark = "park"
	leaveDown = "down"
)

// radarLeaveCheckMsg carries the teardown gate's verdict for an armed down.
// An empty reason means the rig may come down.
type radarLeaveCheckMsg struct {
	path   string
	reason string
}

func radarLeaveCheckCmd(path string) tea.Cmd {
	return func() tea.Msg {
		return radarLeaveCheckMsg{path: path, reason: rigTeardownBlocker(path, map[string]bool{})}
	}
}

// radarPick runs the board as a chooser. It prepares a selected destination
// while Bubble Tea is still alive, so failures stay visible in the same model;
// a successful choice is returned for the final tmux switch after the TUI has
// restored the terminal. nil means the user escaped without choosing.
func radarPick(home string) (*radarChoice, error) {
	if !stdinIsTTY() {
		return nil, fmt.Errorf("radar is a TUI — run it from a terminal (or tmux popup)")
	}
	m := radarModel{
		home:      home,
		current:   currentKey(),
		prs:       map[string][]rigPR{},
		fetchedAt: map[string]time.Time{},
		pending:   map[string]bool{},
	}
	// Seed the PR cells from the on-disk cache: entries inside the TTL skip
	// their gh round-trip entirely (the radar gets popped several times a
	// minute), stale ones still paint instantly and refetch behind the render.
	for slug, e := range loadRadarCache() {
		m.prs[slug] = e.PRs
		m.fetchedAt[slug] = e.At
	}
	// Scan before the first frame so the board renders instantly from local
	// state; the PR fan-out and the tick start from Init.
	scan := radarScanNow(home)
	if scan.err != nil {
		return nil, scan.err
	}
	m.remote = radarRemoteSeed(time.Now())
	m.apply(scan)
	m.remoteBusy = len(configuredSurfaces()) > 0
	m.peersBusy = true

	final, err := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion()).Run()
	if err != nil {
		return nil, err
	}
	done := final.(radarModel)
	if done.chosen == nil {
		return nil, nil
	}
	return &radarChoice{dest: *done.chosen, leave: done.leave, origin: done.leaveOrigin}, nil
}

// radarPrepare does the fallible work behind Enter without switching the tmux
// client. It runs as a Bubble Tea command, so an error returns to the existing
// model and the board can render it without losing the filter or cursor.
func radarPrepare(s rigStatus) (rigStatus, error) {
	// A history row's rig no longer exists, so there's nothing to unpark or
	// attach to. Rebuild it instead, which is the only verb that makes sense on
	// something already gone.
	if s.stone != nil {
		session, err := prepareResurrect(s.stone.ID, true, io.Discard)
		if err != nil {
			return rigStatus{}, err
		}
		s.session = session
		return s, nil
	}
	// A bare session is nothing but a name to land in; a child is the same, its
	// session field a session:index window target. No manifest, no session to
	// stand up, no PR to wake.
	if s.bare {
		return s, nil
	}
	// A remote rig has no manifest on this machine to stamp or unpark. A live
	// one is entered through its surface's portal; a parked one is woken by
	// its own host (a forwarded wake), which reports the session it rebuilt.
	if s.remote != nil {
		if s.Parked {
			attach, err := execQuiet(s, "wake")
			if err != nil {
				return rigStatus{}, err
			}
			if attach != nil {
				s.remote.session = attach.Target
			}
		}
		if !s.child {
			s.session = rigSession{name: s.remote.session, b: surfaceNamed(s.remote.surface)}
		}
		return s, nil
	}
	if s.child {
		if err := touchRigMode(s.Path, true); err != nil {
			if errors.Is(err, errRigBusy) {
				return rigStatus{}, fmt.Errorf("%q is busy — another rig command is holding it (try again shortly)", s.Title)
			}
			return rigStatus{}, err
		}
		return s, nil
	}
	// Nonblocking keeps a contended destination from parking the action command
	// forever. The error comes back through radarActionMsg and remains visible.
	err := setRigParked(s.Path, false, true, nil)
	if err != nil {
		if errors.Is(err, errRigBusy) {
			label := s.Title
			if label == "" {
				label = s.ID
			}
			return rigStatus{}, fmt.Errorf("%q is busy — another rig command is holding it (try again shortly)", label)
		}
		return rigStatus{}, err
	}
	s.session = rigSession{name: rigSessionName(s.Path), b: backendNamed(s.Backend)}
	return s, nil
}

// openRadarPopup shows the radar in a popup over the session the caller is
// inside, on whichever backend that is. It exists so a keybinding has one
// thing to run in either multiplexer and needn't know how a popup is made.
func openRadarPopup() error {
	b, session := currentSession()
	if b == nil {
		return fmt.Errorf("rig radar --popup: not inside a multiplexer session")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	return b.Popup(session, shellQuote(self)+" radar")
}

// radarFinish is deliberately tiny: preparation has already established the
// destination, so after Bubble Tea restores the terminal only the switch
// remains. A backend that can't switch the client says so here, and radar
// waits for a key before exiting: in a popup that closes when it exits, a
// message printed and immediately gone is the same as no message.
func radarFinish(s rigStatus) error {
	if s.session.name == "" {
		return fmt.Errorf("radar destination has no session to attach")
	}
	err := s.session.b.Attach(s.session.name)
	if !errors.Is(err, mux.ErrNoClientSwitch) {
		return err
	}
	fmt.Fprintf(os.Stderr, "\nrig: %q is ready, but %v.\nSwitch to it by hand, then press any key.\n", s.session.name, err)
	waitForKey()
	return nil
}

// waitForKey blocks until one byte arrives on a raw stdin, or returns at once
// when stdin isn't a terminal.
func waitForKey() {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return
	}
	state, err := term.MakeRaw(fd)
	if err != nil {
		return
	}
	defer func() { _ = term.Restore(fd, state) }()
	var b [1]byte
	_, _ = os.Stdin.Read(b[:])
}

// radarModel is the Bubble Tea model. The framework layer stays thin: state is
// the two sections plus a PR cache keyed by slug (map presence = fetch landed,
// so "no PR" and "not asked yet" stay distinguishable), and all the real logic
// lives in the helpers switch/waiting/ls already share.
type radarModel struct {
	home       string
	current    sessionKey // session under the popup
	currentRow *rigStatus // same session rendered as non-selectable context

	inflight    []rigStatus
	parked      []rigStatus
	sessions    []rigStatus          // bare (non-rig) tmux sessions, MRU order
	history     []rigStatus          // tombstones inside the regret window, newest death first
	showHistory bool                 // ctrl+t: show history even with no filter active
	attached    map[sessionKey]int64 // session → last-attached, for in-flight order

	// The surfaces elsewhere scan on their own clock (radarRemoteCmd).
	// lastScan is kept so a remote answer can redraw without a local rescan,
	// and remoteBusy keeps a slow surface from stacking scans every tick.
	lastScan   radarScanMsg
	remote     radarRemoteMsg
	remoteBusy bool

	// scanBusy is remoteBusy for the local scan, which on Rex is a hundred-odd
	// CLI calls and can run long enough under load for ticks to stack.
	scanBusy bool

	// iso peers, keyed by resolved workspace, on the same off-render clock as
	// the remote pass: docker answers in milliseconds, but a wedged daemon must
	// never hold the first frame.
	peers     map[string][]isoPeer
	peersBusy bool

	prs         map[string][]rigPR
	fetchedAt   map[string]time.Time // slug → when its PRs were fetched
	pending     map[string]bool      // slug → PR fetch in flight
	parkPending map[string]bool      // basedir → park/wake transition in flight

	// Loose inbox entries, rendered as one summary line above the board. The
	// radar lives in a tmux popup where every row costs, so it says how many and
	// how loud rather than reprinting each — `rig notify list` is the detail view.
	inbox []notification

	newRig        *newRigModel // shared `rig new` wizard, embedded without leaving radar
	filter        string       // fuzzy query; empty = show everything
	cursor        int
	chosen        *rigStatus // set on Enter or successful creation; acted on after exit
	leaveMenu     bool       // ctrl+x: choosing how to leave the hosting rig
	leave         string     // armed leave verb for the hosting rig, "" when none
	leaveChecking bool       // the teardown gate is still deciding whether down may arm
	leaveOrigin   string     // basedir the armed verb applies to, set with chosen
	actionPending bool       // selected destination is being prepared in a tea.Cmd
	width         int
	height        int
	scanErr       error
	actionErr     error
}

type radarScanMsg struct {
	statuses []rigStatus
	sessions []mux.Session
	attached map[sessionKey]int64
	agents   map[sessionKey][]agentChild // session → its agent windows
	portals  map[sessionKey]bool         // Rex sessions that are portals onto a tmux server
	stones   []rigStatus                 // torn-down rigs still inside the regret window
	err      error
}

// radarRemoteMsg is one pass over the surfaces elsewhere: what radarScanMsg
// carries for this machine's own backends, minus everything only a local rig
// has. It arrives on its own schedule and is folded into every local scan
// until the next one replaces it.
type radarRemoteMsg struct {
	sessions []mux.Session
	agents   map[sessionKey][]agentChild
	rigs     []rigStatus       // rigs a rig surface described; see served.go
	panes    []mux.Pane        // a rig surface's agent panes, until agents are derived
	icons    map[string]string // place → the glyph its serve chose
	down     []string          // places that couldn't be reached on this pass
	stale    map[string]bool   // places painted from an old cached board
}

// reachability is what a backend implements when it can tell "down" from
// "empty". Only a remote one ever needs to; a local server that isn't running
// really does have no sessions.
type reachability interface{ Unreachable() bool }

// radarRemoteCmd lists the configured surfaces off the render path. The board
// draws from local state first and gains the remote rows when they answer,
// because a popup opened a hundred times a day can't wait on a tailnet, and
// one surface that has dropped off would otherwise hold the first frame for a
// whole timeout. A rig surface that serve has polled recently is read from the
// remote cache instead of asked (remotecache.go), so with serve running this
// pass touches the network only for tmux+ssh and rex surfaces.
func radarRemoteCmd() tea.Cmd {
	return func() tea.Msg {
		var listed []mux.Backend
		var served []boardSource
		for _, b := range surfaceBackends() {
			if s, ok := b.(boardSource); ok {
				served = append(served, s)
			} else {
				listed = append(listed, b)
			}
		}
		now := time.Now()
		touchRadarHeartbeat(now)
		sessions, panes := boardListing(listed)
		msg := radarRemoteMsg{sessions: sessions, agents: agentChildren(panes, time.Now().Unix())}
		ask := msg.addCached(served, loadRemoteCache(), now, false)
		answers := pollServed(ask, now, true) // a radar is open: this one
		for _, b := range ask {
			msg.add(b, answers[b.Endpoint()], false)
		}
		msg.derive(now)
		for _, b := range listed {
			if r, ok := b.(reachability); ok && r.Unreachable() {
				msg.down = append(msg.down, surfacePlace(b.Surface()))
			}
		}
		return msg
	}
}

// radarRemoteSeed is what the first frame shows of the surfaces elsewhere:
// the remote cache and nothing asked. Fresh entries are the live answer;
// older ones paint faint until the first pass replaces them.
func radarRemoteSeed(now time.Time) radarRemoteMsg {
	var msg radarRemoteMsg
	msg.addCached(servedSurfaces(), loadRemoteCache(), now, true)
	msg.derive(now)
	return msg
}

// derive turns the collected agent panes into the board's agent rows.
func (msg *radarRemoteMsg) derive(now time.Time) {
	if msg.agents == nil {
		msg.agents = map[sessionKey][]agentChild{}
	}
	maps.Copy(msg.agents, agentChildren(msg.panes, now.Unix()))
	msg.panes = nil
}

// merged is the local scan with the latest remote pass folded in.
func (scan radarScanMsg) merged(remote radarRemoteMsg) radarScanMsg {
	if len(remote.sessions) == 0 && len(remote.agents) == 0 && len(remote.rigs) == 0 {
		return scan
	}
	scan.statuses = slices.Concat(scan.statuses, remote.rigs)
	scan.sessions = slices.Concat(scan.sessions, remote.sessions)
	attached := maps.Clone(scan.attached)
	if attached == nil {
		attached = map[sessionKey]int64{}
	}
	maps.Copy(attached, attachedTimes(remote.sessions))
	scan.attached = attached
	agents := maps.Clone(scan.agents)
	if agents == nil {
		agents = map[sessionKey][]agentChild{}
	}
	maps.Copy(agents, remote.agents)
	scan.agents = agents
	return scan
}

// radarPeersMsg is one docker pass over iso peers. A failed pass keeps the
// previous answer rather than blanking every peer cell.
type radarPeersMsg struct {
	peers map[string][]isoPeer
	err   error
}

// radarPeersCmd lists iso peers off the render path.
func radarPeersCmd() tea.Cmd {
	return func() tea.Msg {
		peers, err := isoPeersByWorkspace()
		return radarPeersMsg{peers, err}
	}
}

// localScan starts a local scan unless one is still out.
func (m *radarModel) localScan() tea.Cmd {
	if m.scanBusy {
		return nil
	}
	m.scanBusy = true
	return radarScanCmd(m.home)
}

// peersScan starts a peers pass unless one is still out.
func (m *radarModel) peersScan() tea.Cmd {
	if m.peersBusy {
		return nil
	}
	m.peersBusy = true
	return radarPeersCmd()
}

type radarPRsMsg struct {
	slug string
	prs  []rigPR
}

type radarParkMsg struct {
	path   string
	label  string
	parked bool
	err    error
}

type radarActionMsg struct {
	destination rigStatus
	err         error
}

type radarTickMsg time.Time

// radarTickEvery is how often local state (sessions, agent recency) re-scans.
const radarTickEvery = 2 * time.Second

// radarMinTitle is the width the title cell must clear before the layout will
// spend columns on the lower-value id and tail cells. Once the popup is too
// narrow to give the title this much *and* carry a detail column, that column
// collapses — the PR tail first, then the ticket id — so the title, the one
// cell you actually read, keeps the room. Titles still shrink below this on a
// genuinely tiny popup; it's the drop threshold, not a hard floor.
const radarMinTitle = 30

// radarMinActivity is the slack an activity needs before it's worth drawing.
// Below this it's an ellipsis and a word, which costs a reader more attention
// than it returns.
const radarMinActivity = 8

func radarScanNow(home string) radarScanMsg {
	rigs, err := listRigs()
	if err != nil {
		return radarScanMsg{err: err}
	}
	// One list-sessions feeds both the in-flight attach-order map and the bare
	// session rows, so the universal picker costs the same tmux round-trip the
	// board already paid. Only this machine's own backends are asked here:
	// this scan runs before the first frame, and a surface elsewhere costs a
	// network round trip per call, so those arrive separately (radarRemoteCmd).
	// The rig statuses and the listing are independent, and on Rex each is a
	// batch of CLI calls, so they overlap rather than queue.
	var statuses []rigStatus
	var wg sync.WaitGroup
	wg.Go(func() { statuses = rigStatuses(rigs, home, time.Now()); applyGates(statuses) })
	sessions, panes := boardListing(localBackends())
	wg.Wait()
	agents := applyPanes(statuses, panes, time.Now())
	return radarScanMsg{
		statuses: statuses,
		sessions: sessions,
		attached: attachedTimes(sessions),
		agents:   agents,
		portals:  portalSessions(),
		stones:   tombstoneRows(time.Now()),
	}
}

// tombstoneRows renders the regret window as board rows. A failure to read the
// store costs the history section and nothing else — the radar's job is the
// live board, and it should still draw if the tombstone directory is
// unreadable.
func tombstoneRows(now time.Time) []rigStatus {
	stones, err := listTombstones(now)
	if err != nil {
		return nil
	}
	rows := make([]rigStatus, 0, len(stones))
	for _, t := range stones {
		// Created carries the death time, not the birth time: every ordering and
		// age-rendering path on the board reads Created, and on a history row the
		// interesting age is how long ago you lost it.
		rows = append(rows, rigStatus{
			ID:      t.ID,
			Slug:    filepath.Base(t.Basedir),
			Title:   t.subject(),
			Path:    t.Basedir,
			Created: t.Died,
			stone:   t,
		})
	}
	return rows
}

func radarScanCmd(home string) tea.Cmd {
	return func() tea.Msg { return radarScanNow(home) }
}

// radarFetchCmd resolves one rig's PRs via the shared enrichment fan-out, so
// each cell fills in as its own gh calls land rather than waiting on the
// slowest rig.
func radarFetchCmd(s rigStatus) tea.Cmd {
	return func() tea.Msg {
		one := []rigStatus{s}
		enrichWithPRs(one)
		return radarPRsMsg{s.Slug, one[0].PRs}
	}
}

func radarParkCmd(s rigStatus, parked bool) tea.Cmd {
	return func() tea.Msg {
		var err error
		if s.remote != nil {
			// Its host parks it, or wakes it without anyone entering it, the
			// same two transitions ctrl-p makes here.
			verb := "wake"
			if parked {
				verb = "park"
			}
			_, err = execQuiet(s, verb)
		} else {
			err = setRigParked(s.Path, parked, true, nil)
		}
		label := s.Title
		if s.ID != "" {
			label = s.ID
		}
		return radarParkMsg{path: s.Path, label: label, parked: parked, err: err}
	}
}

func radarActionCmd(s rigStatus) tea.Cmd {
	return func() tea.Msg {
		destination, err := radarPrepare(s)
		return radarActionMsg{destination: destination, err: err}
	}
}

func radarTickCmd() tea.Cmd {
	return tea.Tick(radarTickEvery, func(t time.Time) tea.Msg { return radarTickMsg(t) })
}

func (m radarModel) Init() tea.Cmd {
	cmds := append(m.fetchMissing(), radarTickCmd())
	// radarPick marks the first remote pass busy before the program starts,
	// since Init's receiver is a copy and can't record that it fired one.
	if m.remoteBusy {
		cmds = append(cmds, radarRemoteCmd())
	}
	// Same trick as remoteBusy: radarPick marks it before the program starts.
	if m.peersBusy {
		cmds = append(cmds, radarPeersCmd())
	}
	return tea.Batch(cmds...)
}

// remoteScan starts a pass over the surfaces elsewhere unless one is still
// out or there are none to ask.
func (m *radarModel) remoteScan() tea.Cmd {
	if m.remoteBusy || len(configuredSurfaces()) == 0 {
		return nil
	}
	m.remoteBusy = true
	return radarRemoteCmd()
}

// prTTL is how long a rig's cached PR answer is trusted before the radar or
// serve asks GitHub again, set by how fast that answer actually moves. Checks
// in flight change by the minute. A rig whose agent is working can open or
// push a PR at any moment, so it keeps the old flat five minutes. Past that,
// an open PR waits on reviews, which come in on a human clock, and a rig with
// no open PR at all mostly changes when you do something there, which makes it
// a working rig again. `r` is the backstop for anything staler than you can
// stand. `ls --full` keeps its own shorter boardPRTTL, since a sweep acts on
// what it reads.
func prTTL(s rigStatus, now time.Time) time.Duration {
	open := false
	for _, pr := range s.PRs {
		if pr.State != "OPEN" {
			continue
		}
		if pr.Checks == "pending" {
			return 2 * time.Minute
		}
		open = true
	}
	switch {
	case s.LastActive != nil && now.Sub(*s.LastActive) < prBusyFor:
		return 5 * time.Minute
	case open:
		return 15 * time.Minute
	default:
		return prTTLMax
	}
}

// prBusyFor is how recently a rig's agent must have worked for its PRs to
// count as liable to change.
const prBusyFor = 30 * time.Minute

// prTTLMax is the longest prTTL hands out, and so how long the cache file
// keeps an entry: anything older would be refetched anyway.
const prTTLMax = time.Hour

// fetchMissing fires a PR fetch for every rig whose answer is missing or past
// the TTL and isn't already in flight. pending is a shared map, so marking
// here is visible to future Update calls even from the value-receiver Init.
func (m radarModel) fetchMissing() []tea.Cmd {
	now := time.Now()
	var cmds []tea.Cmd
	for _, s := range m.rigRows() {
		if s.remote != nil || m.pending[s.Slug] {
			continue
		}
		if at, ok := m.fetchedAt[s.Slug]; ok && now.Sub(at) < prTTL(s, now) {
			continue
		}
		m.pending[s.Slug] = true
		cmds = append(cmds, radarFetchCmd(s))
	}
	return cmds
}

// radarCacheEntry is one rig's cached PR answer in ~/.cache/rig/radar-prs.json.
// The file's readers are the radar and the `rig ls --full` board tier.
type radarCacheEntry struct {
	At  time.Time
	PRs []rigPR
}

// radarCachePR is a rigPR as the cache file persists it. The on-disk shape is
// deliberately NOT rigPR's own json tags: those keep HeadOID and Title out of
// `rig ls`'s public JSON, but a cache entry without the head OID can't
// subtract the PR's commits from the WIP scan, so every open branch read as
// uncommitted work on the second look. Spelling the fields out here keeps the
// public API lean and the cache lossless at the same time.
type radarCachePR struct {
	Repo          string   `json:"repo"`
	Branch        string   `json:"branch"`
	Number        int      `json:"number"`
	State         string   `json:"state"`
	URL           string   `json:"url"`
	Title         string   `json:"title,omitempty"`
	HeadOID       string   `json:"headOID,omitempty"`
	Checks        string   `json:"checks,omitempty"`
	Review        string   `json:"review,omitempty"`
	FailingChecks []string `json:"failingChecks,omitempty"`
}

func cachePRFrom(pr rigPR) radarCachePR {
	return radarCachePR{
		Repo: pr.Repo, Branch: pr.Branch,
		Number: pr.Number, State: pr.State, URL: pr.URL,
		Title: pr.Title, HeadOID: pr.HeadOID, Checks: pr.Checks,
		Review: pr.Review, FailingChecks: pr.FailingChecks,
	}
}

func (p radarCachePR) rigPR() rigPR {
	return rigPR{
		Repo: p.Repo, Branch: p.Branch,
		prInfo: prInfo{
			Number: p.Number, State: p.State, URL: p.URL,
			Title: p.Title, HeadOID: p.HeadOID, Checks: p.Checks,
			Review: p.Review, FailingChecks: p.FailingChecks,
		},
	}
}

// cacheEntryJSON is the file form of a radarCacheEntry; see radarCachePR for
// why it isn't marshaled directly.
type cacheEntryJSON struct {
	At  time.Time      `json:"at"`
	PRs []radarCachePR `json:"prs,omitempty"`
}

const radarPRCacheFile = "radar-prs.json"

func radarCachePath() (string, error) { return cacheFilePath(radarPRCacheFile) }

// loadRadarCache reads the PR cache, degrading to empty on any trouble — the
// cache is purely an accelerator, never a source of errors.
func loadRadarCache() map[string]radarCacheEntry {
	var raw map[string]cacheEntryJSON
	if !readCacheFile(radarPRCacheFile, &raw) {
		return nil
	}
	entries := make(map[string]radarCacheEntry, len(raw))
	for slug, e := range raw {
		prs := make([]rigPR, len(e.PRs))
		for i, p := range e.PRs {
			prs[i] = p.rigPR()
		}
		entries[slug] = radarCacheEntry{At: e.At, PRs: prs}
	}
	return entries
}

// saveRadarCache writes the current PR answers back. Entries older than
// prTTLMax are dropped: they'd be refetched anyway and this keeps the file
// from accreting rigs long since torn down.
func saveRadarCache(prs map[string][]rigPR, fetchedAt map[string]time.Time) {
	entries := make(map[string]cacheEntryJSON)
	for slug, at := range fetchedAt {
		if time.Since(at) > prTTLMax {
			continue
		}
		cached := make([]radarCachePR, len(prs[slug]))
		for i, pr := range prs[slug] {
			cached[i] = cachePRFrom(pr)
		}
		entries[slug] = cacheEntryJSON{At: at, PRs: cached}
	}
	writeCacheFile(radarPRCacheFile, entries)
}

func (m radarModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// The new-rig wizard is a model inside this model, not a second Bubble Tea
	// program. That keeps radar's alternate screen and tmux popup intact through
	// every prompt. Background scans may still land while it is open; only input,
	// sizing, and wizard-owned async results are delegated here.
	if m.newRig != nil {
		switch msg.(type) {
		case tea.KeyMsg, tea.WindowSizeMsg, newRigReposMsg, newRigCreatedMsg:
			wizard, cmd := m.newRig.update(msg)
			if size, ok := msg.(tea.WindowSizeMsg); ok {
				m.width, m.height = clampToEnvSize(size.Width, size.Height)
			}
			if wizard.done {
				m.newRig = nil
				if wizard.result.Session.name != "" {
					m.choose(rigStatus{bare: true, session: wizard.result.Session})
					return m, tea.Quit
				}
				return m, nil
			}
			m.newRig = &wizard
			return m, cmd
		}
	}

	// Preparation mutates the selected destination and cannot be cancelled
	// safely halfway through. Keep rendering ticks and scans, but ignore input
	// until its result lands; the footer makes that short wait explicit.
	if m.actionPending {
		switch msg.(type) {
		case tea.KeyMsg, tea.MouseMsg:
			return m, nil
		}
	}

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = clampToEnvSize(msg.Width, msg.Height)
		return m, nil

	case tea.MouseMsg:
		// Basic mouse: the wheel walks the cursor, a left click selects the row
		// under the pointer, and clicking the already-selected row activates it —
		// so a double-click reads as select-then-go. Release and motion events
		// are ignored so only the press acts.
		if msg.Action != tea.MouseActionPress {
			return m, nil
		}
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			if m.cursor > 0 {
				m.cursor--
			}
		case tea.MouseButtonWheelDown:
			if m.cursor < len(m.rows())-1 {
				m.cursor++
			}
		case tea.MouseButtonLeft:
			if cur, ok := m.rowAtY(msg.Y); ok {
				if cur == m.cursor {
					rows := m.rows()
					return m.beginAction(rows[cur])
				}
				m.cursor = cur
			}
		}
		return m, nil

	case tea.KeyMsg:
		// A fast burst of keypresses (key repeat, or synthetic send-keys)
		// coalesces into one multi-rune KeyMsg; unpack it so held-down j
		// still walks the cursor one row per press.
		keys := []string{msg.String()}
		if msg.Type == tea.KeyRunes && len(msg.Runes) > 1 {
			keys = keys[:0]
			for _, r := range msg.Runes {
				keys = append(keys, string(r))
			}
		}
		var cmds []tea.Cmd
		for _, k := range keys {
			var cmd tea.Cmd
			m, cmd = m.handleKey(k)
			if cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
		return m, tea.Batch(cmds...)

	case radarTickMsg:
		return m, tea.Batch(m.localScan(), m.remoteScan(), m.peersScan(), radarTickCmd())

	case radarPeersMsg:
		m.peersBusy = false
		if msg.err == nil {
			m.peers = msg.peers
			if m.lastScan.statuses != nil {
				m.apply(m.lastScan)
			}
		}
		return m, nil

	case radarRemoteMsg:
		m.remote, m.remoteBusy = msg, false
		if m.lastScan.statuses != nil || m.lastScan.sessions != nil {
			m.apply(m.lastScan)
		}
		return m, nil

	case radarScanMsg:
		m.scanBusy = false
		m.apply(msg)
		// A rig created (or parked) while the radar is open gets its PR
		// fetch on the scan that first sees it.
		return m, tea.Batch(m.fetchMissing()...)

	case radarPRsMsg:
		m.prs[msg.slug] = msg.prs
		if m.currentRow != nil && m.currentRow.Slug == msg.slug {
			m.currentRow.PRs = msg.prs
		}
		for _, section := range []*[]rigStatus{&m.inflight, &m.parked} {
			for i := range *section {
				if (*section)[i].Slug == msg.slug {
					(*section)[i].PRs = msg.prs
				}
			}
		}
		m.fetchedAt[msg.slug] = time.Now()
		delete(m.pending, msg.slug)
		saveRadarCache(m.prs, m.fetchedAt)
		m.resort()
		return m, nil

	case radarParkMsg:
		delete(m.parkPending, msg.path)
		if msg.err != nil {
			if errors.Is(msg.err, errRigBusy) {
				m.actionErr = fmt.Errorf("%q is busy; try again shortly", msg.label)
			} else {
				m.actionErr = msg.err
			}
			return m, nil
		}
		m.actionErr = nil
		m.applyParked(msg.path, msg.parked)
		// Unconditional: a scan already out may predate the park.
		m.scanBusy = true
		return m, radarScanCmd(m.home)

	case radarLeaveCheckMsg:
		// A verdict for a verb no longer armed, or for a rig the popup is no
		// longer sitting in, is stale; drop it rather than arm anything.
		if !m.leaveChecking || m.leave != leaveDown || m.currentRow == nil || m.currentRow.Path != msg.path {
			return m, nil
		}
		m.leaveChecking = false
		if msg.reason != "" {
			m.leave = ""
			m.actionErr = downRefusal(msg.reason)
		}
		return m, nil

	case radarActionMsg:
		m.actionPending = false
		if msg.err != nil {
			m.actionErr = msg.err
			return m, nil
		}
		m.actionErr = nil
		m.choose(msg.destination)
		return m, tea.Quit
	}
	return m, nil
}

// choose records the destination the board is about to exit for. While a leave
// verb is armed it also records the hosting rig as the one it applies to after
// the switch; that is read here rather than at the keypress so a destination
// that fails to prepare leaves the intent armed and visible instead of
// half-applied.
func (m *radarModel) choose(dest rigStatus) {
	m.chosen = &dest
	if m.leave != "" && m.currentRow != nil {
		m.leaveOrigin = m.currentRow.Path
	}
}

// handleKey drives the picker as an always-on fuzzy filter, the way session-
// wizard's fzf did: printable keys narrow the list, the cursor rides the best
// match, and the verbs live on modifier keys so they never collide with the
// query. ctrl+n hands input to the embedded new-rig wizard instead.
func (m radarModel) handleKey(key string) (radarModel, tea.Cmd) {
	// Board-global keys: move, select, hard-quit.
	switch key {
	case "ctrl+c", "ctrl+q":
		// ctrl+q quits outright rather than joining esc's two-stage clear-then-
		// quit. Esc is staged because it also ends a query, so a search would
		// otherwise be one keystroke from dropping the popup; ctrl+q means only
		// quit, and staging it would make the unambiguous key the slower one.
		return m, tea.Quit
	case "down":
		if m.cursor < len(m.rows())-1 {
			m.cursor++
		}
		return m, nil
	case "up":
		if m.cursor > 0 {
			m.cursor--
		}
		return m, nil
	case "enter":
		// A pick while the gate is still out would switch away and then apply
		// nothing, silently. The banner says what it's waiting on.
		if m.leaveChecking {
			return m, nil
		}
		rows := m.rows()
		if len(rows) == 0 {
			return m, nil
		}
		return m.beginAction(rows[m.cursor])
	}
	if m.leaveMenu {
		return m.handleLeaveMenuKey(key)
	}
	return m.handleBoardKey(key)
}

// handleLeaveMenuKey is the two-item menu ctrl+x opens over the hosting rig.
// It captures the keyboard while open, so a p or d can't leak into the filter;
// anything that isn't a verb or esc is ignored rather than closing it.
func (m radarModel) handleLeaveMenuKey(key string) (radarModel, tea.Cmd) {
	switch key {
	case "esc", "ctrl+x":
		m.leaveMenu = false
	case "p":
		m.leaveMenu = false
		m.leave = leavePark
		m.leaveChecking = false
	case "d":
		// Arm and check at once: the banner shows the pending gate, and a
		// refusal disarms with the same message `rig down` would have printed.
		m.leaveMenu = false
		m.leave = leaveDown
		m.leaveChecking = true
		return m, radarLeaveCheckCmd(m.currentRow.Path)
	}
	return m, nil
}

func (m radarModel) beginAction(s rigStatus) (radarModel, tea.Cmd) {
	if m.actionPending {
		return m, nil
	}
	m.actionErr = nil
	m.actionPending = true
	return m, radarActionCmd(s)
}

// handleBoardKey runs the board: printable runes narrow the filter, the verbs
// hang off modifiers (ctrl+n new, ctrl+r refresh), and esc clears a live query
// before it quits so a search is never one keystroke from dropping the popup.
func (m radarModel) handleBoardKey(key string) (radarModel, tea.Cmd) {
	switch key {
	case "esc":
		// An armed leave verb is the most recent thing you did, so it goes
		// first; a query typed before it is still there after the cancel.
		if m.leave != "" {
			m.leave = ""
			m.leaveChecking = false
			return m, nil
		}
		if m.filter != "" {
			m.setFilter("")
			return m, nil
		}
		return m, tea.Quit
	case "ctrl+x":
		if m.leave != "" {
			m.leave = ""
			m.leaveChecking = false
			return m, nil
		}
		switch {
		case m.currentRow == nil:
			m.actionErr = fmt.Errorf("not inside a rig session — nothing to leave")
		case m.currentRow.bare || m.currentRow.Path == "":
			m.actionErr = fmt.Errorf("plain tmux sessions cannot be parked or torn down")
		default:
			m.actionErr = nil
			m.leaveMenu = true
		}
		return m, nil
	case "ctrl+t":
		// Deliberate "what have I lost lately". Reset the cursor because the
		// row set just changed shape under it, same as setFilter does.
		m.showHistory = !m.showHistory
		m.cursor = 0
	case "ctrl+u":
		m.setFilter("")
	case "backspace":
		if r := []rune(m.filter); len(r) > 0 {
			m.setFilter(string(r[:len(r)-1]))
		}
	case "ctrl+n":
		wizard, err := newRigWizardModel("", "", defaultAgent())
		if err != nil {
			return m, nil // an empty kickoff has no preflight error
		}
		if m.width > 0 || m.height > 0 {
			wizard, _ = wizard.update(tea.WindowSizeMsg{Width: m.width, Height: m.height})
		}
		m.newRig = &wizard
		return m, wizard.Init()
	case "ctrl+p":
		rows := m.rows()
		if len(rows) == 0 || m.cursor >= len(rows) {
			return m, nil
		}
		s := rows[m.cursor]
		// A history row keeps its old basedir in Path, so it slips past the
		// emptiness check below; park it and you'd be stamping a manifest that
		// no longer exists. Enter is the only verb it has.
		if s.stone != nil {
			m.actionErr = fmt.Errorf("%s is torn down — enter resurrects it", s.stone.ID)
			return m, nil
		}
		if s.bare || s.Path == "" {
			m.actionErr = fmt.Errorf("plain tmux sessions cannot be parked")
			return m, nil
		}
		if m.parkPending == nil {
			m.parkPending = map[string]bool{}
		}
		if m.parkPending[s.Path] {
			return m, nil
		}
		m.actionErr = nil
		m.parkPending[s.Path] = true
		return m, radarParkCmd(s, !s.Parked)
	case "ctrl+r":
		// Refetch every rig's PRs; stale cells keep showing until the fresh
		// answer lands rather than flashing back to "…".
		var cmds []tea.Cmd
		for _, s := range m.rigRows() {
			if s.remote != nil || m.pending[s.Slug] {
				continue
			}
			m.pending[s.Slug] = true
			cmds = append(cmds, radarFetchCmd(s))
		}
		return m, tea.Batch(cmds...)
	default:
		m = m.typeInto(key)
	}
	return m, nil
}

// typeInto appends a lone printable rune to the filter. Named keys (tab, f-keys,
// arrows) arrive as multi-rune strings and are left untouched.
func (m radarModel) typeInto(key string) radarModel {
	if r := []rune(key); len(r) == 1 && unicode.IsGraphic(r[0]) {
		m.setFilter(m.filter + key)
	}
	return m
}

// setFilter changes the query and snaps the cursor to the top row, which under
// an active filter is the best-scoring match — as you type, the selection rides
// the strongest hit the way fzf does.
func (m *radarModel) setFilter(q string) {
	m.filter = q
	m.cursor = 0
}

// apply folds a fresh local scan into the model: split sections, merge the PR
// cache back in (scans return bare statuses), re-sort, and keep the cursor on
// the same rig it was on.
func (m *radarModel) apply(scan radarScanMsg) {
	if scan.err != nil {
		m.scanErr = scan.err
		return
	}
	m.lastScan = scan
	scan = scan.merged(m.remote)
	m.scanErr = nil
	m.attached = scan.attached
	m.inbox = looseNotifications(activeNotifications())
	// The selection to preserve is what the user is looking at now, so read
	// it before the sections are replaced.
	selected := m.selectedKey()

	// The rig session names are the ones the bare-session pass must exclude, so
	// a rig never shows up twice (once as itself, once as a plain session).
	rigSessions := make(map[sessionKey]bool, len(scan.statuses))
	var currentRow *rigStatus
	var inflight, parked []rigStatus
	for _, s := range scan.statuses {
		session := s.muxKey()
		rigSessions[session] = true
		// A remote rig arrives with its host's PR answer and its host's paths;
		// this machine's PR cache and peers know nothing about either.
		if s.remote == nil {
			if prs, ok := m.prs[s.Slug]; ok {
				s.PRs = prs
			}
			s.peers = peersUnder(m.peers, s.Path)
		} else {
			s.stale = m.remote.stale[surfacePlace(s.remote.surface)]
		}
		switch {
		case m.current != sessionKey{} && session == m.current:
			current := s
			currentRow = &current
		case s.Parked:
			parked = append(parked, s)
		default:
			inflight = append(inflight, s)
		}
	}

	var sessions []rigStatus
	for _, ts := range scan.sessions {
		key := sessionKey{ts.Surface, ts.Name}
		// A portal is the way into other rows, not a destination of its own:
		// its tmux sessions are already on the board. It stays visible only
		// as the CURRENT context, which is where you are.
		if rigSessions[key] || (scan.portals[key] && key != m.current) {
			continue
		}
		s := bareSession(ts, m.home)
		place := surfacePlace(ts.Surface)
		// A host that chose an icon is drawn by it rather than by name.
		if m.remote.icons[place] != "" {
			s.Title = placeLabel(place, m.remote.icons[place]) + " " + strings.TrimPrefix(s.Title, place+":")
		}
		s.stale = m.remote.stale[place]
		if key == m.current {
			currentRow = &s
			continue
		}
		sessions = append(sessions, s)
	}

	// Dangle each parent's live claude windows under it: rigs key off their
	// computed session name, bare sessions off their own. A row with no agent
	// running just gets no children.
	attachAgents := func(rows []rigStatus, sessionOf func(rigStatus) sessionKey) {
		for i := range rows {
			rows[i].agents = scan.agents[sessionOf(rows[i])]
		}
	}
	rigSession := func(s rigStatus) sessionKey { return s.muxKey() }
	attachAgents(inflight, rigSession)
	attachAgents(parked, rigSession)
	attachAgents(sessions, func(s rigStatus) sessionKey { return s.session.key() })
	if currentRow != nil {
		currentRow.agents = scan.agents[m.current]
	}

	m.currentRow = currentRow
	m.inflight, m.parked, m.sessions = inflight, parked, sessions
	m.history = scan.stones
	m.resortKeeping(selected)
}

// applyParked reflects a completed toggle immediately instead of making the
// user wait for the next two-second scan. The follow-up scan remains the source
// of truth for session and agent details; this local move only updates the
// stable state needed to redraw the two sections now.
func (m *radarModel) applyParked(path string, parked bool) {
	var found rigStatus
	foundIndex := -1
	from := &m.inflight
	if !parked {
		from = &m.parked
	}
	for i, s := range *from {
		if s.Path == path {
			found, foundIndex = s, i
			break
		}
	}
	if foundIndex < 0 {
		return
	}
	*from = append((*from)[:foundIndex], (*from)[foundIndex+1:]...)
	found.Parked = parked
	found.LastTouched = time.Now()
	found.SessionLive = !parked
	found.Agent = ""
	found.agents = nil
	delete(m.attached, rigKey(path, found.Backend))
	if parked {
		m.parked = append(m.parked, found)
	} else {
		m.inflight = append(m.inflight, found)
	}
	m.resortKeeping("slug:" + found.Slug)
}

// bareSession turns a plain session into a radar row: its working directory
// (home-relativized, and prefixed with its place when it's on another host)
// reads as the title, and its last-attached time
// stands in for Created so the age column shows how long since you were there
// and MRU sorting falls out of the same field the rigs use.
//
// A Rex session reads by its own name instead. Titling by directory is a tmux
// habit, where session names are ghq paths; a Rex session has a name someone
// chose (icy-shoal), and its focused block's directory is usually just ~.
func bareSession(ts mux.Session, home string) rigStatus {
	var created time.Time
	if ts.LastAttached > 0 {
		created = time.Unix(ts.LastAttached, 0)
	}
	title := ts.Name
	place := surfacePlace(ts.Surface)
	switch {
	case surfaceKind(ts.Surface) == "rex":
		if place != "" {
			title = place + ":" + ts.Name
		}
	case place != "":
		// Another host's session names a path on that host, and the place is
		// what tells it apart from a local rig at the same path.
		title = remoteTitle(place, ts.Path)
	case ts.Path != "":
		title = tildePath(ts.Path, home)
	}
	return rigStatus{
		Title:   title,
		Path:    ts.Path,
		Created: created,
		bare:    true,
		session: rigSession{name: ts.Name, b: surfaceNamed(ts.Surface)},
	}
}

// tildePath shortens an absolute path under $HOME to a leading ~ for display.
func tildePath(path, home string) string {
	if home != "" {
		if rel, ok := strings.CutPrefix(path, home); ok {
			return "~" + rel
		}
	}
	return path
}

// rowKey is a row's stable identity across a re-sort or re-scan: a rig is its
// slug, a bare session its name. Used to keep the cursor pinned to the same row
// even as the board reorders under it.
func rowKey(s rigStatus) string {
	switch {
	case s.child:
		return "child:" + s.session.name // session holds the window target
	case s.bare:
		return "sess:" + s.session.name
	case s.remote != nil:
		return "slug:" + s.remote.surface + "/" + s.Slug
	default:
		return "slug:" + s.Slug
	}
}

// muxKey is the key a rig's own session has on the board. A local rig derives
// it from its path; a remote one was told it by its host, because the name
// comes from the path relative to that host's home, which this one can't know.
func (s rigStatus) muxKey() sessionKey {
	if s.remote != nil {
		return sessionKey{s.remote.surface, s.remote.session}
	}
	return rigKey(s.Path, s.Backend)
}

// prsFetched is whether a row's PR answer is in, which decides between the
// tail and its "…". A remote row's answer came with the row.
func (m radarModel) prsFetched(s rigStatus) bool {
	if s.remote != nil {
		return s.remote.prsLooked
	}
	return prsFetched(m.prs, s.Slug)
}

// radarRowTitle is the title a row draws. A remote rig leads with its place,
// the way a remote bare session does, since otherwise it reads exactly like a
// rig on this machine.
func radarRowTitle(s rigStatus) string {
	if s.remote != nil {
		return placeLabel(surfacePlace(s.remote.surface), s.remote.icon) + " " + s.Title
	}
	return s.Title
}

// selectedKey is the identity of the row under the cursor, or "" when there's
// nothing to point at (first render).
func (m *radarModel) selectedKey() string {
	if rows := m.rows(); m.cursor < len(rows) {
		return rowKey(rows[m.cursor])
	}
	return ""
}

// resort keeps the cursor on the row it's on after the board reorders, so a rig
// climbing the MRU list doesn't yank the selection off it. The ordering itself
// lives in rows()/boardRows(); this only re-pins the cursor.
func (m *radarModel) resort() {
	m.resortKeeping(m.selectedKey())
}

func (m *radarModel) resortKeeping(selected string) {
	rows := m.rows()
	m.cursor = 0
	for i, s := range rows {
		if rowKey(s) == selected {
			m.cursor = i
			break
		}
	}
	if m.cursor >= len(rows) {
		m.cursor = max(0, len(rows)-1)
	}
}

// rigRows is every live rig flattened, unfiltered: the PR fan-out enriches the
// current rig and every destination regardless of what the filter is hiding.
func (m radarModel) rigRows() []rigStatus {
	out := make([]rigStatus, 0, len(m.inflight)+len(m.parked)+1)
	if m.currentRow != nil && !m.currentRow.bare {
		out = append(out, *m.currentRow)
	}
	out = append(out, m.inflight...)
	out = append(out, m.parked...)
	return out
}

// radarLine is one line the board draws: a section header, a non-selectable
// parent label, or a row. A row can be a parent or a dangled child; last marks
// the final child of a parent so the tree closes with └ instead of ├.
// action overrides the row returned on Enter. A rig with one child uses that to
// keep the rig-shaped display while jumping straight to its only agent pane.
type radarLine struct {
	header string
	row    rigStatus
	child  bool
	last   bool
	label  bool
	action *rigStatus
}

func (l radarLine) selectableRow() (rigStatus, bool) {
	if l.header != "" || l.label {
		return rigStatus{}, false
	}
	if l.action != nil {
		return *l.action, true
	}
	return l.row, true
}

// displayItems is the single ordered list both the cursor and renderer read, so
// the two never drift. Live rigs and plain sessions share an MRU section;
// parked rigs live in their own review-priority section. Filtering ranks within
// each section rather than flattening the state boundary away.
func (m radarModel) displayItems() []radarLine {
	var items []radarLine
	if m.currentRow != nil {
		current := *m.currentRow
		items = append(items,
			radarLine{header: "CURRENT"},
			radarLine{row: current, label: true},
		)
	}
	parent := func(p rigStatus) {
		// A row with one live agent has one meaningful destination. Fold the
		// agent's fresher context into the row and make Enter target that pane
		// exactly. With several agents a rig becomes a group label: only the
		// children are choices, so the cursor doesn't stop on an ambiguous parent.
		// Bare sessions fold too. Their path is their only identity, but the fold
		// keeps the row's own title, so nothing is lost; leaving them unfolded
		// drew every remote rig as two lines, its session and then its agent.
		if len(p.agents) == 1 {
			c := p.agents[0]
			display := p
			// The subject stays — that is what tells you which row this is. The
			// agent's title rides along verbatim for the cursor row to show, and
			// Enter targets the agent's pane, which was always the useful half of
			// the fold.
			display.activity = strings.TrimSpace(c.Context)
			// A rig reads attention from its own session; a bare session has
			// nothing but this agent, so the agent's state is the row's.
			if p.bare && c.Working {
				display.Agent = "working"
			}
			action := display
			action.child = true
			action.session = rigSession{name: c.Target, b: surfaceNamed(c.Surface)}
			items = append(items, radarLine{row: display, action: &action})
			return
		}

		items = append(items, radarLine{row: p, label: !p.bare && len(p.agents) > 1})
		// Label children by window only when they span more than one — a repo
		// name places the runtime agent vs the rfd agent, but two agents in one
		// window are told apart by their context, so the repeated name is noise.
		windows := map[string]bool{}
		for _, c := range p.agents {
			windows[c.Window] = true
		}
		showLabel := len(windows) > 1
		for i, c := range p.agents {
			key := ""
			if showLabel {
				key = c.Window
			}
			title := strings.TrimSpace(c.Context)
			if title == "" && !p.bare {
				title = p.Title
			}
			agent := ""
			if c.Working {
				agent = "working"
			}
			target := rigSession{name: c.Target, b: surfaceNamed(c.Surface)}
			display := rigStatus{child: true, session: target, Title: title, childKey: key, Agent: agent}
			action := p
			action.child = true
			action.session = target
			action.Title = title
			action.childKey = key
			action.Agent = agent
			items = append(items, radarLine{
				row:    display,
				child:  true,
				last:   i == len(p.agents)-1,
				action: &action,
			})
		}
	}
	for _, section := range m.parentSections() {
		if len(section.rows) == 0 {
			continue
		}
		items = append(items, radarLine{header: section.header})
		for _, p := range section.rows {
			parent(p)
		}
	}
	return items
}

type radarSection struct {
	header string
	rows   []rigStatus
}

// boardRows flattens the section parents for callers that care about selection
// order but not headers: in-flight MRU rows first, parked review-priority rows
// second.
func (m radarModel) boardRows() []rigStatus {
	sections := m.parentSections()
	var rows []rigStatus
	for _, section := range sections {
		rows = append(rows, section.rows...)
	}
	return rows
}

func (m radarModel) parentSections() []radarSection {
	live := make([]rigStatus, 0, len(m.inflight)+len(m.sessions))
	live = append(live, m.inflight...)
	live = append(live, m.sessions...)
	sort.SliceStable(live, func(i, j int) bool {
		return m.moreRecentlyTouched(live[i], live[j])
	})

	parked := append([]rigStatus(nil), m.parked...)
	sort.SliceStable(parked, func(i, j int) bool {
		return m.moreRecentlyTouched(parked[i], parked[j])
	})

	// History is hidden at rest. The popup's rows belong to live work, and a
	// busy week of teardowns would push it off the fold for rows that are, by
	// definition, finished. A filter reveals it instead, because the moment
	// this exists for is the one where you search for a rig without knowing
	// it's gone: coming back empty would teach you it never existed. ctrl+t
	// opens the whole window deliberately.
	//
	// It arrives newest-death-first from the store and stays that way; it's the
	// one section whose order isn't a judgment about what needs you.
	var history []rigStatus
	if m.filter != "" || m.showHistory {
		history = append(history, m.history...)
	}

	if m.filter != "" {
		live = m.rankRows(live)
		parked = m.rankRows(parked)
		history = m.rankRows(history)
	}
	sections := []radarSection{
		{header: "IN FLIGHT", rows: live},
		{header: "PARKED / AWAITING REVIEW", rows: parked},
	}
	// Only when there's something to show. The radar lives in a popup where
	// rows are expensive, and a permanent empty header would cost a line on
	// every board for the rare occasion it has content.
	if len(history) > 0 {
		sections = append(sections, radarSection{header: "RECENTLY TORN DOWN", rows: history})
	}
	return sections
}

// recency is the timestamp radar both displays and sorts on. A live tmux
// attachment can move a row to the top immediately; the manifest's durable
// last-touched stamp preserves that order after the session goes away. Legacy
// rigs and history rows fall back to Created. Agent output is intentionally not
// part of this key: background work should update state without moving rows.
func (m radarModel) recency(s rigStatus) int64 {
	var r int64
	if s.bare {
		r = m.attached[s.session.key()]
	} else {
		r = m.attached[s.muxKey()]
	}
	if t := s.LastTouched.Unix(); t > r {
		r = t
	}
	if c := s.Created.Unix(); c > r {
		r = c
	}
	return r
}

func (m radarModel) touchedAt(s rigStatus) time.Time {
	if unix := m.recency(s); unix > 0 {
		return time.Unix(unix, 0)
	}
	return time.Time{}
}

// moreRecentlyTouched deliberately returns false for a tie, leaving the stable
// sort's existing order alone. Equal second-resolution touch stamps are common
// when a rig is created and entered in one operation; inventing a secondary
// priority there would create motion without a newer touch.
func (m radarModel) moreRecentlyTouched(a, b rigStatus) bool {
	return m.recency(a) > m.recency(b)
}

// screenLine is one rendered row of the board: a blank separator, a section
// header, or a display item, tagged with the selectable cursor index it maps to
// (-1 for headers and non-selectable parent labels). View renders from this and
// the mouse handler hit-tests against it, so the two share one notion of what
// sits on each line.
type screenLine struct {
	item   radarLine
	blank  bool
	cursor int
}

// boardLines expands the display items into the exact sequence of screen lines,
// blank section-separators included, numbering the selectable ones. len(result)
// is precisely how many lines View emits.
func (m radarModel) boardLines() []screenLine {
	var lines []screenLine
	sel := 0
	for _, it := range m.displayItems() {
		if it.header != "" {
			if len(lines) > 0 {
				lines = append(lines, screenLine{blank: true, cursor: -1})
			}
			lines = append(lines, screenLine{item: it, cursor: -1})
			continue
		}
		if _, ok := it.selectableRow(); !ok {
			lines = append(lines, screenLine{item: it, cursor: -1})
			continue
		}
		lines = append(lines, screenLine{item: it, cursor: sel})
		sel++
	}
	return lines
}

// rows is the selectable list the cursor walks. A lone child is folded into its
// rig row; a parent with several children is only a label, leaving one cursor
// stop per concrete agent destination.
func (m radarModel) rows() []rigStatus {
	items := m.displayItems()
	out := make([]rigStatus, 0, len(items))
	for _, it := range items {
		if row, ok := it.selectableRow(); ok {
			out = append(out, row)
		}
	}
	return out
}

// rankRows scores the given sections against the query, drops the misses, and
// sorts survivors by score descending. With no query it returns the sections
// concatenated in order, untouched. Ties keep that order (each section is
// already MRU/urgency/frecency-sorted), so equally-good matches still fall out
// sensibly.
func (m radarModel) rankRows(sections ...[]rigStatus) []rigStatus {
	if m.filter == "" {
		var out []rigStatus
		for _, sec := range sections {
			out = append(out, sec...)
		}
		return out
	}
	type scored struct {
		s     rigStatus
		score float64
	}
	var xs []scored
	for _, sec := range sections {
		for _, s := range sec {
			if score, ok := fuzzyScore(m.filter, radarHaystack(s)); ok {
				xs = append(xs, scored{s, score})
			}
		}
	}
	sort.SliceStable(xs, func(i, j int) bool { return xs[i].score > xs[j].score })

	out := make([]rigStatus, len(xs))
	for i, x := range xs {
		out[i] = x.s
	}
	return out
}

// agentPlaceholder is Claude Code's default title before a task is named — the
// tell that an agent is open but idle-blank rather than mid-task.
const agentPlaceholder = "Claude Code"

// piIdleTitle is how Pi titles its pane before a session is named: "π - " and
// the cwd's basename. A named session adds its name in between, so a title
// with exactly one separator is the unnamed, placeholder shape.
const piIdleTitle = "π - "

func isAgentPlaceholder(title string) bool {
	if rest, ok := strings.CutPrefix(title, piIdleTitle); ok {
		return !strings.Contains(rest, " - ")
	}
	return title == agentPlaceholder || title == "Codex" || title == "Antigravity"
}

// stripAgentGlyph peels Claude Code's leading state glyph off a pane title,
// leaving just the task text. The glyph is either ✳ (the resting star) or a
// braille spinner frame (U+2800–U+28FF) captured mid-animation; either way it's
// one rune plus a space. A title with no such glyph comes back unchanged, which
// is also how callers tell an agent pane from a plain shell.
func stripAgentGlyph(title string) string {
	r := []rune(title)
	if len(r) == 0 {
		return title
	}
	if r[0] == '✳' || (r[0] >= 0x2800 && r[0] <= 0x28FF) {
		return strings.TrimSpace(string(r[1:]))
	}
	return title
}

// hayField is one segment of a row's fuzzy haystack, tagged with the rendered
// column it maps back to ("id", "title", "pr") or "" when it's match-only text
// with no cell of its own (a bare session's raw name). The tag is what lets a
// match light up the exact runes it landed on. A "pr" field also says which of
// the row's PRs it is, since each one draws its own tail segment.
type hayField struct {
	text  string
	field string
	pr    int
}

// radarHayFields is a row's fuzzy haystack split into rendered fields: a rig by
// its id and title, a bare session or create-row by its path-title plus the raw
// session name (what you'd half-remember typing, though it has no column to
// bold). Each live agent's task context rides along too, so a row is findable by
// the text the board actually shows on its dangled children — "Evaluate UPS
// options", not just the repo path. Those are match-only (no column of their
// own): the hit lights up on the child row that carries the words, not up here.
//
// A rig's repos ride along the same way, because which repo you're working in is
// half of how you remember a task ("the runtime one") and a rig's flat basedir
// says nothing about it — unlike a bare session, whose path-title carries the
// repo already. They're the full owner/repo: the slash is a boundary the scorer
// rewards, so "runtime" still lands cleanly on mirendev/runtime, and the owner
// costs nothing but buys "phinze" as a way to sweep up personal work.
//
// So does every PR the row's tail shows, merged and closed included, because
// "which rig was #1277" is still a question after it lands. Each one is the
// owner/repo, "#", and the number as one run, then its title: that single run is
// what lets "1277", "#1277", and "runtime#1277" all land contiguously, and the
// title is how you find a rig by what its PR says rather than what the ticket
// said. Only the "#N" has a cell to light up; the title is match-only.
func radarHayFields(s rigStatus) []hayField {
	var fields []hayField
	if s.bare {
		fields = []hayField{{text: s.Title, field: "title"}, {text: s.session.name}}
		// An icon stands in for a remote session's place in its title, so the
		// place is matched here instead.
		if s.session.b != nil {
			if place := surfacePlace(s.session.b.Surface()); place != "" {
				fields = append(fields, hayField{text: place})
			}
		}
	} else {
		fields = []hayField{{text: s.ID, field: "id"}, {text: s.Title, field: "title"}}
		if s.remote != nil {
			fields = append(fields, hayField{text: surfacePlace(s.remote.surface)})
		}
	}
	for _, repo := range s.Repos {
		fields = append(fields, hayField{text: repo.Name})
	}
	for _, c := range s.agents {
		if ctx := strings.TrimSpace(c.Context); ctx != "" {
			fields = append(fields, hayField{text: ctx})
		}
	}
	for i, pr := range s.PRs {
		fields = append(fields, hayField{radarPRHay(pr), "pr", i})
	}
	return fields
}

// radarPRHay is one PR's haystack text: "owner/repo#N title".
func radarPRHay(pr rigPR) string {
	return fmt.Sprintf("%s#%d %s", pr.Repo, pr.Number, pr.Title)
}

// radarHaystack is the flat text a row is fuzzy-matched against: its fields
// joined by spaces.
func radarHaystack(s rigStatus) string {
	fields := radarHayFields(s)
	parts := make([]string, len(fields))
	for i, f := range fields {
		parts[i] = f.text
	}
	return strings.Join(parts, " ")
}

// radarHits is where a query landed on a row's rendered cells, as rune offsets
// into each: the id, the title, and per PR index the "#N" its tail segment draws.
type radarHits struct {
	id, title map[int]bool
	pr        map[int]map[int]bool
}

// radarMatchFields buckets the query's matched haystack positions back into the
// rendered id, title, and PR-number cells, so renderRow can bold exactly the
// runes that matched. Positions on the joining spaces or in a match-only field
// (a bare session's name, a PR's repo or title) have no cell and are dropped.
func radarMatchFields(query string, s rigStatus) radarHits {
	h := radarHits{id: map[int]bool{}, title: map[int]bool{}, pr: map[int]map[int]bool{}}
	if query == "" {
		return h
	}
	fields := radarHayFields(s)
	var runes []rune
	starts := make([]int, len(fields))
	for i, f := range fields {
		if i > 0 {
			runes = append(runes, ' ')
		}
		starts[i] = len(runes)
		runes = append(runes, []rune(f.text)...)
	}
	hits := fuzzyPositions(query, string(runes))
	for i, f := range fields {
		start, n := starts[i], len([]rune(f.text))
		// A PR's cell is its "#N", which sits right after the owner/repo.
		var numAt, numLen int
		if f.field == "pr" {
			pr := s.PRs[f.pr]
			numAt = len([]rune(pr.Repo))
			numLen = len(fmt.Sprintf("#%d", pr.Number))
		}
		for p := range hits {
			if p < start || p >= start+n {
				continue
			}
			switch off := p - start; f.field {
			case "id":
				h.id[off] = true
			case "title":
				h.title[off] = true
			case "pr":
				if off >= numAt && off < numAt+numLen {
					if h.pr[f.pr] == nil {
						h.pr[f.pr] = map[int]bool{}
					}
					h.pr[f.pr][off-numAt] = true
				}
			}
		}
	}
	return h
}

// fuzzyPositions is the set of haystack rune indices the query matched, unioned
// across its space-separated terms — the highlight companion to fuzzyScore.
func fuzzyPositions(query, hay string) map[int]bool {
	hits := map[int]bool{}
	lower := strings.ToLower(hay)
	for term := range strings.FieldsSeq(strings.ToLower(query)) {
		for _, p := range matchPositions(term, lower) {
			hits[p] = true
		}
	}
	return hits
}

// fuzzyMatch reports whether a row survives the query at all (used where only
// presence matters). Matching is the score's yes/no: every space-separated term
// must be a case-insensitive subsequence of the haystack.
func fuzzyMatch(query, hay string) bool {
	_, ok := fuzzyScore(query, hay)
	return ok
}

// fuzzyScore rates how well a query fits a haystack, fzy-style. The query splits
// on spaces into terms; every term must match (AND), and the total is the sum of
// each term's best alignment score. A higher number is a tighter, more
// boundary-aligned match. The bool is false the moment any term fails to match.
func fuzzyScore(query, hay string) (float64, bool) {
	hay = strings.ToLower(hay)
	total := 0.0
	matched := false
	for term := range strings.FieldsSeq(strings.ToLower(query)) {
		matched = true
		score, ok := matchScore(term, hay)
		if !ok {
			return 0, false
		}
		total += score
	}
	if !matched {
		return 0, true // empty query matches everything, score-neutral
	}
	return total, true
}

// Fuzzy scoring weights, lifted from fzy: consecutive matched runes and matches
// landing on a boundary (after a path slash, a word separator, a dot) score
// well; gaps cost a little, leading gaps least. Tuned so "runtime" beats a
// scattered r-u-n-t-i-m-e strewn across an unrelated path.
const (
	scoreGapLeading       = -0.005
	scoreGapTrailing      = -0.005
	scoreGapInner         = -0.01
	scoreMatchConsecutive = 1.0
	scoreMatchSlash       = 0.9
	scoreMatchWord        = 0.8
	scoreMatchDot         = 0.6
)

// matchBonus is the boundary bonus a matched rune earns from the rune before it:
// the char after a slash, separator, or dot reads as the start of a segment and
// is what people usually aim at. Inputs are already lowercased.
func matchBonus(prev rune) float64 {
	switch prev {
	case '/':
		return scoreMatchSlash
	case '-', '_', ' ', '#':
		return scoreMatchWord
	case '.':
		return scoreMatchDot
	default:
		return 0
	}
}

// matchMatrices runs fzy's two-matrix DP of needle against hay: D[i][j] is the
// best score ending with needle[i] aligned on hay[j], M[i][j] the best over
// hay[0..j]. Both callers — the score and the highlight backtrace — share it.
// Caller guarantees 0 < len(needle) <= len(hay).
func matchMatrices(nr, hr []rune) (D, M [][]float64) {
	n, m := len(nr), len(hr)

	// Boundary bonus per haystack position; the string start counts as a slash
	// so a leading match is treated as a segment start.
	bonus := make([]float64, m)
	prev := '/'
	for j, c := range hr {
		bonus[j] = matchBonus(prev)
		prev = c
	}

	negInf := math.Inf(-1)
	D = make([][]float64, n)
	M = make([][]float64, n)
	for i := range D {
		D[i] = make([]float64, m)
		M[i] = make([]float64, m)
	}
	for i := range n {
		prevScore := negInf
		gap := scoreGapInner
		if i == n-1 {
			gap = scoreGapTrailing
		}
		for j := range m {
			if nr[i] == hr[j] {
				score := negInf
				switch {
				case i == 0:
					score = float64(j)*scoreGapLeading + bonus[j]
				case j > 0:
					score = math.Max(M[i-1][j-1]+bonus[j], D[i-1][j-1]+scoreMatchConsecutive)
				}
				D[i][j] = score
				prevScore = math.Max(score, prevScore+gap)
				M[i][j] = prevScore
			} else {
				D[i][j] = negInf
				prevScore += gap
				M[i][j] = prevScore
			}
		}
	}
	return D, M
}

// matchScore aligns needle against hay with fzy's DP and returns the total
// score, or (0, false) when needle isn't a subsequence of hay at all. Cost is
// O(len(needle)·len(hay)); both are short here.
func matchScore(needle, hay string) (float64, bool) {
	nr, hr := []rune(needle), []rune(hay)
	n, m := len(nr), len(hr)
	if n == 0 {
		return 0, true
	}
	if n > m {
		return 0, false
	}
	_, M := matchMatrices(nr, hr)
	final := M[n-1][m-1]
	if math.IsInf(final, -1) {
		return 0, false
	}
	return final, true
}

// matchPositions returns, for a matching needle, the hay rune index each needle
// rune aligns to under the optimal score — fzy's backtrace through the same DP
// matchScore rates. Nil when needle isn't a subsequence. It walks the rows back
// to front, taking the cell that realized M's best and locking onto consecutive
// runs (a match that earned the consecutive bonus must have had its predecessor
// adjacent), which reproduces the alignment the score rewarded.
func matchPositions(needle, hay string) []int {
	nr, hr := []rune(needle), []rune(hay)
	n, m := len(nr), len(hr)
	if n == 0 || n > m {
		return nil
	}
	D, M := matchMatrices(nr, hr)
	if math.IsInf(M[n-1][m-1], -1) {
		return nil
	}
	positions := make([]int, n)
	matchRequired := false
	j := m - 1
	for i := n - 1; i >= 0; i-- {
		for ; j >= 0; j-- {
			if math.IsInf(D[i][j], -1) {
				continue
			}
			if matchRequired || D[i][j] == M[i][j] {
				if i > 0 && j > 0 && M[i][j] == D[i-1][j-1]+scoreMatchConsecutive {
					matchRequired = true
				}
				positions[i] = j
				j--
				break
			}
		}
	}
	return positions
}

func prsFetched(prs map[string][]rigPR, slug string) bool {
	_, ok := prs[slug]
	return ok
}

// radarStateCell is the state column: live agent state for an in-flight rig,
// review disposition for a parked one ("…" while the fetch is still out).
func radarStateCell(s rigStatus, fetched bool) string {
	// A history row's state isn't "what is it doing" but "can I get it back",
	// which is the only question you'd have about a rig that no longer exists.
	if s.stone != nil {
		if s.stone.resurrectable() {
			return "↺ " + s.stone.Session.Agent
		}
		return "no session"
	}
	if s.Parked {
		if !fetched {
			return "…"
		}
		return parkedDisposition(s.PRs)
	}
	return agentMarker(s)
}

var (
	radarHeaderStyle = lipgloss.NewStyle().Bold(true).Faint(true)
	radarCursorStyle = lipgloss.NewStyle().Reverse(true)
	radarFaintStyle  = lipgloss.NewStyle().Faint(true)
	radarGoodStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	radarHotStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	radarWarnStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	radarDoneStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("5"))
	radarErrStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Faint(true)
	radarMatchStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("6")).Bold(true)
)

// radarStateStyle colors a state word by urgency: red for what wants you
// (changes requested), green for live/mergeable, magenta for done, faint for
// everything quiet.
func radarStateStyle(state string) lipgloss.Style {
	switch state {
	case "working", "approved":
		return radarGoodStyle
	case "changes requested":
		return radarHotStyle
	case "merged":
		return radarDoneStyle
	default:
		return radarFaintStyle
	}
}

// radarMaxID caps the id cell. Ticket and review ids are short by construction;
// the ones that run long are a slugified restatement of the title sitting two
// columns to the left, so clipping costs nothing — and uncapped, one such row
// sets a width every other row pays for. The collapse loop drops the tail
// before the id, so a single 56-character kickoff slug was quietly taking every
// PR and CI glyph on the board with it.
const radarMaxID = 20

// radarIDCell is the id as the board draws it, clipped to radarMaxID. Kind used
// to lead it and now rides the left edge instead, where ls and sweep put it and
// where the eye is already scanning. It comes back empty for a row with nothing
// to say —
// a bare tmux session, or a `rig new` rig whose id is only its own title
// slugified, where drawing it means printing the title twice in one row.
type radarIDCell struct {
	id      string // as displayed, so possibly clipped
	clipped bool
}

func newRadarIDCell(s rigStatus) radarIDCell {
	if s.bare || s.ID == "" {
		return radarIDCell{}
	}
	clip := func() radarIDCell {
		return radarIDCell{id: radarTruncate(s.ID, radarMaxID), clipped: len(s.ID) > radarMaxID}
	}
	// A tombstone carries no manifest to read a kind from, and its tail already
	// answers the only live question about it.
	if s.stone != nil {
		return clip()
	}
	kind := rigKindOf(s)
	// kickoffID is the function that produced this id, so asking it is an exact
	// test for "the id is the title" rather than a guess about slug shapes. A
	// rig whose title has since moved on fails the test and keeps its id, which
	// is the right way round to be wrong.
	if kind == rigKindLoose && s.ID == kickoffID(s.Title) {
		return radarIDCell{}
	}
	return clip()
}

func (c radarIDCell) empty() bool { return c.id == "" }

// plain is the cell as it occupies space, which is what the width math and the
// selected row's unstyled render both need.
func (c radarIDCell) plain() string { return c.id }

// radarGlyph is the fixed-width status cell: one glyph whose shape and color
// carry the row's state, so the PR fan-out landing never shifts the layout.
// In-flight rigs read agent attention; parked rigs read review disposition.
// Glyphs are conservative nerd-font codepoints (classic FA + octicons).
func radarGlyph(s rigStatus, fetched bool) (string, lipgloss.Style) {
	// A history row is gone; the only state worth a glyph is whether it can
	// come back. The recycle arrow reads as "restore" without borrowing any of
	// the live vocabulary, and an unrecoverable one stays a faint dot.
	if s.stone != nil {
		if s.stone.resurrectable() {
			return "↺", radarWarnStyle
		}
		return "·", radarFaintStyle
	}
	if s.bare {
		// A plain session carries no rig state to read; an open ring marks it
		// as "just a place to land" without competing with the rigs' dots. It
		// lights the way a rig's dot does when the agent folded into it is
		// working, since that row is the only place the board shows it.
		if s.Agent == "working" {
			return "○", radarGoodStyle
		}
		return "○", radarFaintStyle
	}
	// A half-built rig is the one row Enter cannot land on, so it stays out of
	// the dot vocabulary entirely rather than borrowing the faint dot that means
	// "idle, go ahead".
	if s.Building != "" {
		return "⚠", radarWarnStyle
	}
	if s.Parked {
		if !fetched {
			return "…", radarFaintStyle
		}
		switch parkedDisposition(s.PRs) {
		case "changes requested":
			return "", radarHotStyle // comment
		case "approved":
			return "", radarGoodStyle // thumbs-up: approved
		case "merged":
			return "", radarDoneStyle // git merge
		case "no PR":
			return "·", radarFaintStyle
		default: // waiting
			return "", radarFaintStyle // eye: awaiting review
		}
	}
	// The agent's own report, where it made one, tells waiting on Paul apart
	// from quiet: blocked is hot even beside a working agent, and a finished
	// turn is warm once nothing in the rig is still working.
	if as := s.AgentStatus; as != nil {
		switch {
		case as.State == "blocked":
			return "●", radarHotStyle
		case as.State == "done" && s.Agent != "working":
			return "●", radarWarnStyle
		}
	}
	switch s.Agent {
	case "working":
		return "●", radarGoodStyle
	case "idle":
		return "●", radarFaintStyle
	case agentNone:
		// The session is up but nothing is in the agent seat: Enter resumes
		// it, and it shouldn't hide among the quiet rigs until someone does.
		return "◌", radarWarnStyle
	default:
		return "·", radarFaintStyle
	}
}

// radarReviewGlyph is the per-PR review glyph for the tail: where the PR stands
// with human review, drawn from a different icon family than radarChecksGlyph's
// CI so an approved review (thumbs-up) never wears the same check as passing CI,
// nor awaiting-review (eye) the same clock as pending CI. A merged or closed PR
// has no live review to show, so it trails no review glyph.
func radarReviewGlyph(pr rigPR) (string, lipgloss.Style) {
	if pr.State != "OPEN" {
		return "", radarFaintStyle
	}
	switch pr.Review {
	case "CHANGES_REQUESTED":
		return "", radarHotStyle // comment: your move
	case "APPROVED":
		return "", radarGoodStyle // thumbs-up: go merge
	default: // REVIEW_REQUIRED or "" — still out for review
		return "", radarFaintStyle // eye: awaiting review
	}
}

// radarChecksGlyph is the per-PR CI glyph for the tail.
func radarChecksGlyph(checks string) (string, lipgloss.Style) {
	switch checks {
	case "passing":
		return "", radarGoodStyle
	case "failing":
		return "", radarHotStyle
	case "pending":
		return "", radarWarnStyle
	default:
		return "", radarFaintStyle
	}
}

// radarPRNumStyle colors a PR number by its state; open stays faint because
// the tail is detail, not the headline.
func radarPRNumStyle(state string) lipgloss.Style {
	switch state {
	case "MERGED":
		return radarDoneStyle
	case "CLOSED":
		return radarHotStyle
	default:
		return radarFaintStyle
	}
}

// tailSeg is one pre-styled piece of a row's right-hand tail, carrying its
// plain form so width math and the selected row's unstyled render stay honest.
type tailSeg struct {
	plain  string
	styled string
}

// radarTailSegs builds the append-only detail that trails a row: for a parked
// rig the disposition spelled out (the glyph's legend rides along), then each PR
// as number + review glyph + CI glyph, repo-prefixed when the rig spans repos.
// The review glyph is what surfaces review state on in-flight rigs too, not just
// parked ones. Loading reads as a bare "…"; an in-flight rig with no PR trails
// nothing at all. Under a filter, a PR number the query landed on bolds its
// matched digits, so typing "1277" shows you which PR it found.
func radarTailSegs(s rigStatus, fetched bool, query string) []tailSeg {
	if s.bare {
		return nil
	}
	// History rows are never enriched (rigRows excludes them), so the "not
	// fetched yet" ellipsis below would be a permanent lie. Their tail says how
	// to get the rig back instead, which is the only live question about it.
	if s.stone != nil {
		if s.stone.resurrectable() {
			return []tailSeg{{s.stone.Session.Agent, radarFaintStyle.Render(s.stone.Session.Agent)}}
		}
		return []tailSeg{{"no session", radarFaintStyle.Render("no session")}}
	}
	// Ahead of the fetch check: a half-built rig has no PR to wait on and its
	// state is already known locally, so it should never sit at "…".
	if s.Building != "" {
		return []tailSeg{{"half-built", radarWarnStyle.Render("half-built")}}
	}
	// Peers lead the tail and don't wait on the PR fetch: they're a local
	// fact, and a dev environment still running is worth seeing before
	// anything about review. Only running ones count; a stopped peer costs
	// nothing and the board JSON has the full list.
	var segs []tailSeg
	if n := runningPeers(s.peers); n > 0 {
		plain := fmt.Sprintf("%d peers", n)
		if n == 1 {
			plain = "1 peer"
		}
		segs = append(segs, tailSeg{plain, radarWarnStyle.Render(plain)})
	}
	if !fetched {
		return append(segs, tailSeg{"…", radarFaintStyle.Render("…")})
	}
	if s.Parked {
		disp := parkedDisposition(s.PRs)
		segs = append(segs, tailSeg{disp, radarStateStyle(disp).Render(disp)})
	}
	hits := radarTailPRHits(query, s)
	for i, pr := range s.PRs {
		plain := radarPRLabel(s, pr)
		numStyle := radarPRNumStyle(pr.State)
		styled := highlightRunesBase(plain, hits[i], &numStyle)
		if g, st := radarReviewGlyph(pr); g != "" {
			plain += " " + g
			styled += " " + st.Render(g)
		}
		if g, st := radarChecksGlyph(pr.Checks); g != "" {
			plain += " " + g
			styled += " " + st.Render(g)
		}
		segs = append(segs, tailSeg{plain, styled})
	}
	return segs
}

// radarPRLabel is how a PR's number reads in the tail: "#N", repo-prefixed
// when the rig spans repos.
func radarPRLabel(s rigStatus, pr rigPR) string {
	if len(s.PRs) > 1 {
		return fmt.Sprintf("%s #%d", shortRepo(pr.Repo), pr.Number)
	}
	return fmt.Sprintf("#%d", pr.Number)
}

// radarTailPRHits is radarMatchFields' per-PR "#N" hits moved into each PR
// label's own coordinates, past the repo prefix a multi-repo rig draws.
func radarTailPRHits(query string, s rigStatus) map[int]map[int]bool {
	out := map[int]map[int]bool{}
	for i, numHits := range radarMatchFields(query, s).pr {
		label := []rune(radarPRLabel(s, s.PRs[i]))
		shift := len(label) - len(fmt.Sprintf("#%d", s.PRs[i].Number))
		out[i] = map[int]bool{}
		for off := range numHits {
			out[i][off+shift] = true
		}
	}
	return out
}

// radarColumns is the resolved column layout for one render: each cell's width
// (zero means the cell is dropped) and the screen column the title starts at,
// which is also where dangled children indent their branch. Widths come only
// from parent rows so children never widen a column, and a fetch landing swaps a
// glyph in place without shifting anything.
type radarColumns struct {
	wKind                    int // 0 when no row on the board has a kind, and then it vanishes
	wID, wAge, wTitle, wTail int
	titleAt                  int
}

// radarTailWidth is the display width of a row's rendered PR tail (plain), the
// segments joined the way the row draws them. Zero for a row with no tail.
func (m radarModel) radarTailWidth(s rigStatus) int {
	segs := radarTailSegs(s, prsFetched(m.prs, s.Slug), "")
	w := 0
	for i, seg := range segs {
		if i > 0 {
			w += 2
		}
		w += lipgloss.Width(seg.plain)
	}
	return w
}

// columns resolves the board's column widths against the popup width. Age, title,
// and the ticket id come from the widest parent cell; the tail is the widest tail
// actually present (so absent PRs reserve nothing). The left frame — gutter, age,
// glyph — always stays and the title starts right after it, so an id-less session
// row leaves no gap down the left. The ticket id and PR tail are right-hand
// detail: low value, and the first to collapse (tail before id) once the popup
// can't seat them and still leave the title a readable width.
func (m radarModel) columns(items []radarLine) radarColumns {
	var wID, wAge, wTitle, wTail int
	for _, it := range items {
		if it.header != "" || it.child {
			continue
		}
		wID = max(wID, lipgloss.Width(newRadarIDCell(it.row).plain()))
		wAge = max(wAge, lipgloss.Width(age(m.touchedAt(it.row))))
		wTitle = max(wTitle, lipgloss.Width(it.row.Title))
		wTail = max(wTail, m.radarTailWidth(it.row))
	}
	// Kind sits on the hard-left edge just inside the cursor gutter, the same
	// place ls and sweep put it. It collapses to nothing when no row on the
	// board has a kind to show, so an all-loose board spends no width on a
	// marker it would never draw.
	wKind := 0
	for _, it := range items {
		if it.header != "" || it.child {
			continue
		}
		if rigKindGlyph(rigKindOf(it.row)) != "" && it.row.stone == nil {
			wKind = 2
			break
		}
	}
	const gutter, gap, glyph = 2, 2, 1
	// Left frame, always present; the title starts here and fills rightward.
	titleAt := gutter + wKind + wAge + gap + glyph + gap

	// Unknown width (not yet sized): everything at its desired width, no drops.
	if m.width <= 0 {
		return radarColumns{wKind, wID, wAge, wTitle, wTail, titleAt}
	}

	// Collapse the right-hand detail — tail before id — until the title clears
	// its floor or nothing droppable remains. The floor is the smaller of the
	// readable minimum and what the titles actually want, so short titles never
	// trigger a drop for room they wouldn't use.
	keepID, keepTail := wID > 0, wTail > 0
	floor := min(wTitle, radarMinTitle)
	need := func() int {
		n := 0
		if keepTail {
			n += gap + wTail
		}
		if keepID {
			n += gap + wID
		}
		return n
	}
	for keepTail || keepID {
		if m.width-titleAt-need() >= floor {
			break
		}
		if keepTail {
			keepTail = false
			continue
		}
		keepID = false
	}
	if !keepID {
		wID = 0
	}
	if !keepTail {
		wTail = 0
	}
	wTitle = max(8, min(wTitle, m.width-titleAt-need()))
	return radarColumns{wKind, wID, wAge, wTitle, wTail, titleAt}
}

// kindCell is the left-edge kind marker: the glyph and a space, padded to the
// same two cells for a row that has no kind so the age column beneath stays
// aligned, and empty when the column collapsed. A history row is deliberately
// blank — a tombstone carries no manifest to read a kind from, and its glyph
// and tail already answer the only live question about it.
func (m radarModel) kindCell(s rigStatus, cols radarColumns) string {
	if cols.wKind == 0 {
		return ""
	}
	if s.stone == nil {
		if g := rigKindGlyph(rigKindOf(s)); g != "" {
			return g + " "
		}
	}
	return "  "
}

// View is view painted onto an opaque background when the popup host asked
// for one. See paintBackground.
func (m radarModel) View() string {
	return paintBackground(m.view(), m.width, m.height, radarPaint)
}

func (m radarModel) view() string {
	if m.newRig != nil {
		return m.newRig.View()
	}
	// A prompt rides at the top whenever there's a query to show, so the text
	// lands where fzf trained the eye and stays put while the list below narrows.
	// The resting board shows no prompt: it reads as a clean HUD until you type.
	typing := m.filter != ""
	prompt := ""
	if typing {
		prompt = radarFaintStyle.Render("/ ") + m.filter + radarFaintStyle.Render("▌") + "\n\n"
	}
	prompt = m.inboxLine() + m.surfaceLine() + m.leavingLine() + prompt

	var footer string
	toggle := "park/wake"
	// A selected history row has no park verb at all, so the footer advertises
	// what Enter will actually do instead of offering an action that errors.
	onStone := false
	if rows := m.rows(); len(rows) > 0 && m.cursor < len(rows) {
		s := rows[m.cursor]
		switch {
		case s.stone != nil:
			onStone = true
		case !s.bare && s.Path != "" && s.remote == nil:
			if s.Parked {
				toggle = "wake"
			} else {
				toggle = "park"
			}
		}
	}
	switch {
	case m.actionPending:
		footer = radarFaintStyle.Render("opening selected destination…")
	case m.leaveMenu:
		footer = radarFaintStyle.Render("p park · d down · esc cancel")
	case m.leaveChecking:
		footer = radarFaintStyle.Render("checking whether it can come down… · esc cancel")
	case m.leave != "":
		footer = radarFaintStyle.Render("type filter · enter " + m.leave + " & go · ^n " + m.leave + " & new · esc cancel")
	case m.filter != "" && onStone:
		footer = radarFaintStyle.Render("type to filter · enter resurrect · esc clear")
	case m.filter != "":
		footer = radarFaintStyle.Render("type to filter · enter go · ^p " + toggle + " · esc clear")
	default:
		// The history hint carries its own state, because a hidden section is
		// otherwise undiscoverable and a shown one needs a way back.
		hist := "^t history"
		if m.showHistory {
			hist = "^t hide history"
		}
		footer = radarFaintStyle.Render("type filter · enter go · ^n new · ^p " + toggle + " · ^r refresh · " + hist + " · esc/^q quit")
	}

	items := m.displayItems()
	selectable := 0
	for _, it := range items {
		if _, ok := it.selectableRow(); ok {
			selectable++
		}
	}
	if selectable == 0 {
		if m.currentRow == nil {
			msg := "  nothing to pick"
			if m.filter != "" {
				msg = radarFaintStyle.Render("  no matches")
			}
			return "\n" + prompt + msg + "\n\n" + footer + m.radarErrorLines() + "\n"
		}
		if m.filter != "" {
			footer = radarFaintStyle.Render("no other matches · esc clear")
		} else {
			footer = radarFaintStyle.Render("nothing else to pick · ^n new · ^r refresh · esc/^q quit")
		}
	}

	// Resolve the column layout for this frame: cell widths, and where the title
	// (and each child's branch) start. A zero width means that cell collapsed
	// because the popup was too narrow to seat it and still leave the title room.
	cols := m.columns(items)

	renderRow := func(selected bool, s rigStatus) string {
		fetched := m.prsFetched(s)
		glyph, gstyle := radarGlyph(s, fetched)

		// Right-margin detail for this row: the ticket id then the PR tail, each
		// shown only when the layout kept its column. They trail immediately after
		// the title (not in a reserved column), so a row without a ticket or a PR
		// hands that width straight to its title instead of leaving a hole. The id
		// is faint — low-value detail — and bolds its matched runes when filtering.
		var rightPlain, rightStyled []string
		if idCell := newRadarIDCell(s); cols.wID > 0 && !idCell.empty() {
			// Match bolding is scoped to the id's own runes, so it can only be
			// drawn against the id in full. A clipped one renders plain rather
			// than bolding runes that have shifted out from under their hits.
			styled := radarFaintStyle.Render(idCell.id)
			if m.filter != "" && !idCell.clipped {
				styled = highlightRunesBase(idCell.id, radarMatchFields(m.filter, s).id, &radarFaintStyle)
			}
			rightPlain, rightStyled = append(rightPlain, idCell.plain()), append(rightStyled, styled)
		}
		if cols.wTail > 0 {
			for _, seg := range radarTailSegs(s, fetched, m.filter) {
				rightPlain, rightStyled = append(rightPlain, seg.plain), append(rightStyled, seg.styled)
			}
		}
		rw := 0
		for i, p := range rightPlain {
			if i > 0 {
				rw += 2
			}
			rw += lipgloss.Width(p)
		}

		// The title fills whatever this row leaves left of its own detail, so an
		// id-less or PR-less row's title runs wider than a laden one's.
		budget := cols.wTitle
		if m.width > 0 {
			budget = m.width - cols.titleAt
			if rw > 0 {
				budget -= rw + 2
			}
			budget = max(8, budget)
		}
		title := radarTruncateTitle(radarRowTitle(s), budget)

		if selected {
			// One style over the whole line: inner color resets would chew
			// through a wrapping reverse, so the selected row goes plain — the
			// reverse-video already marks it, no match bolding needed.
			var b strings.Builder
			fmt.Fprintf(&b, "▸ %s%-*s  %s  %s", m.kindCell(s, cols), cols.wAge, age(m.touchedAt(s)), glyph, title)
			// Only the cursor row says what its agent is on. Every other row is
			// pure identity, which is the question a switcher's list answers;
			// this is the one row you've already picked out and are deciding
			// about, and it's the only one with attention to spend. The title is
			// shown verbatim — radar makes no judgment about what an agent chose
			// to call its session, it just doesn't let that name stand in for
			// the rig's own.
			if room := budget - lipgloss.Width(title) - 3; s.activity != "" && room >= radarMinActivity {
				b.WriteString(" · " + radarTruncate(s.activity, room))
			}
			if rw > 0 {
				b.WriteString("  " + strings.Join(rightPlain, "  "))
			}
			return radarCursorStyle.Render(strings.TrimRight(b.String(), " "))
		}

		// Bold the title runes the query matched; the title may be front- or
		// middle-collapsed, so match against the string as displayed.
		// A row painted from an old remote board is faint until its host answers.
		titleCell := title
		switch {
		case s.stale:
			titleCell = highlightRunesBase(title, fuzzyPositions(m.filter, title), &radarFaintStyle)
		case m.filter != "":
			titleCell = highlightRunes(title, fuzzyPositions(m.filter, title))
		}
		var b strings.Builder
		b.WriteString("  ")
		b.WriteString(radarFaintStyle.Render(m.kindCell(s, cols)))
		b.WriteString(padRight(age(m.touchedAt(s)), cols.wAge) + "  ")
		b.WriteString(gstyle.Render(glyph) + "  ")
		b.WriteString(titleCell)
		if rw > 0 {
			b.WriteString("  " + strings.Join(rightStyled, "  "))
		}
		return strings.TrimRight(b.String(), " ")
	}

	// renderChild draws a dangled agent line: an indented tree branch, a working
	// dot for an agent that's produced output lately, the window label when a
	// parent has more than one, and the current task (a faint dash when it hasn't
	// named one). Idle children stay faint — ambient context — while a working one
	// gets a green dot and full-strength text so the eye lands on what's live. The
	// selected row goes reverse-video.
	renderChild := func(selected bool, s rigStatus, last bool) string {
		branch := "├"
		if last {
			branch = "└"
		}
		working := s.Agent == "working"
		// A working agent flags with ●; idle leaves the slot blank so the board
		// stays calm and only live work draws the eye. Both are two cells wide so
		// the labels line up either way.
		dot := "  "
		if working {
			dot = "● "
		}
		// Put the branch glyph directly under the title's first char (cols.titleAt
		// is where titles start), so the child text steps in one notch and reads as
		// nested. A session's empty id column would otherwise strand it far left.
		prefix := strings.Repeat(" ", cols.titleAt) + branch + " " + dot
		if s.childKey != "" {
			prefix += s.childKey + "  "
		}
		label := s.Title
		if label == "" {
			label = "—"
		}
		avail := int(^uint(0) >> 1)
		if m.width > 0 {
			avail = max(4, m.width-lipgloss.Width(prefix)-2)
		}
		label = radarTruncate(label, avail)
		if selected {
			return radarCursorStyle.Render(prefix + label)
		}
		// The branch and any label stay faint; the dot is green and, when working,
		// the task text renders at full strength to stand out from idle siblings.
		out := strings.Repeat(" ", cols.titleAt) + radarFaintStyle.Render(branch+" ")
		if working {
			out += radarGoodStyle.Render("● ")
		} else {
			out += "  "
		}
		if s.childKey != "" {
			out += radarFaintStyle.Render(s.childKey + "  ")
		}
		// Bold the runes the query matched — this is the row the search text you
		// typed actually lives on (folded into the parent's haystack so the parent
		// surfaces; lit up here where you read it). Positions are taken against the
		// already-truncated label so the indices line up.
		var hits map[int]bool
		if m.filter != "" {
			hits = fuzzyPositions(m.filter, label)
		}
		if working {
			out += highlightRunes(label, hits)
		} else {
			out += highlightRunesBase(label, hits, &radarFaintStyle)
		}
		return out
	}

	// Render every screen line — headers, blanks, parent rows, dangled children —
	// into one slice, remembering which line the cursor sits on. Windowing then
	// trims the slice to the popup rather than letting the terminal scroll the top
	// away. boardLines is the same layout the mouse handler hit-tests, so a click
	// lands on exactly the row drawn under it.
	lines := m.boardLines()
	body := make([]string, 0, len(lines))
	cursorLine := 0
	for _, ln := range lines {
		switch {
		case ln.blank:
			body = append(body, "")
		case ln.item.header != "":
			body = append(body, radarHeaderStyle.Render(ln.item.header))
		default:
			selected := ln.cursor == m.cursor
			if selected {
				cursorLine = len(body)
			}
			if ln.item.child {
				body = append(body, renderChild(selected, ln.item.row, ln.item.last))
			} else {
				body = append(body, renderRow(selected, ln.item.row))
			}
		}
	}

	// Window the body to the popup, scrolled to keep the cursor in view. An arrow
	// in the footer says when rows sit above or below the fold.
	if _, budget := m.viewportChrome(); budget >= 0 {
		start, end := windowBody(len(body), cursorLine, budget)
		if start > 0 || end < len(body) {
			hint := ""
			if start > 0 {
				hint += "↑"
			}
			if end < len(body) {
				hint += "↓"
			}
			footer += radarFaintStyle.Render("  " + hint + " more")
		}
		body = body[start:end]
	}

	out := prompt + strings.Join(body, "\n") + "\n\n" + footer
	out += m.radarErrorLines()
	return out
}

func (m radarModel) radarErrorLines() string {
	var lines []string
	if m.actionErr != nil {
		lines = append(lines, radarErrStyle.Render(m.actionErr.Error()))
	}
	if m.scanErr != nil {
		lines = append(lines, radarErrStyle.Render("scan: "+m.scanErr.Error()))
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n" + strings.Join(lines, "\n")
}

// inboxLine is the radar's whole notification surface: one line naming the
// loudest entry, with a count when there's more behind it. A single source
// nagging every hour is the case worth reading at a glance; anything richer is
// what `rig notify list` is for.
func (m radarModel) inboxLine() string {
	if len(m.inbox) == 0 {
		return ""
	}
	top := m.inbox[0] // activeNotifications sorts loudest-then-newest first
	line := fmt.Sprintf("%s %s: %s", notifyLevelMark(top.Level), top.Source, top.Title)
	if rest := len(m.inbox) - 1; rest > 0 {
		line += fmt.Sprintf("  +%d", rest)
	}
	style := radarWarnStyle
	switch top.Level {
	case "error":
		style = radarErrStyle
	case "info":
		style = radarFaintStyle
	}
	return style.Render(" "+line) + "\n\n"
}

// surfaceLine says which surfaces elsewhere couldn't be reached. Without it a
// devbox that has dropped off the tailnet draws exactly like a devbox with
// nothing running, which is the tracker-outage mistake in another costume.
func (m radarModel) surfaceLine() string {
	if len(m.remote.down) == 0 {
		return ""
	}
	return radarWarnStyle.Render(" ⚠ unreachable: "+strings.Join(m.remote.down, ", ")) + "\n\n"
}

// leavingLine is the banner for ctrl+x: first the menu of ways to leave the
// hosting rig, then the armed verb, after which the board is choosing where to
// go rather than what to do. It rides above the prompt as furniture, so
// viewportChrome counts it too.
func (m radarModel) leavingLine() string {
	if m.currentRow == nil || (!m.leaveMenu && m.leave == "") {
		return ""
	}
	label := m.currentRow.ID
	if label == "" {
		label = m.currentRow.Title
	}
	var line string
	switch {
	case m.leaveMenu:
		line = "leave " + label + " · p park · d down · esc cancel"
	case m.leaveChecking:
		line = "checking whether " + label + " can come down…"
	case m.leave == leaveDown:
		line = "tearing down " + label + " · pick where to go · esc cancels"
	default:
		line = "parking " + label + " · pick where to go · esc cancels"
	}
	return radarWarnStyle.Render(" "+line) + "\n\n"
}

// viewportChrome reports the furniture the View spends around the body:
// promptRows is how many lines precede it (the prompt and its blank in the
// typing modes), and budget is how many body lines fit the popup, or -1 when the
// height isn't known yet (no windowing). The mouse handler subtracts the same so
// a click lines up with the row drawn under it.
func (m radarModel) viewportChrome() (promptRows, budget int) {
	if m.filter != "" {
		promptRows = 2 // prompt line + blank
	}
	// The inbox banner rides above the prompt and pushes the whole board down
	// with it, so it's prompt furniture too. Counting the newlines it actually
	// rendered beats re-deriving the condition here, which is how this drifted
	// in the first place: a notification silently sent every click two rows low.
	promptRows += strings.Count(m.inboxLine(), "\n")
	promptRows += strings.Count(m.surfaceLine(), "\n")
	promptRows += strings.Count(m.leavingLine(), "\n")
	if m.height <= 0 {
		return promptRows, -1
	}
	chrome := 3 + promptRows // blank line + footer + a row of slack, past the prompt
	if m.scanErr != nil {
		chrome++
	}
	if m.actionErr != nil {
		chrome++
	}
	return promptRows, max(1, m.height-chrome)
}

// rowAtY maps a mouse Y (a popup screen row) to the selectable cursor index
// drawn there, reproducing the View's prompt offset and windowing. The bool is
// false when the click landed on a header, a blank, or empty space.
func (m radarModel) rowAtY(y int) (int, bool) {
	lines := m.boardLines()
	if len(lines) == 0 {
		return 0, false
	}
	cursorLine := 0
	for i, ln := range lines {
		if ln.cursor == m.cursor {
			cursorLine = i
			break
		}
	}
	promptRows, budget := m.viewportChrome()
	start, end := 0, len(lines)
	if budget >= 0 {
		start, end = windowBody(len(lines), cursorLine, budget)
	}
	vy := y - promptRows
	if vy < 0 || vy >= end-start {
		return 0, false
	}
	idx := start + vy
	if lines[idx].cursor < 0 {
		return 0, false
	}
	return lines[idx].cursor, true
}

// windowBody returns the [start, end) slice of a body of n display lines that
// fits budget rows while keeping cursorLine visible: the list holds at the top
// until the cursor would fall off the bottom, then scrolls just enough to keep
// it on screen. A zero or oversized budget shows everything.
func windowBody(n, cursorLine, budget int) (int, int) {
	if budget <= 0 || n <= budget {
		return 0, n
	}
	start := 0
	if cursorLine >= budget {
		start = cursorLine - budget + 1
	}
	if start > n-budget {
		start = n - budget
	}
	if start < 0 {
		start = 0
	}
	return start, start + budget
}

// highlightRunes bolds the runes of s at the given indices, leaving the rest
// verbatim, so a fuzzy match lights up exactly where it landed. Consecutive hits
// render as one styled run. No hits returns s untouched.
func highlightRunes(s string, hits map[int]bool) string {
	return highlightRunesBase(s, hits, nil)
}

// highlightRunesBase is highlightRunes with a base style for the un-matched
// runs, so a faint child line can still bold its matched runes without the match
// style's reset bleeding the faint away for the rest of the string: each run,
// matched or not, is wrapped on its own. base nil renders un-matched runs
// verbatim (the plain highlightRunes behavior).
func highlightRunesBase(s string, hits map[int]bool, base *lipgloss.Style) string {
	render := func(seg string) string {
		if base == nil {
			return seg
		}
		return base.Render(seg)
	}
	if len(hits) == 0 {
		return render(s)
	}
	runes := []rune(s)
	var b strings.Builder
	for i := 0; i < len(runes); {
		hit := hits[i]
		j := i
		for j < len(runes) && hits[j] == hit {
			j++
		}
		seg := string(runes[i:j])
		if hit {
			b.WriteString(radarMatchStyle.Render(seg))
		} else {
			b.WriteString(render(seg))
		}
		i = j
	}
	return b.String()
}

// padRight pads s to w display cells with trailing spaces, counting display
// width so any ANSI styling in s doesn't throw the padding off. It stands in for
// fmt's %-*s wherever a cell may carry match highlighting.
func padRight(s string, w int) string {
	if gap := w - lipgloss.Width(s); gap > 0 {
		return s + strings.Repeat(" ", gap)
	}
	return s
}

// padLeft is padRight's mirror, for cells that read best flush against the
// right edge — the sweep board's meta tail, where lining the ages up is the
// whole point of the column.
func padLeft(s string, w int) string {
	if gap := w - lipgloss.Width(s); gap > 0 {
		return strings.Repeat(" ", gap) + s
	}
	return s
}

// radarTruncateTitle clips a title to w cells. A path-shaped title (a bare
// session or a repo rig, whose title is its working dir) collapses its leading
// segments so the tail — the last segments, where the repo name lives — survives
// rather than being clipped off the right edge; any other title clips from the
// right the plain way so it still reads left-to-right.
func radarTruncateTitle(s string, w int) string {
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~/") {
		return collapsePath(s, w)
	}
	return radarTruncate(s, w)
}

// collapsePath shortens a path to w display cells by dropping leading segments,
// marking the elision with a leading "…/" and keeping as many trailing segments
// as fit (never fewer than the last one). "~/src/github.com/phinze/rig" at width
// 14 becomes "…/phinze/rig". A path that already fits comes back untouched.
func collapsePath(p string, w int) string {
	if lipgloss.Width(p) <= w {
		return p
	}
	segs := strings.Split(p, "/")
	// Drop leading segments one at a time; the first candidate that fits keeps
	// the most trailing context. Start at 1 since the whole path already overflows.
	for start := 1; start < len(segs); start++ {
		if cand := "…/" + strings.Join(segs[start:], "/"); lipgloss.Width(cand) <= w {
			return cand
		}
	}
	// Even the last segment with its marker overflows; clip it from the right.
	return radarTruncate("…/"+segs[len(segs)-1], w)
}

// radarTruncate clips s to width cells (rune-counted — close enough for issue
// titles) with an ellipsis.
func radarTruncate(s string, w int) string {
	r := []rune(s)
	if len(r) <= w {
		return s
	}
	if w <= 1 {
		return "…"
	}
	return string(r[:w-1]) + "…"
}

// clampToEnvSize honours COLUMNS and LINES as an upper bound on the size the
// terminal reports. A popup host whose terminal is allocated larger than the
// box it draws sets them to the visible size, so the board lays out inside
// what can be seen; anywhere else they're unset or agree with the terminal.
func clampToEnvSize(width, height int) (int, int) {
	if n, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && n > 0 && n < width {
		width = n
	}
	if n, err := strconv.Atoi(os.Getenv("LINES")); err == nil && n > 0 && n < height {
		height = n
	}
	return width, height
}

// radarPaintEnv is how a popup host asks the radar to paint every cell with
// an explicit background. A multiplexer that composites its popups over the
// window beneath draws a cell with the default background as transparent, so
// a board rendered the ordinary way floats over whatever it opened on top of.
// The backend that opens such a popup sets this to the colour its popup
// should read as; everywhere else it's unset and the terminal's own
// background shows through as usual.
const radarPaintEnv = "RIG_RADAR_BG"

var radarPaint string

// paintBackground fills a rendered frame so that every cell of a width×height
// terminal carries the given "#rrggbb" background: each line is prefixed with
// the colour, re-asserts it after any reset the row's own styling emitted,
// and is padded to the full width; missing lines are added to the full
// height. An empty colour returns the frame untouched.
func paintBackground(frame string, width, height int, color string) string {
	if color == "" || width <= 0 {
		return frame
	}
	bg, ok := sgrBackground(color)
	if !ok {
		return frame
	}
	const reset = "\x1b[0m"
	lines := strings.Split(frame, "\n")
	for len(lines) < height {
		lines = append(lines, "")
	}
	var b strings.Builder
	for i, line := range lines {
		line = strings.ReplaceAll(line, reset, reset+bg)
		line = strings.ReplaceAll(line, "\x1b[49m", bg)
		b.WriteString(bg)
		b.WriteString(line)
		if pad := width - lipgloss.Width(line); pad > 0 {
			b.WriteString(strings.Repeat(" ", pad))
		}
		b.WriteString(reset)
		if i < len(lines)-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// sgrBackground turns "#rrggbb" into the truecolor SGR that sets it.
func sgrBackground(color string) (string, bool) {
	hex := strings.TrimPrefix(color, "#")
	if len(hex) != 6 {
		return "", false
	}
	var r, g, bl int
	if _, err := fmt.Sscanf(hex, "%02x%02x%02x", &r, &g, &bl); err != nil {
		return "", false
	}
	return fmt.Sprintf("\x1b[48;2;%d;%d;%dm", r, g, bl), true
}
