package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var nonAlnumRe = regexp.MustCompile(`[^a-zA-Z0-9]`)

// claudeProjectDirName mirrors Claude Code's project-dir mangling: every
// non-alphanumeric character in the absolute cwd becomes a dash, so
// /home/phinze/workspaces/foo lands at ~/.claude/projects/-home-phinze-workspaces-foo.
func claudeProjectDirName(path string) string {
	return nonAlnumRe.ReplaceAllString(path, "-")
}

// claudeSessionActivity returns the newest mtime (unix seconds) of any
// claude session file recorded for cwds inside the rig's basedir. Claude
// Code keeps one JSONL per session under ~/.claude/projects/<mangled cwd>/,
// appending on every real turn — human-driven or autonomous — and never on
// mere TUI repaint, which makes file mtime an honest agent-attention signal
// that persists across detach and reboot. Matches the basedir itself plus
// any cwd under it (claude is spawned in the primary repo workspace, not
// the basedir). Returns 0 when nothing is found.
func claudeSessionActivity(home, basedir string) int64 {
	_, latest := claudeNewestSession(home, basedir)
	return latest
}

// claudeNewestSession returns the path and mtime (unix seconds) of the most
// recently touched claude session recorded for cwds inside the rig's basedir.
// Empty path and 0 when the rig has no claude session at all.
func claudeNewestSession(home, basedir string) (string, int64) {
	mangled := claudeProjectDirName(basedir)
	root := filepath.Join(home, ".claude", "projects")
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", 0
	}
	var newest string
	var latest int64
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if e.Name() != mangled && !strings.HasPrefix(e.Name(), mangled+"-") {
			continue
		}
		dir := filepath.Join(root, e.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
				continue
			}
			if info, err := f.Info(); err == nil {
				if t := info.ModTime().Unix(); t > latest {
					latest, newest = t, filepath.Join(dir, f.Name())
				}
			}
		}
	}
	return newest, latest
}

// claudeTitleTail bounds how much of a session transcript we'll read looking
// for its title. Sessions run to tens of megabytes and this is called once per
// rig inside sweep's scan, so a full read isn't on. It doesn't need to be:
// Claude Code re-emits the ai-title record every time it refines the title, so
// the newest one sits at the very end of the file — on a 13MB transcript the
// last one landed in the final 0.1%. 256KB is enormous headroom for that.
const claudeTitleTail = 256 << 10

// claudeSessionTitle reads the name the agent gave its own conversation. It's
// the last rung of the sweep board's subject ladder: a rig with no PR and no
// task title still has an agent that named what it's doing.
//
// Reading a tail means the first line in the buffer is usually cut mid-JSON.
// That's fine — it fails to parse and gets skipped like any other line we
// don't recognise — and it's why this scans forward keeping the last match
// rather than stopping at the first one it sees.
//
// Claude-only: Codex rollouts and Antigravity's history record a cwd and a
// timestamp but never a title, so those rigs fall through to "".
func claudeSessionTitle(home, basedir string) string {
	path, _ := claudeNewestSession(home, basedir)
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > claudeTitleTail {
		if _, err := f.Seek(info.Size()-claudeTitleTail, io.SeekStart); err != nil {
			return ""
		}
	}
	title := ""
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var row struct {
			Type    string `json:"type"`
			AITitle string `json:"aiTitle"`
		}
		if json.Unmarshal(sc.Bytes(), &row) != nil || row.Type != "ai-title" {
			continue
		}
		if row.AITitle != "" {
			title = row.AITitle
		}
	}
	return title
}

// codexSessionActivity returns the newest mtime of a Codex rollout whose cwd
// is the rig root or one of its repo workspaces. Each rollout identifies its
// cwd in an early session_meta record and appends on every turn.
func codexSessionActivity(home, basedir string) int64 {
	out := map[string]int64{basedir: 0}
	updateCodexActivity(home, []string{basedir}, out)
	return out[basedir]
}

