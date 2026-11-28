package main

import (
	"fmt"
	"io"
)

// command is one typeable rig command. This table is the single source for
// resolution (commandNames), the `rig help` index, and per-command help, so a
// command can't exist without help and help can't name a command that doesn't.
//
// Help text is written for an agent reading it cold: what the command does, its
// exact arguments, and the facts needed to call it correctly. Rationale lives in
// CLAUDE.md and DESIGN.md, not here.
type command struct {
	name    string
	group   string
	usage   []string // synopsis lines, without the leading "rig "
	summary string   // one line for the index
	details string   // optional; printed after usage
	// forwards marks a command whose arguments after the first belong to
	// another program, so only the first is checked for -h/--help.
	forwards bool
}

// commandGroups orders the index.
var commandGroups = []string{"start", "work", "navigate", "finish", "plumbing"}

var commands = []command{
	{
		name:    "up",
		group:   "start",
		usage:   []string{"up [ID|QUERY|PR-URL] [--source linear|github|tasks] [--repo OWNER/REPO] [--agent AGENT] [--context TEXT] [--on PLACE]"},
		summary: "go to a task's rig, creating it if new",
		details: `Argument: a task id (MIR-75, owner/repo#9, a GitHub issue URL, PERS-3), search
terms, or a URL of your own PR. No argument opens an fzf picker (needs a TTY).
Idempotent: an existing rig is switched to, not rebuilt.

  --source   tracker for an id or the picker's start: linear, github (your own
             repos), tasks (Vikunja). Default: routed by id shape, else linear.
  --repo     skip the repo picker. A GitHub issue already names its repo.
  --agent    see "rig help new".
  --context  text written to the new rig's KICKOFF.md. Piped stdin does the
             same when --context is absent; with it, stdin is never read.
             Ignored with a warning if the rig exists; use dispatch.

  --on PLACE  build it on another host (a rig+http surface) and enter it from
              here. That host has no terminal, so give what a prompt would
              have asked for: an exact id, --repo, a kickoff.`,
	},
	{
		name:    "new",
		group:   "start",
		usage:   []string{"new [KICKOFF] [--repo OWNER/REPO]... [--agent AGENT] [--on PLACE]"},
		summary: "start a rig for work with no ticket",
		details: `Prompts for the kickoff, then optional pasted context, then the repo. Piped
stdin supplies the context without prompting. The rig starts at trunk with no
branch.

  --agent  claude|cld, codex|cdx, antigravity|agy, pi. Default: $RIG_AGENT, then
           "rig config agent", then claude.

  --on PLACE  build it on another host (a rig+http surface) and enter it from
              here. That host has no terminal, so give what a prompt would
              have asked for: an exact id, --repo, a kickoff.`,
	},
	{
		name:    "review",
		group:   "start",
		usage:   []string{"review [PR-URL...] [--agent AGENT] [--on PLACE]", "review --refresh PR-URL"},
		summary: "start or enter a review rig for someone else's PR",
		details: `No argument: fzf picker over PRs awaiting your review plus existing review
rigs. A URL for your own PR routes to "rig up".

A PR in a stack is reviewed with its stack: rig follows GitHub's base
branches down to trunk and up to the top, names the rig for the top PR,
checks out the top head, and pins each lower head at a bookmark of its own.
Several URLs, bottom first, name a stack outright. Any PR of the stack finds
the rig again, and --refresh advances the whole stack.

  --refresh  advance an existing review rig to the PR's current head.

  --on PLACE  build it on another host (a rig+http surface) and enter it from
              here. That host has no terminal, so give what a prompt would
              have asked for: an exact id, --repo, a kickoff.`,
	},
	{
		name:    "project",
		group:   "start",
		usage:   []string{"project [QUERY|URL|UUID] [--agent AGENT] [--on PLACE]", "project status [--format=json|table]"},
		summary: "enter a Linear project overview rig (no repos)",
		details: `status: the current project's issues joined to rig, agent, PR, review, and CI
state, from this host and every rig+http surface (a rig here wins an issue
both have). Run from inside a project rig.

  --on PLACE  build it on another host (a rig+http surface) and enter it from
              here. That host has no terminal, so give what a prompt would
              have asked for: an exact id, --repo, a kickoff.`,
	},
	{
		name:    "cos",
		group:   "start",
		usage:   []string{"cos [--agent AGENT] [--on PLACE]"},
		summary: "enter today's chief-of-staff rig (no repos)",
		details: `One per workday, named cos-YYYY-MM-DD; run again the same day to re-enter
it, here or on whichever host it's already up. Any rig on any host can message
it with "rig send cos MESSAGE...", which reaches the newest one; two on one
day on different hosts is refused by name.`,
	},
	{
		name:    "adopt",
		group:   "start",
		usage:   []string{"adopt ISSUE"},
		summary: "attach a Linear issue to the current rig",
		details: `For a "rig new" rig that now has a ticket. Sets the tracker and title; id,
paths, session, and branches are unchanged. Enables relay, project status,
and dispatch by issue id. Refuses a rig that already tracks an issue.`,
	},
	{
		name:    "add",
		group:   "work",
		usage:   []string{"add OWNER/REPO"},
		summary: "add another repo to the current rig",
		details: `Clones if needed and creates a jj workspace at trunk() plus a Recto window.`,
	},
	{
		name:    "recto",
		group:   "work",
		usage:   []string{"recto [--pane] REPO [RECTO-ARGS...]"},
		summary: "show a repo's Recto beside the agent",
		details: `Extra arguments go to Recto, e.g. "rig recto cloud focus src/app.go:42".
While rig config recto is web, Paul reads Recto in the web window: the
arguments still run, but no terminal Recto opens or moves unless --pane
asks for one. Review rigs then open without one too.`,
		forwards: true,
	},
	{
		name:    "track",
		group:   "work",
		usage:   []string{"track [BRANCH]"},
		summary: "record an extra PR branch for the current repo",
		details: `Default: the current work's branch. down and sweep then check that branch's
PR alongside the rig's primary one.`,
	},
	{
		name:    "pr",
		group:   "work",
		usage:   []string{"pr"},
		summary: "open one of the current rig's PRs in the browser",
		details: `Picks with fzf when several match.`,
	},
	{
		name:    "dispatch",
		group:   "work",
		usage:   []string{"dispatch RIG-OR-ISSUE[@PLACE] [--] PROMPT..."},
		summary: "wake a stopped or parked rig and give its agent a prompt",
		details: `Runs in the background; does not switch to the rig. Refuses a rig whose agent
is already running. Use -- before a prompt that starts with a dash. A rig on
another host is dispatched by that host (see "rig help send" for @PLACE).`,
	},
	{
		name:    "relay",
		group:   "work",
		usage:   []string{"relay MESSAGE..."},
		summary: "message the project rig for this Linear issue rig's project",
		details: `Resolves the current rig's Linear issue to its project's overview rig and
delivers like send: at that agent's next turn boundary, attributed to this rig,
and failing loudly when it isn't reachable. Nothing is posted to Linear. The
current rig must track a Linear issue that belongs to a project. The project
rig may live on another host.`,
	},
	{
		name:    "send",
		group:   "work",
		usage:   []string{"send RIG[@PLACE] MESSAGE..."},
		summary: "message another rig's agent, delivered at its next turn boundary",
		details: `RIG is an id, slug, or tracker id; "cos" means today's chief-of-staff rig.
Claude, codex, and pi rigs. Reachability is checked first and failure is loud:
no live session, no agent process, no claude inbox socket, no codex
app-server daemon, or no rig-peer presence (pi sessions load the rig-peer
extension at startup; an older session reports itself and asks for a
restart) each say so by name. The codex daemon probe matters most: queue
accepts a message with the daemon down and delivers nothing. A pi session
mid-turn answers busy and nothing is queued anywhere — retry when it
settles.
Every attempt is logged to the receiver's .rig/messages.jsonl (and yours,
when you send from a rig). Unlike dispatch, send never wakes a rig.

Rigs on other hosts: RIG is looked up here first, then on every rig+http
surface, so a bare id reaches a rig elsewhere when nothing here has it.
RIG@PLACE names the host outright, and is how to reach past a local rig with
the same id. The far host runs the delivery and its failures come back here.
The receiver sees you as rig:ID@PLACE, the place stamped by the tailnet, and
its "rig reply" routes back.`,
	},
	{
		name:    "reply",
		group:   "work",
		usage:   []string{"reply MESSAGE..."},
		summary: "answer the latest message delivered to this rig",
		details: `Run inside a rig. Replies are sends with a correlation id; the verb exists
so an agent's cheap path is also the right one. A message from another host
is answered there.`,
	},
	{
		name:    "ack",
		group:   "work",
		usage:   []string{"ack ID start|done"},
		summary: "mark where a comment from the web window stands",
		details: `Run inside the rig the comment came to. Comments arrive as one message
with an id per comment; start says you've taken it up, done that it's
handled, and the person sees that beside the comment. Acks carry no text:
what they should read goes in the rig's briefing (recto brief --group
"$RIG_BASEDIR"), gathered in one place rather than scattered across replies.`,
	},
	{
		name:    "answer",
		group:   "work",
		usage:   []string{"answer [RIG] ASK ANSWER [--mark MARK]"},
		summary: "record Paul's answer to an ask he gave outside the web window",
		details: `An ask is a fenced "ask ID" block on a rig's Recto pages, and its answer
is recorded in the rig's comment log beside answers from the window, so
every surface shows it decided. The first answer settles an ask. The same
answer again, from anywhere, is refused with what settled it. A different
answer is Paul changing his mind: it replaces the standing one, and the
agent is told to stop acting on the old one.

Inside the rig that asked, with no RIG: Paul answered in this rig's pane.
Record it before acting on it, in his words as one argument
(rig answer push "go, but skip the docs commit"). It's settled and marked
handled at once. If it changes an earlier answer, the old one is printed:
stop acting on it, and tell him if you already had.

With RIG: you're relaying Paul's answer to another rig, as the chief of
staff does when he answers through it. Pass his words, quoted, never your
own recommendation, and pass --mark with the mark of the version he saw
(rig ls --format=json shows each open gate's mark), so a question reworded
since then isn't answered with words meant for the old one. RIG may be on
another host, which records it there.

ANSWER that names one of the ask's choices is recorded as that choice.
Fails when the ask isn't on the rig's pages, when the id names asks on more
than one page (pass --mark), or when Recto can't list them.`,
	},
	{
		name:    "gates",
		group:   "work",
		usage:   []string{"gates [--hint] [--rex] [--withdraw ASK]"},
		summary: "list this rig's asks still waiting on Paul",
		details: `Run inside a rig. Prints each open ask and to-do on the rig's Recto
pages, one per line: the ones no answer in the comment log has settled.
Then any ask that left the pages without an answer, which shows as dropped
until the rig says it withdrew it. rig ls carries the same per rig as
gates, open_gates and dropped_gates.

--withdraw ASK records that you're dropping an unanswered ask on purpose.
Run it before deleting the ask from your pages (or after, to clear one
already shown as dropped). An ask that just disappears looks the same as a
pane answer nobody recorded.

--hint prints one line meant for the agent, and nothing when no ask is open.
It's for a UserPromptSubmit hook, so the agent remembers to record an answer
Paul types in the pane (rig answer).

--rex shows the open asks in Rex as blocked records under gate/ on the
agent's terminal, so they appear in the session picker and tab headers, and
clears the ones that are gone. A rig on tmux is left alone. rig answer and
the window's answers refresh them; keeping them current as asks are written
takes a Stop hook running this, which rigs don't get by default.`,
	},
	{
		name:    "baseline",
		group:   "work",
		usage:   []string{"baseline [REPO...] [--at REV]"},
		summary: "start the rig's diffs again from here",
		details: `Run inside a rig. Each repo's diff in the web window starts where the
rig first began, so a rig resumed with new scope shows everything that has
landed since. This moves that start to where each repo forks off trunk now,
or to REV, which must be on trunk. No REPO means every repo. The window
shows work this rig lands afterwards, as it does from a fresh start, and
names the start in each repo's header. Prints the old start, so moving
back is baseline REPO --at OLD.`,
	},
	{
		name:    "messages",
		group:   "work",
		usage:   []string{"messages [RIG[@PLACE]] [--format=json|table]"},
		summary: "read a rig's message thread",
		details: `Default rig: the one you're in. ✗ rows are failed deliveries, with the
reason on the following line.`,
	},
	{
		name:    "switch",
		group:   "navigate",
		usage:   []string{"switch [QUERY]"},
		summary: "jump to a rig's session (alias: cd)",
		details: `Most recently used first; fzf when ambiguous. Lists rigs on rig+http
surfaces too, as ID@PLACE, entered through that host.`,
	},
	{
		name:    "radar",
		group:   "navigate",
		usage:   []string{"radar [--popup]"},
		summary: "interactive board of every rig and session",
		details: `--popup opens it over the current session.

Keys: type to filter, enter switch/wake/resurrect, ctrl-n new rig, ctrl-p toggle
parked, ctrl-x park or tear down the current rig, ctrl-t show torn-down rigs,
ctrl-r refresh PRs, ctrl-u clear filter, esc/ctrl-c quit.`,
	},
	{
		name:    "ls",
		group:   "navigate",
		usage:   []string{"ls [--format=json|table] [--full] [--refresh]"},
		summary: "list rigs in flight, or the whole board as JSON",
		details: `The default table is the human call-sheet. --format=json emits the same
board as a document for agents and sweeps.

  --full      add PR/CI state and each rig's disposition (one gh call per
              repo, answered from the radar's PR cache when possible).
  --refresh   ignore the PR cache; only meaningful with --full. Full-tier
              answers younger than 60s normally come from the cache the
              radar keeps warm.

The cheap tier (no --full) is local and instant: no gh calls, so repo PR
fields read null and WIP is conservative (no PR heads to subtract). The tier
for a board read that polls.

Every rig+http surface answers the same command and its rigs join the board
with location set to the place (ID@PLACE in the table). The JSON's hosts field
says which hosts answered, so a missing rig reads as "couldn't look".`,
	},
	{
		name:    "wake",
		group:   "navigate",
		usage:   []string{"wake [QUERY|PR-URL]"},
		summary: "enter a rig, unparking it if parked",
		details: `Covers rigs on rig+http surfaces too (ID@PLACE): their host wakes them and
this side enters.`,
	},
	{
		name:    "resume",
		group:   "navigate",
		usage:   []string{"resume [QUERY]", "resume --all [--dry-run]"},
		summary: "rebuild a live rig's agent and Recto panes",
		details: `Default: the rig containing cwd. Does not change parked state. A rig on
another host (ID@PLACE) is repaired there and entered from here.

--all repairs every rig on this host that should have an agent and doesn't
(the state a Rex server restart or a reboot leaves): not parked, and either
its session is gone or its agent pane is a bare shell. It attaches to
nothing, so it runs without a tty. It prints one line per rig, waits for
each agent to appear, and exits nonzero if any did not. --dry-run lists
the rigs it would repair and stops.`,
	},
	{
		name:    "backend",
		group:   "work",
		usage:   []string{"backend tmux|rex [NAME]"},
		summary: "move a rig to another multiplexer, resuming its agent",
		details: `Default: the rig you're in. NAME is a rig's exact id or directory name, here
or on another host (NAME@PLACE). Kills the rig's session and builds a new one
on the named backend that resumes the same agent conversation; a parked rig
just opens there when woken. Inside the rig's own session it needs a terminal,
like park; from anywhere else, an agent included, it just runs. Enters the
moved rig only when run by a person at a terminal outside it.`,
	},
	{
		name:    "park",
		group:   "finish",
		usage:   []string{"park [NAME]"},
		summary: "mark a rig awaiting review and close its session",
		details: `Default: the rig you're in. NAME is a rig's exact id or directory name, here
or, when nothing here has it or with NAME@PLACE, on another host. Keeps the
directory. Inside the rig's session, opens radar to pick where to go next
first. Undo with wake.`,
	},
	{
		name:    "waiting",
		group:   "finish",
		usage:   []string{"waiting"},
		summary: "review status of parked rigs, most actionable first",
		details: `Each rig+http surface's answer follows this host's, under its place.`,
	},
	{
		name:    "sweep",
		group:   "finish",
		usage:   []string{"sweep [-n|--dry-run] [--format=json] [--merge-method merge|squash|rebase]"},
		summary: "propose and run each rig's next step (merge, park, wake, tear down)",
		details: `Shows a checkable board, then runs the checked actions; stops at the first
failure. Merges start unchecked. Without a TTY, prints the plan and exits.

  -n              plan only.
  --format=json   print the plan as JSON; never interactive, never acts.
  --merge-method  default merge.

Rigs on rig+http surfaces are planned by their own host and shown as
ID@PLACE; their checked actions run there, under that host's gates.`,
	},
	{
		name:    "down",
		group:   "finish",
		usage:   []string{"down [NAME] [-f|--force]"},
		summary: "tear down the current rig, or the one named",
		details: `NAME is a rig's exact id or directory name; without it, the rig you're in.
A NAME nothing here has, or NAME@PLACE, is torn down on that host. Refuses
with uncommitted work or an unmerged PR unless --force. Recoverable for a week
with resurrect.`,
	},
	{
		name:    "history",
		group:   "finish",
		usage:   []string{"history [--format=json|table]"},
		summary: "list recently torn-down rigs that can be resurrected",
		details: `Each rig+http surface's history follows, under its place (merged into the
JSON with location set).`,
	},
	{
		name:    "resurrect",
		group:   "finish",
		usage:   []string{"resurrect RIG-ID[@PLACE]"},
		summary: "rebuild a torn-down rig and resume its agent",
		details: `Workspaces return at their recorded branches; uncommitted work does not. A
rig resurrects on the host it died on: an id nothing here has is looked for
in every rig+http surface's history.`,
	},
	{
		name:  "notify",
		group: "plumbing",
		usage: []string{
			"notify post --source S --key K --title T [--body B] [--level info|warn|error] [--rig ID]",
			"notify list [--format=json|table]",
			"notify dismiss SOURCE/KEY... | --all",
		},
		summary: "post to the inbox shown in ls, sweep, and radar",
		details: `Posting an existing source/key updates that entry and counts repeats.
--rig attaches the entry to that rig's row.`,
	},
	{
		name:    "env",
		group:   "plumbing",
		usage:   []string{"env"},
		summary: "print shell exports for the current dir (used by direnv)",
		details: `Prints nothing outside a rig.`,
	},
	{
		name:    "info",
		group:   "plumbing",
		usage:   []string{"info --format=json"},
		summary: "print the current rig and repo as JSON",
		details: `The supported interface for external tools; don't parse .rig/manifest.toml.`,
	},
	{
		name:    "config",
		group:   "plumbing",
		usage:   []string{"config [SETTING [VALUE]]", "config SETTING --unset"},
		summary: "read or write settings in ~/.config/rig/config.toml",
		details: `No argument lists every setting, its value, and where it came from.

  agent    default agent for new rigs: claude, codex, antigravity, pi.
  backend  multiplexer for new rigs: tmux, rex.
  recto    where agents show Recto: terminal (panes), web (the web window).`,
	},
	{
		name:    "reap",
		group:   "plumbing",
		usage:   []string{"reap [-n|--dry-run]"},
		summary: "retry stranded teardowns and stop orphaned scopes",
		details: `Never decides which rigs to tear down; that's sweep.`,
	},
	{
		name:    "serve",
		group:   "plumbing",
		usage:   []string{"serve --allow WHO [--allow WHO...] [--listen ADDR] [--front SOCKET] [--icon GLYPH] [--alt]"},
		summary: "answer and run rig verbs for other hosts over the tailnet",
		details: `Serves this host's rigs, sessions, and agent panes at GET /v1/board, for a
radar elsewhere with a rig+http surface pointing here, and runs rig verbs for
those hosts at POST /v1/exec: send, messages, ls, waiting, history, sweep,
dispatch, wake, resume, park, down, resurrect, up, new, review, project, cos,
and notify list. Nothing else is accepted.

It also serves a web window that follows your focus. Open / in a browser
(pinned as a Safari web app, say) and it shows the rig your Rex app is
looking at, re-rendered live as its tour and diff change. GET /v1/focus
streams which rig that is, read from this host's Rex events, and
/v1/surface/RIG/ shows that rig's repos as a running ` + "`recto serve`" + ` renders them.
Serve starts recto serve itself, on a socket under $XDG_RUNTIME_DIR/rig.
Each repo is passed with the commit its workspace started from, so once a
rig's work lands on trunk the page shows it from there rather than going
blank. Sessions on other hosts aren't seen, so the window keeps the last rig
here.

Select anything on a page to comment on it. Comments wait in the window's
tray until sent, then go to the rig's agent as one message, logged in the
rig's .rig/comments.jsonl; the agent marks each with ` + "`rig ack`" + `. The
comment routes under /v1/comments/RIG take JSON from the window's own origin
only, so another site open in the same browser can't post as you.

A chief of staff's page also gathers the asks from every other rig's
briefing here, each under a link to its rig; an answer goes straight to the
rig that asked. A link to a rig on any page (rig:SLUG) puts that rig's
session on screen, through POST /v1/show/RIG, and the window follows it.

WHO is a tailnet login (you@github), a node's short name, or tag:NAME; each
request's peer is checked with tailscale whois. A tagged node never matches
by login. --listen defaults to this host's tailnet IPv4 on port 7744.
--front also answers the window on a unix socket, for tailscale serve to put
behind an https name (tailscale serve --https=443 unix:SOCKET). The socket is
the owner's alone; each request there is checked as the caller tailscale
serve names in X-Forwarded-For, and a request without one is refused. --icon is
the glyph other radars draw in front of this host's rows instead of its name.
--alt runs a second serve beside the live one, usually a dev build on another
--listen port: it keeps its own sockets, and while it's up each web window
offers a one-tap hop to the other. Open it through the live window, at its
/alt/, which it prints on start; its own port is for checks on this host.`,
	},
}

