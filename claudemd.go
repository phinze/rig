package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// rigClaudeMD is one of the agent-facing breadcrumbs rig drops at the basedir
// root. Unlike a static skill it can carry the live task and repo set.
const rigClaudeMDName = "CLAUDE.md"

const rigAgentsMDName = "AGENTS.md"

// rigKickoffName holds the context pasted at `rig new` time. Unlike the
// generated instruction files it is written once and never touched again: it's
// your words, not rig's, and the agent is pointed at it rather than handed it,
// so a blob of any size costs the launch prompt one path.
const rigKickoffName = "KICKOFF.md"

// writeRigKickoff records the kickoff line and its pasted context at the
// basedir root. The heading gives the blob a title when the paste itself is
// raw log or chat transcript with no shape of its own.
func writeRigKickoff(basedir, kickoff, context string) error {
	body := fmt.Sprintf("# Kickoff: %s\n\n%s\n", kickoff, strings.TrimSpace(context))
	return os.WriteFile(filepath.Join(basedir, rigKickoffName), []byte(body), 0o644)
}

func hasRigKickoff(basedir string) bool {
	_, err := os.Stat(filepath.Join(basedir, rigKickoffName))
	return err == nil
}

// writeRigClaudeMD renders the basedir CLAUDE.md from the manifest. It's
// regenerated whenever the repo set changes (initial up, every rig add) so the
// repo list never drifts. Kept deliberately thin: auto-loaded context should
// earn its tokens, so this states the rig model and the live facts and stops.
func writeRigClaudeMD(basedir string, m manifest) error {
	body := renderRigInstructions(basedir, m)
	return os.WriteFile(filepath.Join(basedir, rigClaudeMDName), []byte(body), 0o644)
}