func updateCodexActivity(home string, basedirs []string, out map[string]int64) {
	root := filepath.Join(home, ".codex", "sessions")
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for i := 0; i < 20 && sc.Scan(); i++ {
			var row struct {
				Type    string `json:"type"`
				Payload struct {
					Cwd string `json:"cwd"`
				} `json:"payload"`
			}
			if json.Unmarshal(sc.Bytes(), &row) != nil || row.Type != "session_meta" {
				continue
			}
			if info, err := d.Info(); err == nil {
				for _, basedir := range basedirs {
					if pathInside(basedir, row.Payload.Cwd) && info.ModTime().Unix() > out[basedir] {
						out[basedir] = info.ModTime().Unix()
					}
				}
			}
			break
		}
		return nil
	})
}

// antigravitySessionActivity reads Antigravity CLI's prompt history. Unlike
// its opaque conversation store, history.jsonl records both workspace and the
// turn timestamp, which gives us the same persistent attention signal.
func antigravitySessionActivity(home, basedir string) int64 {
	out := map[string]int64{basedir: 0}
	updateAntigravityActivity(home, []string{basedir}, out)
	return out[basedir]
}

func updateAntigravityActivity(home string, basedirs []string, out map[string]int64) {
	f, err := os.Open(filepath.Join(home, ".gemini", "antigravity-cli", "history.jsonl"))
	if err != nil {
		return
	}
	defer f.Close()
	conversationActivity := map[string]int64{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		var row struct {
			Timestamp      int64  `json:"timestamp"`
			Workspace      string `json:"workspace"`
			ConversationID string `json:"conversationId"`
		}
		if json.Unmarshal(sc.Bytes(), &row) != nil {
			continue
		}
		activity := row.Timestamp / 1000
		if row.ConversationID != "" {
			conversationTime, ok := conversationActivity[row.ConversationID]
			if !ok {
				for _, ext := range []string{".pb", ".db"} {
					path := filepath.Join(home, ".gemini", "antigravity-cli", "conversations", row.ConversationID+ext)
					if info, err := os.Stat(path); err == nil && info.ModTime().Unix() > conversationTime {
						conversationTime = info.ModTime().Unix()
					}
				}
				conversationActivity[row.ConversationID] = conversationTime
			}
			if conversationTime > activity {
				activity = conversationTime
			}
		}
		for _, basedir := range basedirs {
			if pathInside(basedir, row.Workspace) && activity > out[basedir] {
				out[basedir] = activity
			}
		}
	}
}

// sessionRef is enough to reopen a conversation after its rig is gone: which
// agent owned it, the id that agent resumes by, and the transcript path we
// resolved it from. The path is recorded for diagnosis only — agents are asked
// to resume by id, and the file may well have been rotated away by the time
// anyone looks.
type sessionRef struct {
	Agent string `json:"agent"`
	ID    string `json:"id"`
	Path  string `json:"path,omitempty"`
}

// agentSessionRef resolves the newest conversation an agent held for this rig.
// Every agent store is keyed by cwd or workspace rather than by rig, so this
// only works while the basedir still exists, which is exactly why teardown
// records the answer instead of leaving it to be recomputed later. Returns nil
// when the rig never had a session with that agent.
func agentSessionRef(home, basedir string, agent agentKind) *sessionRef {
	switch agent {
	case agentCodex:
		if path, id := codexNewestSession(home, basedir); id != "" {
			return &sessionRef{Agent: string(agentCodex), ID: id, Path: path}
		}
	case agentAntigravity:
		if id := antigravityNewestConversation(home, basedir); id != "" {
			return &sessionRef{Agent: string(agentAntigravity), ID: id}
		}
	case agentPi:
		if s := piNewestSession(home, basedir); s.id != "" {
			return &sessionRef{Agent: string(agentPi), ID: s.id, Path: s.path}
		}
	default:
		if path, _ := claudeNewestSession(home, basedir); path != "" {
			id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
			return &sessionRef{Agent: string(agentClaude), ID: id, Path: path}
		}
	}
	return nil
}