func findCommand(name string) (command, bool) {
	for _, c := range commands {
		if c.name == name {
			return c, true
		}
	}
	return command{}, false
}

// wantsHelp reports whether args ask for help instead of running the command.
// Only -h and --help count, and a bare -- ends the scan, so a literal "--help"
// can still reach a command as data.
func wantsHelp(c command, args []string) bool {
	if c.forwards && len(args) > 1 {
		args = args[:1]
	}
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}

// runHelp is `rig help [COMMAND]`. The command may be any spelling
// resolveCommand accepts.
func runHelp(args []string, w io.Writer) error {
	if len(args) == 0 {
		printIndex(w)
		return nil
	}
	if len(args) > 1 {
		return fmt.Errorf("usage: rig help [COMMAND]")
	}
	name, err := resolveCommand(args[0])
	if err != nil {
		return err
	}
	c, ok := findCommand(name)
	if !ok {
		printIndex(w)
		return nil
	}
	printCommandHelp(w, c)
	return nil
}

func printIndex(w io.Writer) {
	fmt.Fprintln(w, "rig COMMAND [ARGS]: one workspace per task (tmux/rex session, jj workspaces, agent)")
	width := 0
	for _, c := range commands {
		width = max(width, len(c.name))
	}
	for _, g := range commandGroups {
		fmt.Fprintf(w, "\n%s:\n", g)
		for _, c := range commands {
			if c.group == g {
				fmt.Fprintf(w, "  %-*s  %s\n", width, c.name, c.summary)
			}
		}
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "rig help COMMAND or rig COMMAND --help for arguments. Unique prefixes work (rig swe = sweep).")
}

func printCommandHelp(w io.Writer, c command) {
	fmt.Fprintf(w, "rig %s: %s\n\nusage:\n", c.name, c.summary)
	for _, u := range c.usage {
		fmt.Fprintf(w, "  rig %s\n", u)
	}
	if c.details != "" {
		fmt.Fprintf(w, "\n%s\n", c.details)
	}
}