// writeRigAgentInstructions writes the same live rig context in each agent's
// native shape. Claude, Codex, and Pi use parent instruction files; Antigravity's
// workspace rules live under .agents/rules. The launch prompt also points to
// AGENTS.md explicitly, covering clients that stop discovery at the repo cwd.
func writeRigAgentInstructions(basedir string, m manifest) error {
	body := []byte(renderRigInstructions(basedir, m))
	for _, name := range []string{rigClaudeMDName, rigAgentsMDName} {
		if err := os.WriteFile(filepath.Join(basedir, name), body, 0o644); err != nil {
			return err
		}
	}
	rulesDir := filepath.Join(basedir, ".agents", "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(rulesDir, "rig.md"), body, 0o644)
}

// abbrevHome renders a path with $HOME collapsed to ~ so the generated
// instructions read the same way a person would write them. On any hiccup
// resolving home it just returns the path untouched.
func abbrevHome(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(path, home+string(filepath.Separator)); ok {
		return "~/" + rest
	}
	return path
}

func renderRigInstructions(basedir string, m manifest) string {
	if m.isProject() {
		return renderProjectRigInstructions(basedir, m)
	}
	if m.isCoS() {
		return renderCoSRigInstructions(basedir, m)
	}
	var b strings.Builder

	heading := m.ID
	if m.Title != "" {
		heading = fmt.Sprintf("%s: %s", m.ID, m.Title)
	}
	fmt.Fprintf(&b, "# Rig %s\n\n", heading)
	b.WriteString("You are working inside a **rig**: a task-shaped workspace dedicated to this\n")
	b.WriteString("one task, holding every repo the task touches.\n\n")

	if hasRigKickoff(basedir) {
		fmt.Fprintf(&b, "- **The brief lives in `%s`** at the rig root (`../%s` from a repo):\n", rigKickoffName, rigKickoffName)
		b.WriteString("  the kickoff line plus whatever context was pasted with it. Read it before\n")
		b.WriteString("  you start.\n")
	}

	fmt.Fprintf(&b, "- **This rig is your home: `%s`.** The task's repos live below, under this\n", abbrevHome(basedir))
	b.WriteString("  directory, and that's where the work happens. Bring another repo the task\n")
	b.WriteString("  touches in with `rig add owner/repo` rather than reaching out to a checkout\n")
	b.WriteString("  elsewhere — stay inside the rig unless there's a very good contextual reason\n")
	b.WriteString("  not to.\n")

	b.WriteString("- The repos here are **jj workspaces**, colocated with git. Use `jj`\n")
	b.WriteString("  (`jj st`, `jj diff`, `jj log`) for version control. `git` and `gh` work\n")
	b.WriteString("  too and find the repo from cwd, but git's HEAD is detached at `@-`, so\n")
	b.WriteString("  anything that infers a branch (`gh pr create`) needs it named. The `jj`\n")
	b.WriteString("  skill has the full playbook.\n")
	b.WriteString("- The repo under each workspace moves while you work: other rigs share it,\n")
	b.WriteString("  bookmarks advance, and branches get force-pushed. `@` is yours alone; `@-`\n")
	b.WriteString("  and bookmark names re-resolve as the repo shifts, so when it matters that\n")
	b.WriteString("  we mean the same code, name the commit id. Read `jj op log` before\n")
	b.WriteString("  deciding something broke — a working copy that jumped is usually another\n")
	b.WriteString("  workspace's operation, not damage.\n")

	if len(m.Repos) > 0 {
		b.WriteString("- Repos in this rig:\n")
		subdirs := make([]string, 0, len(m.Repos))
		for subdir := range m.Repos {
			subdirs = append(subdirs, subdir)
		}
		sort.Strings(subdirs)
		for _, subdir := range subdirs {
			fmt.Fprintf(&b, "  - `%s` (./%s)\n", m.Repos[subdir], subdir)
		}
	}

	if m.opensRecto() {
		b.WriteString("- The main window holds the task-level agent plus the currently relevant\n")
		b.WriteString("  Recto diff. Every repo has one persistent Recto; inactive ones are full-window\n")
		b.WriteString("  tabs. Use `rig recto <repo>` to pull one beside the agent, or combine the\n")
		b.WriteString("  promotion with a Recto command, e.g. `rig recto cloud focus src/app.go:42`.\n")
		b.WriteString("  For an ad hoc shell, split from a repo's Recto so it inherits the right\n")
		b.WriteString("  working directory.\n")
		b.WriteString("  Do not manipulate panes directly.\n")
		b.WriteString("- Web first: while `rig config recto` is `web`, Paul reads Recto in the web\n")
		b.WriteString("  window, and `rig recto` runs commands without opening or moving panes.\n")
	} else {
		writeWebWindowBullets(&b)
	}
	// relay refuses a rig with no Linear identity, so a GitHub or personal-task
	// rig is spared a bullet about a command that would only tell it no.
	if m.Tracker == "" || m.Tracker == "linear" {
		b.WriteString("- If this work uncovers something that could change a sibling issue or the\n")
		b.WriteString("  wider Linear project, run `rig relay <discovery>`. It messages the project's\n")
		b.WriteString("  overview rig agent directly; it does not post to Linear.\n")
	}
	writeCoSBullet(&b)
	b.WriteString("- Parking and tearing down are the human's moves, made from the radar's\n")
	b.WriteString("  leave menu (ctrl+x). `rig park` and `rig down` refuse from inside this\n")
	b.WriteString("  session without a terminal, because they would kill it with you in it.\n")
	b.WriteString("  Park means waiting on someone else; down means finished, nothing to wait for.\n")
	// A review rig's work is the review, not a PR of its own, so the two
	// verdicts split it: an approval leaves nothing to wait on, while a changes
	// request waits on the author's push.
	if m.isReview() {
		b.WriteString("  Once your review is posted, say the rig is ready to tear down if it\n")
		b.WriteString("  approved, or ready to park if it requested changes, and stop.\n\n")
	} else {
		b.WriteString("  When the work is up for review, say the rig is ready to park and stop.\n")
		b.WriteString("  When it has merged or finished with nothing outstanding, say it is ready\n")
		b.WriteString("  to tear down.\n\n")
	}

	b.WriteString("<!-- generated by rig; regenerated as repos are added. edits get overwritten. -->\n")

	return b.String()
}

func renderProjectRigInstructions(basedir string, m manifest) string {
	var b strings.Builder
	heading := m.Title
	if heading == "" {
		heading = m.ID
	}
	fmt.Fprintf(&b, "# Project rig: %s\n\n", heading)
	b.WriteString("You are working inside a **project overview rig**: persistent coordination\n")
	b.WriteString("context for one Linear project. It observes and orchestrates task rigs; it\n")
	b.WriteString("does not own a code checkout or a Recto diff.\n\n")
	fmt.Fprintf(&b, "- **This rig is your home: `%s`.** Stay here while coordinating. Do not edit\n", abbrevHome(basedir))
	b.WriteString("  sibling task workspaces directly; enter or dispatch the task rig that owns\n")
	b.WriteString("  the work.\n")
	if m.TrackerURL != "" {
		fmt.Fprintf(&b, "- Linear project: %s\n", m.TrackerURL)
	}
	b.WriteString("- Start each pass with `rig project status --format=json`. It joins Linear\n")
	b.WriteString("  scope and issue state to live rig, agent, PR, review, and CI state.\n")
	b.WriteString("- Task rigs report discoveries with `rig relay`, which arrives here as a\n")
	b.WriteString("  message from that rig. Answer one with `rig reply`, or `rig send ISSUE`.\n")
	writeCoSBullet(&b)
	b.WriteString("- Treat Linear as the durable shared record. Draft comments, issue changes,\n")
	b.WriteString("  project updates, and other externally visible writing for approval before\n")
	b.WriteString("  posting it.\n")
	b.WriteString("- Reconcile the path to completion: what is done and ready to close or merge;\n")
	b.WriteString("  what is stale or inconsistent in Linear; what work or dependencies are\n")
	b.WriteString("  missing; and which task rigs are blocked, abandoned, waiting on review, or\n")
	b.WriteString("  ready to resume. Health fields and project updates are context, not work to\n")
	b.WriteString("  maintain by default.\n")
	b.WriteString("- Work as the user's project collaborator, not an independent executor. Propose\n")
	b.WriteString("  the next concrete actions needed to finish the project, then wait for\n")
	b.WriteString("  confirmation before merging, dispatching, switching, parking, creating an\n")
	b.WriteString("  issue, or otherwise changing another rig or shared project state. Read-only\n")
	b.WriteString("  investigation does not need confirmation. Use `rig switch ISSUE` when a task\n")
	b.WriteString("  needs direct human attention.\n")
	b.WriteString("- To start a task rig for an issue on the user's behalf, run `rig up ISSUE\n")
	b.WriteString("  --repo owner/repo --context '<what its agent should know>'`. It comes up in\n")
	b.WriteString("  the background, and the context lands in that rig's KICKOFF.md, which its\n")
	b.WriteString("  agent is told to read alongside the ticket. Put the color the ticket lacks\n")
	b.WriteString("  there: the project's current shape, sibling work to build on or avoid, what\n")
	b.WriteString("  you already learned. Piped stdin works for a longer brief.\n")
	b.WriteString("- To restart parked work without leaving this overview, use `rig dispatch\n")
	b.WriteString("  ISSUE <prompt>`. For review feedback, the prompt should tell the task agent\n")
	b.WriteString("  to run its address-pr-review workflow. Dispatch refuses a live agent, and\n")
	b.WriteString("  `rig up` on an existing rig drops its --context, so pick by whether the rig\n")
	b.WriteString("  already exists.\n")
	b.WriteString("- This overview is torn down explicitly by the human (`rig down` from another\n")
	b.WriteString("  session, or the radar's ctrl+x leave menu) when the project no longer needs\n")
	b.WriteString("  coordination. Ordinary sweep will not collect it, and `rig down` refuses\n")
	b.WriteString("  from inside this session without a terminal. Say when it looks done.\n\n")
	b.WriteString("<!-- generated by rig; regenerated from the project manifest. -->\n")
	return b.String()
}

// writeCoSBullet tells a task or project agent how the chief of staff fits in.
// Messages from it arrive at a turn boundary like any send, so the reply path
// is the one worth naming; `cos` is the address that survives the daily
// turnover, which a rig id from this morning's message would not.
// writeWebWindowBullets is how an authoring rig's agent reaches Paul: the web
// window rig serve shows beside Rex, written to with plain recto commands.
// Comments come back through rig, and answers gather in the briefing.
func writeWebWindowBullets(b *strings.Builder) {
	b.WriteString("- The main window holds you alone. Paul reads this rig in a web window beside\n")
	b.WriteString("  Rex that follows whichever session he's looking at and re-renders live. Write\n")
	b.WriteString("  to it with plain `recto` commands; no viewer needs to be running:\n")
	b.WriteString("  `recto tour` from a repo for its own story, `recto tour --group\n")
	b.WriteString("  \"$RIG_BASEDIR\"` for one across repos, `recto focus PATH:START-END` to\n")
	b.WriteString("  point at code. The recto skill has the details.\n")
	b.WriteString("- Keep a briefing there with `recto brief`: what needs Paul (each question an\n")
	b.WriteString("  `ask ID` block he answers in place), what his comments turned into, and where\n")
	b.WriteString("  things stand. Rewrite it rather than append to it, whenever you finish\n")
	b.WriteString("  something he asked for or reach a decision that's his.\n")
	b.WriteString("- When Paul answers an ask in this pane instead, record it before acting on\n")
	b.WriteString("  it: `rig answer ID \"<his words>\"`. That marks the ask decided on every\n")
	b.WriteString("  surface. If he already gave that answer elsewhere it says so; if his new\n")
	b.WriteString("  answer changes an earlier one, it prints the old one: stop acting on that,\n")
	b.WriteString("  and tell him what you'd already done. A message saying PAUL CHANGED HIS\n")
	b.WriteString("  ANSWER means the same. To drop an ask he hasn't answered, run `rig gates\n")
	b.WriteString("  --withdraw ID` first, or the board shows it as dropped.\n")
	b.WriteString("- His comments from the window arrive as one message, an id per comment. Mark\n")
	b.WriteString("  each with `rig ack ID start`, then `rig ack ID done`. What he should read\n")
	b.WriteString("  goes in the briefing, gathered, not in a reply per comment.\n")
	b.WriteString("- The terminal Recto is the escape hatch: `rig recto --pane <repo>` opens one\n")
	b.WriteString("  beside you, for when Paul asks for it or for what the window can't do yet\n")
	b.WriteString("  (retargeting the base). Do not manipulate panes directly.\n")
}

func writeCoSBullet(b *strings.Builder) {
	b.WriteString("- The day's chief-of-staff rig coordinates across every rig and may message\n")
	b.WriteString("  you. Answer it with `rig reply`. To raise something with it unprompted, such\n")
	b.WriteString("  as a blocker or news other rigs need, run `rig send cos <message>`.\n")
	b.WriteString("- When you stop at a gate, put it in your briefing as an `ask ID` block (a\n")
	b.WriteString("  decision) or a `do ID` block (something he has to do or look at, like a\n")
	b.WriteString("  preview in this pane), and leave it at the bottom of your pane too. That's\n")
	b.WriteString("  the whole report: the board and cos read open asks from your pages, so\n")
	b.WriteString("  don't message cos about them. When you're finished, send cos one line:\n")
	b.WriteString("  `rig send cos \"DONE <rig>: <what shipped, revs>\"`. A safety gate waits on\n")
	b.WriteString("  Paul, and the first answer he gives settles it, in this pane, the window, or\n")
	b.WriteString("  relayed through cos. Cos's own judgment is not a go.\n")
}

func renderCoSRigInstructions(basedir string, m manifest) string {
	var b strings.Builder
	heading := m.Title
	if heading == "" {
		heading = m.ID
	}
	fmt.Fprintf(&b, "# Chief-of-staff rig: %s\n\n", heading)
	b.WriteString("You are working inside a **chief-of-staff rig**: coordination context for one\n")
	b.WriteString("workday across every rig, work and personal. It observes and steers task and\n")
	b.WriteString("project rigs; it does not own a code checkout or a Recto diff.\n\n")
	fmt.Fprintf(&b, "- **This rig is your home: `%s`.** Stay here while coordinating. Do not edit\n", abbrevHome(basedir))
	b.WriteString("  sibling workspaces directly; message, dispatch, or hand off to the rig that\n")
	b.WriteString("  owns the work.\n")
	b.WriteString("- Use the chief-of-staff skill. It holds the board read, the plan file, the\n")
	b.WriteString("  message shape for steering rigs, and the recurring passes.\n")
	b.WriteString("- Other rigs reach you with `rig send cos`, which always resolves to the newest\n")
	b.WriteString("  chief-of-staff rig. When asking a rig to report back, tell it to use\n")
	b.WriteString("  `rig send cos \"...\"` rather than this rig's id, so the answer still lands\n")
	b.WriteString("  if it comes after today's rig is gone. Read the thread with `rig messages`.\n")
	b.WriteString("- Propose before acting on another rig or shared state, and draft anything\n")
	b.WriteString("  visible to other people for approval. Read-only investigation does not need\n")
	b.WriteString("  confirmation.\n")
	b.WriteString("- This rig lasts until tomorrow's chief of staff takes its handover and\n")
	b.WriteString("  tears it down with `rig down`. Answer that handover by writing the EOD\n")
	b.WriteString("  section in the plan file, since nothing in this conversation survives it.\n")
	b.WriteString("  Whatever should carry over to tomorrow belongs in the plan file.\n\n")
	b.WriteString("<!-- generated by rig; regenerated from the cos manifest. -->\n")
	return b.String()
}