// codexNewestSession finds the most recently touched Codex rollout whose cwd
// sits inside the rig, returning its path and the id `codex resume` takes.
// Codex files rollouts by date rather than by cwd, so this is a walk, the same
// one updateCodexActivity does.
func codexNewestSession(home, basedir string) (string, string) {
	root := filepath.Join(home, ".codex", "sessions")
	var newestPath, newestID string
	var latest int64
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.ModTime().Unix() <= latest {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for i := 0; i < 20 && sc.Scan(); i++ {
			var row struct {
				Type    string `json:"type"`
				Payload struct {
					Cwd       string `json:"cwd"`
					ID        string `json:"id"`
					SessionID string `json:"session_id"`
				} `json:"payload"`
			}
			if json.Unmarshal(sc.Bytes(), &row) != nil || row.Type != "session_meta" {
				continue
			}
			if pathInside(basedir, row.Payload.Cwd) {
				id := row.Payload.ID
				if id == "" {
					id = row.Payload.SessionID
				}
				if id != "" {
					latest, newestPath, newestID = info.ModTime().Unix(), path, id
				}
			}
			break
		}
		return nil
	})
	return newestPath, newestID
}

// antigravityNewestConversation returns the conversation id Antigravity's
// --conversation flag reopens, taken from the newest history entry whose
// workspace is inside the rig.
func antigravityNewestConversation(home, basedir string) string {
	f, err := os.Open(filepath.Join(home, ".gemini", "antigravity-cli", "history.jsonl"))
	if err != nil {
		return ""
	}
	defer f.Close()
	newest, latest := "", int64(0)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		var row struct {
			Timestamp      int64  `json:"timestamp"`
			Workspace      string `json:"workspace"`
			ConversationID string `json:"conversationId"`
		}
		if json.Unmarshal(sc.Bytes(), &row) != nil || row.ConversationID == "" {
			continue
		}
		if pathInside(basedir, row.Workspace) && row.Timestamp >= latest {
			latest, newest = row.Timestamp, row.ConversationID
		}
	}
	return newest
}

func agentSessionActivities(home string, basedirs []string) map[string]int64 {
	out := make(map[string]int64, len(basedirs))
	for _, basedir := range basedirs {
		out[basedir] = claudeSessionActivity(home, basedir)
	}
	updateCodexActivity(home, basedirs, out)
	updateAntigravityActivity(home, basedirs, out)
	updatePiActivity(home, basedirs, out)
	return out
}

// piSession is one Pi session file resolved against its header.
type piSession struct {
	path, id, cwd string
	mtime         int64
}

// piSessions lists Pi's session files whose recorded cwd might sit inside one
// of basedirs. Pi files each session under
// ~/.pi/agent/sessions/--<cwd, slashes turned to dashes>--/, which is lossy
// (a dash in a path is indistinguishable from a separator), so the directory
// name only narrows the walk. The cwd in each file's header line is the
// authority.
func piSessions(home string, basedirs []string) []piSession {
	root := filepath.Join(home, ".pi", "agent", "sessions")
	dirs, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	prefixes := make([]string, len(basedirs))
	for i, b := range basedirs {
		prefixes[i] = "--" + strings.ReplaceAll(strings.TrimPrefix(b, "/"), "/", "-")
	}
	var out []piSession
	for _, d := range dirs {
		if !d.IsDir() || !slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(d.Name(), p) }) {
			continue
		}
		files, _ := os.ReadDir(filepath.Join(root, d.Name()))
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
				continue
			}
			path := filepath.Join(root, d.Name(), f.Name())
			info, err := f.Info()
			if err != nil {
				continue
			}
			if s, ok := readPiHeader(path); ok {
				s.mtime = info.ModTime().Unix()
				out = append(out, s)
			}
		}
	}
	return out
}

func readPiHeader(path string) (piSession, bool) {
	f, err := os.Open(path)
	if err != nil {
		return piSession{}, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	if !sc.Scan() {
		return piSession{}, false
	}
	var row struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Cwd  string `json:"cwd"`
	}
	if json.Unmarshal(sc.Bytes(), &row) != nil || row.Type != "session" || row.ID == "" {
		return piSession{}, false
	}
	return piSession{path: path, id: row.ID, cwd: row.Cwd}, true
}

// piNewestSession is the most recently written Pi session inside the rig;
// its id is what `pi --session` reopens.
func piNewestSession(home, basedir string) piSession {
	var newest piSession
	for _, s := range piSessions(home, []string{basedir}) {
		if pathInside(basedir, s.cwd) && s.mtime > newest.mtime {
			newest = s
		}
	}
	return newest
}

// updatePiActivity folds Pi's newest session write per rig into out. Pi
// appends every turn to the session file, so its mtime is the last turn.
func updatePiActivity(home string, basedirs []string, out map[string]int64) {
	for _, s := range piSessions(home, basedirs) {
		for _, basedir := range basedirs {
			if pathInside(basedir, s.cwd) && s.mtime > out[basedir] {
				out[basedir] = s.mtime
			}
		}
	}
}

func pathInside(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// --- Cross-rig messaging: launch-side support -----------------------------

// claudeRigSettingsPath is the rig-owned settings file every claude launch in
// this rig layers in via --settings. Rig owns the file outright (rewritten
// whenever it drifts, so hand edits don't survive a launch), and --settings
// layers over the user's own settings rather than replacing them, so nothing
// else about the agent's environment changes.
func claudeRigSettingsPath(basedir string) string {
	return filepath.Join(basedir, ".rig", "claude-settings.json")
}

// claudeRigSettings is what the file carries. crossSessionInbound:accept is
// the whole point: without it, a message posted to a rig's inbox socket is
// held behind an approval prompt that a bypassed rig session never surfaces —
// the message looks delivered and isn't.
const claudeRigSettings = "{\n  \"crossSessionInbound\": \"accept\"\n}\n"

// ensureClaudeRigSettings makes sure the settings file says
// crossSessionInbound: accept, writing it when it's missing or says
// otherwise. Anything else in the file (hooks a rig was given by hand) is
// kept: the file is the rig's own Claude settings, and rig only owns the one
// key. Callers warn and continue: a failed write must not block the launch,
// but it has to be visible, since an unwritable file here is exactly the
// silently-dead messaging the launch flags exist to prevent.
func ensureClaudeRigSettings(basedir string) {
	path := claudeRigSettingsPath(basedir)
	body := []byte(claudeRigSettings)
	if raw, err := os.ReadFile(path); err == nil {
		var settings map[string]any
		if json.Unmarshal(raw, &settings) == nil && settings != nil {
			if settings["crossSessionInbound"] == "accept" {
				return
			}
			settings["crossSessionInbound"] = "accept"
			if merged, err := json.MarshalIndent(settings, "", "  "); err == nil {
				body = append(merged, '\n')
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "rig: warning: claude messaging settings: %v\n", err)
		return
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "rig: warning: claude messaging settings: %v\n", err)
	}
}

// claudeLaunchLine folds rig messaging into a finalized claude launch line:
// `--name` pins the session's handle (what the vendor-native SendMessage
// plane and `rig send` logs address it by), and `--settings` layers in
// crossSessionInbound. Every agent-line seam calls this right before the
// line is sent, so fresh launches, resumes, rebuilds, and resurrections all
// carry the flags — a rig without them can't be replied to. Other agents
// pass through untouched.
func claudeLaunchLine(basedir, rigID string, kind agentKind, line string) string {
	// Empty identity disables the affordance outright rather than inventing
	// a name — or worse, writing a settings file at a relative path
	// underneath whatever cwd the process happens to have.
	if kind != agentClaude || basedir == "" || rigID == "" {
		return line
	}
	rest, ok := strings.CutPrefix(line, "claude ")
	if !ok {
		return line
	}
	ensureClaudeRigSettings(basedir)
	return "claude --settings " + shellQuote(claudeRigSettingsPath(basedir)) +
		" --name " + shellQuote(rigID) + " " + rest
}
