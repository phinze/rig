package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func fakeLinearGraphQL(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "test-token" {
			http.Error(w, "missing test token", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
  "data": {
    "issue": {
      "identifier": "FAKE-1",
      "title": "do the thing",
      "branchName": "fake/fake-1-do-the-thing"
    },
    "attachmentsForURL": {
      "nodes": [{
        "metadata": {"linkKind": "contributes"},
        "issue": {
          "identifier": "MIR-75",
          "title": "fix the thing",
          "branchName": "phinze/mir-75-fix-the-thing"
        }
      }]
    }
  }
}`))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestSpawnSessionAgents(t *testing.T) {
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	home := canonicalTempDir(t)
	bin := filepath.Join(home, "bin")
	mustMkdir(t, bin)
	tmuxWrap := fmt.Sprintf("#!/bin/sh\nexec %s -L rig-agent-e2e -f /dev/null \"$@\"\n", realTmux)
	mustWriteExec(t, filepath.Join(bin, "tmux"), tmuxWrap)
	mustWriteExec(t, filepath.Join(bin, "recto"), "#!/bin/sh\nif [ \"$1\" = asks ]; then echo '{\"asks\":[]}'; exit 0; fi\nwhile :; do sleep 60; done\n")
	for _, name := range []string{"claude", "codex", "agy", "pi"} {
		marker := filepath.Join(home, name+".args")
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" > %s\nwhile :; do sleep 60; done\n", shellQuote(marker))
		mustWriteExec(t, filepath.Join(bin, name), script)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("HISTFILE", "/dev/null")
	t.Cleanup(func() { _ = exec.Command(realTmux, "-L", "rig-agent-e2e", "kill-server").Run() })

	cases := []struct {
		agent       agentKind
		binary      string
		flag        string
		instruction string
	}{
		{agentClaude, "claude", "--dangerously-skip-permissions", ""},
		{agentCodex, "codex", "--dangerously-bypass-approvals-and-sandbox", "../AGENTS.md"},
		{agentAntigravity, "agy", "--prompt-interactive", "../AGENTS.md"},
		{agentPi, "pi", "--", ""},
	}
	for _, c := range cases {
		cwd := filepath.Join(home, string(c.agent), "repo")
		mustMkdir(t, cwd)
		session := sessionFor(filepath.Dir(cwd), manifest{})
		err := spawnSession(session, cwd, sessionSpec{
			rectoCmd: "recto", agent: c.agent, prompt: "test prompt",
		})
		if err != nil {
			t.Fatalf("spawn %s: %v", c.agent, err)
		}
		marker := filepath.Join(home, c.binary+".args")
		deadline := time.Now().Add(3 * time.Second)
		for {
			if _, err := os.Stat(marker); err == nil || !time.Now().Before(deadline) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		raw, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("%s did not launch in %s: %v", c.agent, session.name, err)
		}
		args := string(raw)
		if !strings.Contains(args, c.flag) || !strings.Contains(args, "test prompt") {
			t.Errorf("%s args = %q, want %s and prompt", c.agent, args, c.flag)
		}
		if c.instruction != "" && !strings.Contains(args, c.instruction) {
			t.Errorf("%s args = %q, want task instructions at %s", c.agent, args, c.instruction)
		}
	}
}

func TestProjectRigCreatesRepositorylessRuntimeAndJoinedStatus(t *testing.T) {
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	home := canonicalTempDir(t)
	bin := filepath.Join(home, "bin")
	rigBin := filepath.Join(home, "rig")
	marker := filepath.Join(home, "codex.args")
	mustMkdir(t, bin)
	mustMkdir(t, filepath.Join(home, ".codex"))
	build := exec.Command("go", "build", "-o", rigBin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	t.Setenv("HOME", home)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "searchProjects") {
			_, _ = w.Write([]byte(`{"data":{"searchProjects":{"nodes":[{"id":"2371b91f-53ba-4c7d-aa0b-7a1174451379","name":"Bring Your Own Image","url":"https://linear.app/miren/project/byoi","status":{"name":"In Progress","type":"started"}}]}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"project":{"id":"2371b91f-53ba-4c7d-aa0b-7a1174451379","name":"Bring Your Own Image","url":"https://linear.app/miren/project/byoi","health":null,"updatedAt":"2026-08-31T18:00:00Z","targetDate":"2026-09-15","progress":0.5,"scope":2,"status":{"name":"In Progress","type":"started"},"lead":{"name":"Paul"},"currentProgress":{"scopeCount":2,"startedIssueCount":1,"completedIssueCount":1,"addedIssueCountToday":0},"lastUpdate":null,"issues":{"nodes":[{"identifier":"MIR-1","title":"First issue","url":"https://linear/MIR-1","updatedAt":"2026-08-31T18:00:00Z","priority":0,"estimate":null,"state":{"name":"In Progress","type":"started"},"assignee":{"name":"Paul"},"projectMilestone":null}],"pageInfo":{"hasNextPage":false,"endCursor":"cursor"}}}}}`))
	}))
	defer server.Close()

	tmuxWrap := fmt.Sprintf("#!/bin/sh\nexec %s -L rig-project-e2e -f /dev/null \"$@\"\n", realTmux)
	mustWriteExec(t, filepath.Join(bin, "tmux"), tmuxWrap)
	codex := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" > %s\nexec sleep infinity\n", shellQuote(marker))
	mustWriteExec(t, filepath.Join(bin, "codex"), codex)
	t.Cleanup(func() { _ = exec.Command(realTmux, "-L", "rig-project-e2e", "kill-server").Run() })
	env := append(os.Environ(),
		"HOME="+home,
		// The developer's shell is usually inside tmux, and an inherited TMUX let
		// the binary under test ask the test server which session it is in and
		// be told the rig's own, so every in-session path (the down worker, the
		// park handoff) ran under test with nobody inside. Pin it out: the test
		// process is outside every session, and the binary should know it.
		"TMUX=",
		// Pin config the same way state is pinned below: an XDG_CONFIG_HOME
		// in the developer's shell, or a real `rig config agent`, must never
		// reach into a test rig and choose its agent.
		"XDG_CONFIG_HOME="+filepath.Join(home, "config"),
		"PATH="+bin+":"+os.Getenv("PATH"),
		"SHELL=/bin/sh",
		"HISTFILE=/dev/null",
		"LINEAR_API_TOKEN=test-token",
		"RIG_LINEAR_GRAPHQL_ENDPOINT="+server.URL,
	)

	create := exec.Command(rigBin, "project", "Bring Your Own Image", "--agent", "codex")
	create.Dir, create.Env = home, env
	if out, err := create.CombinedOutput(); err != nil {
		t.Fatalf("rig project: %v\n%s", err, out)
	}
	basedir := filepath.Join(home, "workspaces", "project-bring-your-own-image")
	manifestText := string(mustReadFile(t, filepath.Join(basedir, manifestName)))
	for _, want := range []string{`kind  = "project"`, `tracker = "linear"`, `tracker_id = "2371b91f-53ba-4c7d-aa0b-7a1174451379"`} {
		if !strings.Contains(manifestText, want) {
			t.Errorf("project manifest missing %q:\n%s", want, manifestText)
		}
	}
	entries, err := os.ReadDir(basedir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() && entry.Name() != ".rig" && entry.Name() != ".agents" && entry.Name() != ".direnv" {
			t.Errorf("repositoryless project rig grew directory %s", entry.Name())
		}
	}

	session := rigSessionName(basedir)
	layout, err := exec.Command(realTmux, "-u", "-L", "rig-project-e2e", "list-panes", "-s", "-t", session, "-F",
		"#{pane_current_path}\t#{@rig-window-role}\t#{@rig-pane-role}").CombinedOutput()
	if err != nil {
		t.Fatalf("reading project layout: %v\n%s", err, layout)
	}
	if got := strings.TrimSpace(string(layout)); got != basedir+"\tmain\tagent" {
		t.Errorf("project layout = %q, want one root agent pane", got)
	}
	waitFor(t, 3*time.Second, "project agent launch", func() bool {
		raw, _ := os.ReadFile(marker)
		args := string(raw)
		return strings.Contains(args, "./AGENTS.md") &&
			strings.Contains(args, "rig project status") &&
			strings.Contains(args, "propose the next actions") &&
			strings.Contains(args, "Confirm those actions with me")
	})

	status := exec.Command(rigBin, "project", "status", "--format=json")
	status.Dir, status.Env = basedir, env
	out, err := status.Output()
	if err != nil {
		t.Fatalf("project status: %v", err)
	}
	var snapshot projectSnapshot
	if err := json.Unmarshal(out, &snapshot); err != nil {
		t.Fatalf("project status JSON: %v\n%s", err, out)
	}
	if snapshot.Project.Name != "Bring Your Own Image" || len(snapshot.Issues) != 1 || snapshot.Issues[0].Identifier != "MIR-1" {
		t.Fatalf("project status = %+v", snapshot)
	}
}

// TestNew exercises ticketless creation without Linear credentials: the
// kickoff mints the local identity, the explicit repo takes the same clone-
// resolution path as up's picker result, and the workspace deliberately starts
// branchless at trunk().
func TestNew(t *testing.T) {
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}

	home := canonicalTempDir(t)
	bin := filepath.Join(home, "bin")
	repoDir := filepath.Join(home, "src", "github.com", "fakeowner", "fakerepo")
	rigBin := filepath.Join(home, "rig")
	marker := filepath.Join(home, "codex.args")
	mustMkdir(t, bin)
	mustMkdir(t, repoDir)
	// A ~/.codex is how rig knows codex is set up on this machine and worth
	// seeding directory trust for.
	mustMkdir(t, filepath.Join(home, ".codex"))

	build := exec.Command("go", "build", "-o", rigBin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	env := append(os.Environ(),
		"HOME="+home,
		// The developer's shell is usually inside tmux, and an inherited TMUX let
		// the binary under test ask the test server which session it is in and
		// be told the rig's own, so every in-session path (the down worker, the
		// park handoff) ran under test with nobody inside. Pin it out: the test
		// process is outside every session, and the binary should know it.
		"TMUX=",
		// Pin config the same way state is pinned below: an XDG_CONFIG_HOME
		// in the developer's shell, or a real `rig config agent`, must never
		// reach into a test rig and choose its agent.
		"XDG_CONFIG_HOME="+filepath.Join(home, "config"),
		"PATH="+bin+":"+os.Getenv("PATH"),
		"SHELL=/bin/sh",
		"HISTFILE=/dev/null",
	)
	env = append(env, hermeticGitVars()...)
	mustRun(t, repoDir, env, "git", "init", "-q", "-b", "main")
	mustRun(t, repoDir, env, "git", "commit", "-q", "--allow-empty", "-m", "init")
	mustRun(t, repoDir, env, "jj", "git", "init", "--colocate")
	mustRun(t, repoDir, env, "jj", "config", "set", "--repo", `revset-aliases."trunk()"`, "main")

	ghq := "#!/bin/sh\n" +
		"if [ \"$1\" = \"root\" ]; then echo \"$HOME/src\"; exit 0; fi\n" +
		"echo \"fake ghq: unsupported invocation $*\" >&2\nexit 1\n"
	mustWriteExec(t, filepath.Join(bin, "ghq"), ghq)
	tmuxWrap := fmt.Sprintf("#!/bin/sh\nexec %s -L rig-new-e2e -f /dev/null \"$@\"\n", realTmux)
	mustWriteExec(t, filepath.Join(bin, "tmux"), tmuxWrap)
	mustWriteExec(t, filepath.Join(bin, "recto"), rectoStub)
	codex := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" > %s\nexec sleep infinity\n", shellQuote(marker))
	mustWriteExec(t, filepath.Join(bin, "codex"), codex)
	t.Cleanup(func() { _ = exec.Command(realTmux, "-L", "rig-new-e2e", "kill-server").Run() })

	kickoff := "Investigate flaky radar refresh"
	cmd := exec.Command(rigBin, "new", kickoff, "--repo", "fakeowner/fakerepo", "--agent", "codex")
	cmd.Dir = home
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("rig new: %v\n%s", err, out)
	}

	rigID := "investigate-flaky-radar-refresh"
	basedir := filepath.Join(home, "workspaces", rigID)
	raw := string(mustReadFile(t, filepath.Join(basedir, manifestName)))
	for _, want := range []string{
		`id    = "investigate-flaky-radar-refresh"`,
		`title = "Investigate flaky radar refresh"`,
		`agent = "codex"`,
		`fakerepo = "fakeowner/fakerepo"`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("manifest missing %q:\n%s", want, raw)
		}
	}
	if strings.Contains(raw, "[branches]") {
		t.Errorf("ticketless rig should start with no recorded branch:\n%s", raw)
	}

	// Both directories an agent or ad hoc shell can start in are pre-trusted, so
	// codex opens straight into the session instead of stopping to ask.
	codexCfg := string(mustReadFile(t, filepath.Join(home, ".codex", "config.toml")))
	for _, dir := range []string{basedir, filepath.Join(basedir, "fakerepo")} {
		if !strings.Contains(codexCfg, "[projects."+strconv.Quote(dir)+"]") {
			t.Errorf("codex config missing trust for %s:\n%s", dir, codexCfg)
		}
	}

	desc := mustOutput(t, filepath.Join(basedir, "fakerepo"), env,
		"jj", "log", "-r", "@-", "--no-graph", "-T", "description")
	if strings.TrimSpace(desc) != "init" {
		t.Errorf("workspace parent description = %q, want trunk commit %q", strings.TrimSpace(desc), "init")
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil || !time.Now().Before(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	agentArgs := string(mustReadFile(t, marker))
	if !strings.Contains(agentArgs, "This is your kickoff for a new rig: "+kickoff) ||
		!strings.Contains(agentArgs, "there's no ticket to read") {
		t.Errorf("agent did not receive the ticketless kickoff prompt:\n%s", agentArgs)
	}

	// The kickoff-only rig gets no KICKOFF.md, and nothing in its generated
	// instructions should claim otherwise.
	if _, err := os.Stat(filepath.Join(basedir, "KICKOFF.md")); !os.IsNotExist(err) {
		t.Errorf("kickoff-only rig grew a KICKOFF.md (stat err = %v)", err)
	}
	if got := string(mustReadFile(t, filepath.Join(basedir, "CLAUDE.md"))); strings.Contains(got, "KICKOFF.md") {
		t.Errorf("instructions point at an absent brief:\n%s", got)
	}

	// Piped stdin is the non-interactive shape of the context step: the blob
	// lands in KICKOFF.md and the agent is pointed at it rather than handed it.
	if err := os.Remove(marker); err != nil {
		t.Fatalf("clearing agent marker: %v", err)
	}
	blob := "jim: radar hangs on enter again\nme: only after a sweep?\njim: yeah, every time"
	withContext := exec.Command(rigBin, "new", "Fix radar enter hang", "--repo", "fakeowner/fakerepo", "--agent", "codex")
	withContext.Dir = home
	withContext.Env = env
	withContext.Stdin = strings.NewReader(blob)
	if out, err := withContext.CombinedOutput(); err != nil {
		t.Fatalf("rig new with piped context: %v\n%s", err, out)
	}

	ctxBase := filepath.Join(home, "workspaces", "fix-radar-enter-hang")
	if got := string(mustReadFile(t, filepath.Join(ctxBase, "KICKOFF.md"))); got != "# Kickoff: Fix radar enter hang\n\n"+blob+"\n" {
		t.Errorf("KICKOFF.md =\n%s", got)
	}
	if got := string(mustReadFile(t, filepath.Join(ctxBase, "AGENTS.md"))); !strings.Contains(got, "The brief lives in `KICKOFF.md`") {
		t.Errorf("instructions missing the brief pointer:\n%s", got)
	}

	deadline = time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil || !time.Now().Before(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := string(mustReadFile(t, marker)); !strings.Contains(got, "../KICKOFF.md") {
		t.Errorf("agent was not pointed at the pasted context:\n%s", got)
	}

	// A repeated kickoff should point back to the existing rig instead of
	// silently manufacturing another local identity.
	again := exec.Command(rigBin, "new", kickoff, "--repo", "fakeowner/fakerepo")
	again.Dir = home
	again.Env = env
	if out, err := again.CombinedOutput(); err == nil {
		t.Fatalf("repeated rig new unexpectedly succeeded:\n%s", out)
	} else if !strings.Contains(string(out), "rig switch "+rigID) {
		t.Errorf("collision did not offer the existing rig:\n%s", out)
	}
}

// TestUpDown exercises the full rig up → rig down cycle against a fake repo
// and a dedicated tmux server, so it doesn't touch the user's real tmux
// sessions or workspaces.
func TestUpDown(t *testing.T) {
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}

	home := canonicalTempDir(t)
	bin := filepath.Join(home, "bin")
	// Lives under ~/src/<host>/<owner>/<repo> so owner derivation (and thus
	// the manifest's [repos] table) has something to chew on.
	repoDir := filepath.Join(home, "src", "github.com", "fakeowner", "fakerepo")
	rigBin := filepath.Join(home, "rig")

	mustMkdir(t, bin)
	mustMkdir(t, repoDir)

	build := exec.Command("go", "build", "-o", rigBin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	env := append(os.Environ(),
		"HOME="+home,
		// The developer's shell is usually inside tmux, and an inherited TMUX let
		// the binary under test ask the test server which session it is in and
		// be told the rig's own, so every in-session path (the down worker, the
		// park handoff) ran under test with nobody inside. Pin it out: the test
		// process is outside every session, and the binary should know it.
		"TMUX=",
		// Pin config the same way state is pinned below: an XDG_CONFIG_HOME
		// in the developer's shell, or a real `rig config agent`, must never
		// reach into a test rig and choose its agent.
		"XDG_CONFIG_HOME="+filepath.Join(home, "config"),
		"PATH="+bin+":"+os.Getenv("PATH"),
	)
	env = append(env, hermeticGitVars()...)

	// Stand up a colocated git+jj repo with a single commit and a main
	// bookmark, then alias trunk() to main so rig's start-rev fallback
	// resolves without an origin remote.
	mustRun(t, repoDir, env, "git", "init", "-q", "-b", "main")
	mustRun(t, repoDir, env, "git", "commit", "-q", "--allow-empty", "-m", "init")
	mustRun(t, repoDir, env, "jj", "git", "init", "--colocate")
	mustRun(t, repoDir, env, "jj", "config", "set", "--repo", `revset-aliases."trunk()"`, "main")

	// Rig talks to Linear directly; keep the test hermetic with a local GraphQL
	// endpoint and the same token override production supports.
	env = append(env,
		"LINEAR_API_TOKEN=test-token",
		"RIG_LINEAR_GRAPHQL_ENDPOINT="+fakeLinearGraphQL(t),
	)

	// Fake gh: this rig's branch was never pushed, so it has no PR. Answering
	// "no pull requests found" lets `rig down`'s guardrail see nothing unmerged
	// and tear the fresh rig down (the guardrail's pass-with-no-PR path).
	ghNoPR := "#!/bin/sh\n" +
		"if [ \"$1\" = \"pr\" ] && [ \"$2\" = \"view\" ]; then\n" +
		"  echo 'no pull requests found for branch' >&2\n  exit 1\nfi\n" +
		"echo \"fake gh: unsupported invocation $*\" >&2\nexit 1\n"
	mustWriteExec(t, filepath.Join(bin, "gh"), ghNoPR)

	// tmux wrapper routes every call to a dedicated server socket so the
	// user's real tmux is untouched.
	tmuxWrap := fmt.Sprintf("#!/bin/sh\nexec %s -L rig-e2e \"$@\"\n", realTmux)
	mustWriteExec(t, filepath.Join(bin, "tmux"), tmuxWrap)

	// Fakes for the commands launched into the session panes. They just
	// hang so the panes stay open for our assertions; tmux would close a
	// pane whose command exits immediately.
	sleeper := "#!/bin/sh\nexec sleep infinity\n"
	mustWriteExec(t, filepath.Join(bin, "recto"), rectoStub)
	mustWriteExec(t, filepath.Join(bin, "claude"), sleeper)

	t.Cleanup(func() {
		_ = exec.Command(realTmux, "-L", "rig-e2e", "kill-server").Run()
	})

	// --- rig up --- with the color a project agent would hand over.
	upCmd := exec.Command(rigBin, "up", "FAKE-1", "--context", "start from the dial helper")
	upCmd.Dir = repoDir
	upCmd.Env = env
	if out, err := upCmd.CombinedOutput(); err != nil {
		t.Fatalf("rig up: %v\n%s", err, out)
	}

	basedir := filepath.Join(home, "workspaces", "fake-1-do-the-thing")
	if kick := string(mustReadFile(t, filepath.Join(basedir, "KICKOFF.md"))); !strings.Contains(kick, "# Kickoff: FAKE-1: ") || !strings.Contains(kick, "start from the dial helper") {
		t.Errorf("KICKOFF.md should carry the pickup context under the ticket's heading:\n%s", kick)
	}
	wantFiles := []string{
		basedir,
		filepath.Join(basedir, manifestName),
		filepath.Join(basedir, ".envrc"),
		// Agent-facing breadcrumbs, rendered from the manifest.
		filepath.Join(basedir, "CLAUDE.md"),
		filepath.Join(basedir, "AGENTS.md"),
		filepath.Join(basedir, ".agents", "rules", "rig.md"),
		filepath.Join(basedir, "fakerepo", ".jj"),
		// Colocated, so git and gh find the repo from inside the workspace.
		filepath.Join(basedir, "fakerepo", ".git"),
	}
	for _, p := range wantFiles {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("expected %s to exist after up: %v", p, err)
		}
	}
	// Repos without their own .envrc inherit the basedir's. Rig shouldn't add
	// generated files to the jj working copy just to trigger direnv.
	repoEnvrc := filepath.Join(basedir, "fakerepo", ".envrc")
	if _, err := os.Stat(repoEnvrc); !os.IsNotExist(err) {
		t.Errorf("expected rig not to create %s, got %v", repoEnvrc, err)
	}

	manifest, err := os.ReadFile(filepath.Join(basedir, manifestName))
	if err != nil {
		t.Fatalf("reading manifest: %v", err)
	}
	if !strings.Contains(string(manifest), `id    = "fake-1"`) {
		t.Errorf("manifest missing id:\n%s", manifest)
	}
	if !strings.Contains(string(manifest), `title = "do the thing"`) {
		t.Errorf("manifest missing title:\n%s", manifest)
	}
	if !strings.Contains(string(manifest), `created = "`) {
		t.Errorf("manifest missing created timestamp:\n%s", manifest)
	}
	if !strings.Contains(string(manifest), `fakerepo = "fakeowner/fakerepo"`) {
		t.Errorf("manifest missing repos mapping:\n%s", manifest)
	}
	if !strings.Contains(string(manifest), `fakerepo = ["fake/fake_1-do-the-thing"]`) {
		t.Errorf("manifest should record the non-linking Linear work branch:\n%s", manifest)
	}

	// Session named after the basedir, session-wizard full-path style.
	session := "~/workspaces/fake-1-do-the-thing"
	if err := exec.Command(realTmux, "-L", "rig-e2e", "has-session", "-t", session).Run(); err != nil {
		t.Errorf("expected tmux session %s: %v", session, err)
	}

	// One pane: the agent alone. Recto opens on demand with `rig recto`.
	panes := mustOutput(t, "", env, realTmux, "-u", "-L", "rig-e2e", "list-panes", "-t", session+":0", "-F", "#{pane_current_command}")
	paneLines := strings.Split(strings.TrimSpace(panes), "\n")
	if len(paneLines) != 1 {
		t.Errorf("expected the agent alone after up, got %d panes:\n%s", len(paneLines), panes)
	}

	// Workspace registered on source repo.
	wsList := mustOutput(t, repoDir, env, "jj", "workspace", "list")
	if !strings.Contains(wsList, "fake-1-fakerepo") {
		t.Errorf("workspace fake-1-fakerepo not registered:\n%s", wsList)
	}

	// --- rig up again (idempotent) --- naming a task whose rig already exists
	// switches to it instead of erroring on the basedir. Run from $HOME, not the
	// repo: it must short-circuit before any repo/tracker resolution (there's no
	// ghq stub here, so a fall-through to the create path would error on `ghq
	// list`), proving the existence check is both local and repo-independent.
	reUp := exec.Command(rigBin, "up", "FAKE-1", "--context", "late color")
	reUp.Dir = home
	reUp.Env = env
	if out, err := reUp.CombinedOutput(); err != nil {
		t.Fatalf("second rig up (idempotent): %v\n%s", err, out)
	} else if !strings.Contains(string(out), "already up") {
		t.Errorf("expected second up to switch to the existing rig, got:\n%s", out)
	} else if !strings.Contains(string(out), "rig dispatch FAKE-1") {
		// Context for a rig that already exists is dropped, and it has to say
		// so: a project agent must not believe it briefed an agent that never
		// heard a word.
		t.Errorf("re-up with context should warn and point at dispatch, got:\n%s", out)
	}
	if kick := string(mustReadFile(t, filepath.Join(basedir, "KICKOFF.md"))); strings.Contains(kick, "late color") {
		t.Errorf("re-up must not rewrite the kickoff:\n%s", kick)
	}
	// Still exactly one rig on disk — no duplicate basedir was minted.
	if entries, err := os.ReadDir(filepath.Join(home, "workspaces")); err != nil {
		t.Fatalf("reading workspaces: %v", err)
	} else if len(entries) != 1 {
		t.Errorf("expected 1 rig after re-up, got %d", len(entries))
	}

	// --- rig down --- run from inside basedir, the friendly path
	downCmd := exec.Command(rigBin, "down")
	downCmd.Dir = basedir
	downCmd.Env = env
	if out, err := downCmd.CombinedOutput(); err != nil {
		t.Fatalf("rig down: %v\n%s", err, out)
	}
	waitFor(t, 10*time.Second, "rig down to finish", func() bool {
		_, statErr := os.Stat(basedir)
		sessionGone := exec.Command(realTmux, "-L", "rig-e2e", "has-session", "-t", "="+session).Run() != nil
		return os.IsNotExist(statErr) && sessionGone
	})

	if _, err := os.Stat(basedir); err == nil {
		t.Errorf("basedir still exists after down")
	}
	if err := exec.Command(realTmux, "-L", "rig-e2e", "has-session", "-t", session).Run(); err == nil {
		t.Errorf("tmux session still exists after down")
	}
	wsList = mustOutput(t, repoDir, env, "jj", "workspace", "list")
	if strings.Contains(wsList, "fake-1-fakerepo") {
		t.Errorf("workspace not forgotten after down:\n%s", wsList)
	}
}

// TestReview exercises `rig review <pr-url>` end to end against a fake repo
// (already cloned under the ghq root) and fake gh/ghq, then checks `rig ls`
// reports the rig. A local bare origin publishes both the ordinary branch and
// GitHub's pull/N/head ref, keeping the fork-safe fetch path offline.
func TestReview(t *testing.T) {
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}

	home := canonicalTempDir(t)
	bin := filepath.Join(home, "bin")
	// ghq root == ~/src; the "already cloned" repo lives at the ghq path.
	repoDir := filepath.Join(home, "src", "github.com", "fakeowner", "fakerepo")
	origin := filepath.Join(home, "origin.git")
	seed := filepath.Join(home, "seed")
	rigBin := filepath.Join(home, "rig")

	mustMkdir(t, bin)
	mustMkdir(t, filepath.Dir(repoDir))
	mustMkdir(t, origin)

	build := exec.Command("go", "build", "-o", rigBin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	env := append(os.Environ(),
		"HOME="+home,
		// The developer's shell is usually inside tmux, and an inherited TMUX let
		// the binary under test ask the test server which session it is in and
		// be told the rig's own, so every in-session path (the down worker, the
		// park handoff) ran under test with nobody inside. Pin it out: the test
		// process is outside every session, and the binary should know it.
		"TMUX=",
		// Pin config the same way state is pinned below: an XDG_CONFIG_HOME
		// in the developer's shell, or a real `rig config agent`, must never
		// reach into a test rig and choose its agent.
		"XDG_CONFIG_HOME="+filepath.Join(home, "config"),
		"PATH="+bin+":"+os.Getenv("PATH"),
		"SHELL=/bin/sh",
		"HISTFILE=/dev/null",
	)
	env = append(env, hermeticGitVars()...)

	// Source repo with a main commit and a separate PR head published under the
	// same pull ref GitHub exposes for fork-safe review checkout.
	mustRun(t, origin, env, "git", "init", "-q", "--bare", "-b", "main")
	mustRun(t, home, env, "git", "clone", "-q", origin, seed)
	mustRun(t, seed, env, "git", "commit", "-q", "--allow-empty", "-m", "init")
	mustRun(t, seed, env, "git", "push", "-q", "origin", "main")
	mustRun(t, seed, env, "git", "checkout", "-q", "-b", "pr-branch")
	mustRun(t, seed, env, "git", "commit", "-q", "--allow-empty", "-m", "pr work")
	mustRun(t, seed, env, "git", "push", "-q", "origin", "pr-branch")
	mustRun(t, seed, env, "git", "push", "-q", "origin", "HEAD:refs/pull/42/head")
	mustRun(t, filepath.Dir(repoDir), env, "git", "clone", "-q", origin, repoDir)

	// Fake gh: `gh pr view` reports the head branch, title, and an author who
	// is NOT the current user, and `gh api user` names that current user — so
	// the authorship split routes this pickup to review, not authoring.
	ghScript := `#!/bin/sh
if [ "$1" = "pr" ] && [ "$2" = "view" ]; then
  cat <<JSON
{"headRefName":"pr-branch","title":"fix the thing","author":{"login":"someoneelse"}}
JSON
  exit 0
fi
if [ "$1" = "api" ] && [ "$2" = "user" ]; then
  echo "testuser"
  exit 0
fi
echo "fake gh: unsupported invocation $*" >&2
exit 1
`
	mustWriteExec(t, filepath.Join(bin, "gh"), ghScript)

	// Fake ghq: root prints ~/src; get is a no-op (repo already present).
	ghqScript := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"root\" ]; then echo %s; exit 0; fi\nexit 0\n", filepath.Join(home, "src"))
	mustWriteExec(t, filepath.Join(bin, "ghq"), ghqScript)

	tmuxWrap := fmt.Sprintf("#!/bin/sh\nexec %s -L rig-e2e-review \"$@\"\n", realTmux)
	mustWriteExec(t, filepath.Join(bin, "tmux"), tmuxWrap)

	mustWriteExec(t, filepath.Join(bin, "recto"), "#!/bin/sh\ncase $1 in pr|state) exit 0;; asks) echo '{\"asks\":[]}'; exit 0;; esac\nexec sleep infinity\n")
	mustWriteExec(t, filepath.Join(bin, "claude"), "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$HOME/claude.args\"\nexec sleep infinity\n")

	t.Cleanup(func() {
		_ = exec.Command(realTmux, "-L", "rig-e2e-review", "kill-server").Run()
	})

	// --- rig review <url> --- run from $HOME (not the repo); review resolves
	// the repo via ghq, not cwd.
	reviewCmd := exec.Command(rigBin, "review", "https://github.com/fakeowner/fakerepo/pull/42")
	reviewCmd.Dir = home
	reviewCmd.Env = env
	if out, err := reviewCmd.CombinedOutput(); err != nil {
		t.Fatalf("rig review: %v\n%s", err, out)
	}
	waitFor(t, 10*time.Second, "review agent to receive its prompt", func() bool {
		_, err := os.Stat(filepath.Join(home, "claude.args"))
		return err == nil
	})
	agentArgs := string(mustReadFile(t, filepath.Join(home, "claude.args")))
	if !strings.Contains(agentArgs, "/review-pr 42 (fix the thing).") {
		t.Errorf("review prompt did not carry the PR title:\n%s", agentArgs)
	}

	// Basedir slug derives from the PR title, not the branch name.
	basedir := filepath.Join(home, "workspaces", "pr-42-fix-the-thing")
	for _, p := range []string{
		basedir,
		filepath.Join(basedir, manifestName),
		filepath.Join(basedir, "fakerepo", ".jj"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("expected %s to exist after review: %v", p, err)
		}
	}

	manifest := string(mustReadFile(t, filepath.Join(basedir, manifestName)))
	if !strings.Contains(manifest, `id    = "pr-42"`) {
		t.Errorf("manifest missing id:\n%s", manifest)
	}
	if !strings.Contains(manifest, `title = "fix the thing"`) {
		t.Errorf("manifest missing title:\n%s", manifest)
	}
	if !strings.Contains(manifest, `[review_prs]`) ||
		!strings.Contains(manifest, `fakerepo = "https://github.com/fakeowner/fakerepo/pull/42"`) {
		t.Errorf("manifest missing review PR locator:\n%s", manifest)
	}
	if !strings.Contains(manifest, `fakerepo = "fakeowner/fakerepo"`) {
		t.Errorf("manifest missing repos mapping:\n%s", manifest)
	}

	// Session named after the basedir, session-wizard full-path style.
	session := "~/workspaces/pr-42-fix-the-thing"
	if err := exec.Command(realTmux, "-L", "rig-e2e-review", "has-session", "-t", session).Run(); err != nil {
		t.Errorf("expected tmux session %s: %v", session, err)
	}

	// The workspace should sit on the PR branch's commit, not main's.
	desc := mustOutput(t, filepath.Join(basedir, "fakerepo"), env, "jj", "log", "-r", "@-", "--no-graph", "-T", "description")
	if !strings.Contains(desc, "pr work") {
		t.Errorf("workspace not on PR branch; @- description was:\n%s", desc)
	}

	// --- rig ls --- should report the rig on stdout.
	lsOut := mustOutput(t, home, env, rigBin, "ls")
	if !strings.Contains(lsOut, "pr-42") || !strings.Contains(lsOut, "fix the thing") {
		t.Errorf("rig ls missing the review rig:\n%s", lsOut)
	}

	prURL := "https://github.com/fakeowner/fakerepo/pull/42"
	// The author force-pushes a replacement head. Only --refresh moves the
	// reserved pin and review workspace; it also asks the running Recto through
	// the public `recto pr` command to attach the new snapshot.
	mustRun(t, seed, env, "git", "commit", "-q", "--allow-empty", "-m", "refreshed pr work")
	mustRun(t, seed, env, "git", "push", "-q", "--force", "origin", "pr-branch")
	mustRun(t, seed, env, "git", "push", "-q", "--force", "origin", "HEAD:refs/pull/42/head")
	refreshOut := mustOutput(t, home, env, rigBin, "review", "--refresh", prURL)
	if !strings.Contains(refreshOut, "refreshed") {
		t.Errorf("explicit review refresh did not report the move:\n%s", refreshOut)
	}
	desc = mustOutput(t, filepath.Join(basedir, "fakerepo"), env,
		"jj", "log", "-r", "@-", "--no-graph", "-T", "description")
	if !strings.Contains(desc, "refreshed pr work") {
		t.Errorf("review workspace did not move on explicit refresh:\n%s", desc)
	}

	// Repeating review is a local resume, not an attempt to recreate the
	// basedir. An active rig switches; a parked one wakes at the same cwd.
	reviewAgain := mustOutput(t, home, env, rigBin, "review", prURL)
	if !strings.Contains(reviewAgain, "pr-42 already up") {
		t.Errorf("repeated review should resume the active rig:\n%s", reviewAgain)
	}

	mustOutput(t, basedir, env, rigBin, "park")
	wakeURL := mustOutput(t, home, env, rigBin, "wake", prURL)
	if !strings.Contains(wakeURL, "woke pr-42") {
		t.Errorf("wake by PR URL should wake the review rig:\n%s", wakeURL)
	}
	if m := string(mustReadFile(t, filepath.Join(basedir, manifestName))); strings.Contains(m, "parked = \"") {
		t.Errorf("manifest still parked after wake by URL:\n%s", m)
	}

	// Explicit wake is idempotent too: an already-awake URL switches rather
	// than failing just because the parked set is empty.
	wakeAgain := mustOutput(t, home, env, rigBin, "wake", prURL)
	if !strings.Contains(wakeAgain, "pr-42 already up") {
		t.Errorf("repeated wake should resume the active rig:\n%s", wakeAgain)
	}

	mustOutput(t, basedir, env, rigBin, "park")
	reviewParked := mustOutput(t, home, env, rigBin, "review", prURL)
	if !strings.Contains(reviewParked, "woke pr-42") {
		t.Errorf("repeated review should wake the parked rig:\n%s", reviewParked)
	}

	// --- rig down --force --- a review rig wraps someone else's still-open PR,
	// which the merge guardrail would (correctly) refuse to tear down; --force
	// is the reviewer's honest teardown, and exercises the override path.
	downCmd := exec.Command(rigBin, "down", "--force")
	downCmd.Dir = basedir
	downCmd.Env = env
	if out, err := downCmd.CombinedOutput(); err != nil {
		t.Fatalf("rig down --force: %v\n%s", err, out)
	}
	waitFor(t, 10*time.Second, "review rig down to finish", func() bool {
		_, err := os.Stat(basedir)
		return os.IsNotExist(err)
	})
	if _, err := os.Stat(basedir); err == nil {
		t.Errorf("basedir still exists after down")
	}
	bookmark := reviewBookmarkName("pr-42", "fakerepo")
	if revExists(repoDir, bookmark) {
		t.Errorf("review bookmark %s survived teardown", bookmark)
	}
}

// TestUpFromOwnPR exercises `rig up <pr-url>` where the PR is the current
// user's: the authorship split routes it to authoring, not review. Linear's PR
// attachment lookup lets the rig rebuild under the linked issue's id and path
// (mir-75, not pr-42) — the property that lets claude --resume find the sessions
// you built under `rig up MIR-75`. gh reports the author as the current user, so
// the rig comes out authoring (no kind=review) on the branch you'd keep pushing.
func TestUpFromOwnPR(t *testing.T) {
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}

	home := canonicalTempDir(t)
	bin := filepath.Join(home, "bin")
	repoDir := filepath.Join(home, "src", "github.com", "fakeowner", "fakerepo")
	rigBin := filepath.Join(home, "rig")

	mustMkdir(t, bin)
	mustMkdir(t, repoDir)

	build := exec.Command("go", "build", "-o", rigBin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	env := append(os.Environ(),
		"HOME="+home,
		// The developer's shell is usually inside tmux, and an inherited TMUX let
		// the binary under test ask the test server which session it is in and
		// be told the rig's own, so every in-session path (the down worker, the
		// park handoff) ran under test with nobody inside. Pin it out: the test
		// process is outside every session, and the binary should know it.
		"TMUX=",
		// Pin config the same way state is pinned below: an XDG_CONFIG_HOME
		// in the developer's shell, or a real `rig config agent`, must never
		// reach into a test rig and choose its agent.
		"XDG_CONFIG_HOME="+filepath.Join(home, "config"),
		"PATH="+bin+":"+os.Getenv("PATH"),
	)
	env = append(env, hermeticGitVars()...)
	env = append(env,
		"LINEAR_API_TOKEN=test-token",
		"RIG_LINEAR_GRAPHQL_ENDPOINT="+fakeLinearGraphQL(t),
	)

	// Source repo with a main commit and Rig's non-linking Linear work branch.
	// The canonical attachment lookup supplies identity; the reversible branch
	// token is its offline fallback.
	// resolveStartRev prefers branch@origin but falls back to the local branch,
	// which is what it finds here (no origin remote).
	mustRun(t, repoDir, env, "git", "init", "-q", "-b", "main")
	mustRun(t, repoDir, env, "git", "commit", "-q", "--allow-empty", "-m", "init")
	mustRun(t, repoDir, env, "git", "checkout", "-q", "-b", "phinze/mir_75-fix-the-thing")
	mustRun(t, repoDir, env, "git", "commit", "-q", "--allow-empty", "-m", "pr work")
	mustRun(t, repoDir, env, "git", "checkout", "-q", "main")

	// Fake gh: the PR's author IS the current user, so authorship routes to
	// authoring. `gh api user` names that same login.
	ghScript := `#!/bin/sh
if [ "$1" = "pr" ] && [ "$2" = "view" ]; then
  cat <<JSON
{"headRefName":"phinze/mir_75-fix-the-thing","title":"fix the thing","author":{"login":"testuser"}}
JSON
  exit 0
fi
if [ "$1" = "api" ] && [ "$2" = "user" ]; then
  echo "testuser"
  exit 0
fi
echo "fake gh: unsupported invocation $*" >&2
exit 1
`
	mustWriteExec(t, filepath.Join(bin, "gh"), ghScript)

	ghqScript := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"root\" ]; then echo %s; exit 0; fi\nexit 0\n", filepath.Join(home, "src"))
	mustWriteExec(t, filepath.Join(bin, "ghq"), ghqScript)

	tmuxWrap := fmt.Sprintf("#!/bin/sh\nexec %s -L rig-e2e-up-pr \"$@\"\n", realTmux)
	mustWriteExec(t, filepath.Join(bin, "tmux"), tmuxWrap)

	sleeper := "#!/bin/sh\nexec sleep infinity\n"
	mustWriteExec(t, filepath.Join(bin, "recto"), rectoStub)
	mustWriteExec(t, filepath.Join(bin, "claude"), sleeper)

	t.Cleanup(func() {
		_ = exec.Command(realTmux, "-L", "rig-e2e-up-pr", "kill-server").Run()
	})

	// --- rig up <url> --- run from $HOME; up resolves the repo from the PR.
	upCmd := exec.Command(rigBin, "up", "https://github.com/fakeowner/fakerepo/pull/42")
	upCmd.Dir = home
	upCmd.Env = env
	if out, err := upCmd.CombinedOutput(); err != nil {
		t.Fatalf("rig up <own-pr>: %v\n%s", err, out)
	}

	// Identity comes from Linear, not the PR number: the rig rebuilds at the
	// issue's path (mir-75-fix-the-thing), where `rig up MIR-75` would have built
	// it, so claude --resume can find the earlier sessions.
	basedir := filepath.Join(home, "workspaces", "mir-75-fix-the-thing")
	manifest := string(mustReadFile(t, filepath.Join(basedir, manifestName)))
	if !strings.Contains(manifest, `id    = "mir-75"`) {
		t.Errorf("manifest id should be the issue id, not pr-42:\n%s", manifest)
	}
	// The whole point: this is authoring, not review, so kind must be unset.
	if strings.Contains(manifest, `kind  = "review"`) {
		t.Errorf("own-PR pickup should be authoring, but manifest is kind=review:\n%s", manifest)
	}
	// The branch is recorded so pr/ls/reap resolve this rig's own PR.
	if !strings.Contains(manifest, `fakerepo = ["phinze/mir_75-fix-the-thing"]`) {
		t.Errorf("manifest missing branch record:\n%s", manifest)
	}

	// Workspace sits on the PR branch commit, ready to keep pushing.
	desc := mustOutput(t, filepath.Join(basedir, "fakerepo"), env, "jj", "log", "-r", "@-", "--no-graph", "-T", "description")
	if !strings.Contains(desc, "pr work") {
		t.Errorf("workspace not on PR branch; @- description was:\n%s", desc)
	}

	// Idempotent: a second `rig up` on the same PR switches instead of erroring.
	reUp := exec.Command(rigBin, "up", "https://github.com/fakeowner/fakerepo/pull/42")
	reUp.Dir = home
	reUp.Env = env
	if out, err := reUp.CombinedOutput(); err != nil {
		t.Fatalf("second rig up <own-pr>: %v\n%s", err, out)
	} else if !strings.Contains(string(out), "already up") {
		t.Errorf("expected second up to switch to the existing rig, got:\n%s", out)
	}

	// Tear down so the temp HOME cleans up (the live session and workspace
	// otherwise keep the dir busy). --force because this authoring rig's PR
	// hasn't merged, which the guardrail would rightly block.
	downCmd := exec.Command(rigBin, "down", "--force")
	downCmd.Dir = basedir
	downCmd.Env = env
	if out, err := downCmd.CombinedOutput(); err != nil {
		t.Fatalf("rig down --force: %v\n%s", err, out)
	}
	waitFor(t, 10*time.Second, "own-PR rig down to finish", func() bool {
		_, err := os.Stat(basedir)
		return os.IsNotExist(err)
	})
}

// TestReap pins reap's contract: it is a janitor, not an executioner. The rig it
// builds has nothing off trunk, no WIP, and no PR on record, which is also the
// shape of a rig whose entire value is its agent conversation. Reap must leave
// it standing at any age, and must have no idle knob to judge it by.
func TestReap(t *testing.T) {
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}

	home := canonicalTempDir(t)
	bin := filepath.Join(home, "bin")
	repoDir := filepath.Join(home, "src", "github.com", "fakeowner", "fakerepo")
	rigBin := filepath.Join(home, "rig")

	mustMkdir(t, bin)
	mustMkdir(t, repoDir)

	build := exec.Command("go", "build", "-o", rigBin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	env := append(os.Environ(),
		"HOME="+home,
		// The developer's shell is usually inside tmux, and an inherited TMUX let
		// the binary under test ask the test server which session it is in and
		// be told the rig's own, so every in-session path (the down worker, the
		// park handoff) ran under test with nobody inside. Pin it out: the test
		// process is outside every session, and the binary should know it.
		"TMUX=",
		// Pin config the same way state is pinned below: an XDG_CONFIG_HOME
		// in the developer's shell, or a real `rig config agent`, must never
		// reach into a test rig and choose its agent.
		"XDG_CONFIG_HOME="+filepath.Join(home, "config"),
		"PATH="+bin+":"+os.Getenv("PATH"),
		"SHELL=/bin/sh",
		"HISTFILE=/dev/null",
	)
	env = append(env, hermeticGitVars()...)

	mustRun(t, repoDir, env, "git", "init", "-q", "-b", "main")
	mustRun(t, repoDir, env, "git", "commit", "-q", "--allow-empty", "-m", "init")
	mustRun(t, repoDir, env, "jj", "git", "init", "--colocate")
	mustRun(t, repoDir, env, "jj", "config", "set", "--repo", `revset-aliases."trunk()"`, "main")

	env = append(env,
		"LINEAR_API_TOKEN=test-token",
		"RIG_LINEAR_GRAPHQL_ENDPOINT="+fakeLinearGraphQL(t),
	)
	ghNoPR := "#!/bin/sh\n" +
		"if [ \"$1\" = \"pr\" ] && [ \"$2\" = \"view\" ]; then\n" +
		"  echo 'no pull requests found for branch' >&2\n  exit 1\nfi\n" +
		"echo \"fake gh: unsupported invocation $*\" >&2\nexit 1\n"
	mustWriteExec(t, filepath.Join(bin, "gh"), ghNoPR)

	tmuxWrap := fmt.Sprintf("#!/bin/sh\nexec %s -L rig-e2e-reap \"$@\"\n", realTmux)
	mustWriteExec(t, filepath.Join(bin, "tmux"), tmuxWrap)

	sleeper := "#!/bin/sh\nexec sleep infinity\n"
	mustWriteExec(t, filepath.Join(bin, "recto"), rectoStub)
	mustWriteExec(t, filepath.Join(bin, "claude"), sleeper)

	t.Cleanup(func() {
		_ = exec.Command(realTmux, "-L", "rig-e2e-reap", "kill-server").Run()
	})

	upCmd := exec.Command(rigBin, "up", "FAKE-1")
	upCmd.Dir = repoDir
	upCmd.Env = env
	if out, err := upCmd.CombinedOutput(); err != nil {
		t.Fatalf("rig up: %v\n%s", err, out)
	}
	basedir := filepath.Join(home, "workspaces", "fake-1-do-the-thing")

	// Backdate the manifest well past the window the old judge used, so this
	// asserts "reap does not collect rigs" rather than "the rig was too young".
	manifestPath := filepath.Join(basedir, manifestName)
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour).Format(time.RFC3339)
	rewritten := regexp.MustCompile(`(?m)^created = .*$`).ReplaceAllString(string(raw), `created = "`+old+`"`)
	if rewritten == string(raw) {
		t.Fatalf("could not backdate manifest, no created line in:\n%s", raw)
	}
	if err := os.WriteFile(manifestPath, []byte(rewritten), 0o644); err != nil {
		t.Fatal(err)
	}

	// A month-old rig with a clean tree and no PR: the old pass took this one.
	out := mustOutput(t, home, env, rigBin, "reap")
	if !strings.Contains(out, "runtime cleanup complete") {
		t.Errorf("expected reap to report runtime cleanup:\n%s", out)
	}
	if strings.Contains(out, "reaped") || strings.Contains(out, "would reap") {
		t.Errorf("reap still claims deletion authority:\n%s", out)
	}
	if _, err := os.Stat(basedir); err != nil {
		t.Errorf("reap deleted a rig it no longer has authority over: %v", err)
	}
	if err := exec.Command(realTmux, "-L", "rig-e2e-reap", "has-session", "-t", "~/workspaces/fake-1-do-the-thing").Run(); err != nil {
		t.Errorf("reap killed a live rig's session")
	}
	wsList := mustOutput(t, repoDir, env, "jj", "workspace", "list")
	if !strings.Contains(wsList, "fake-1-fakerepo") {
		t.Errorf("reap forgot a live rig's workspace:\n%s", wsList)
	}

	// The idle knob was the judge's only dial. It should be gone outright, not
	// quietly defaulted, so a stale unit passing it fails loudly instead of
	// looking like it still works.
	stale := exec.Command(rigBin, "reap", "--max-idle", "0")
	stale.Env = env
	if out, err := stale.CombinedOutput(); err == nil {
		t.Errorf("--max-idle still accepted:\n%s", out)
	}

	// --runtime-only survives as a no-op so deployed timers keep working
	// across a binary that updates before its unit does.
	out = mustOutput(t, home, env, rigBin, "reap", "--runtime-only")
	if !strings.Contains(out, "runtime cleanup complete") {
		t.Errorf("--runtime-only should still run the janitor:\n%s", out)
	}
}

// TestParkWake walks a rig through park → ls → switch → wake: parking kills the
// session and marks the manifest, ls still shows it (as parked), switch no
// longer offers it, and wake clears the mark and stands the session back up at
// the same basedir.
func TestParkWake(t *testing.T) {
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}

	home := canonicalTempDir(t)
	bin := filepath.Join(home, "bin")
	repoDir := filepath.Join(home, "src", "github.com", "fakeowner", "fakerepo")
	rigBin := filepath.Join(home, "rig")
	agentMarker := filepath.Join(home, "claude.args")

	mustMkdir(t, bin)
	mustMkdir(t, repoDir)

	if out, err := exec.Command("go", "build", "-o", rigBin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	env := append(os.Environ(),
		"HOME="+home,
		// The developer's shell is usually inside tmux, and an inherited TMUX let
		// the binary under test ask the test server which session it is in and
		// be told the rig's own, so every in-session path (the down worker, the
		// park handoff) ran under test with nobody inside. Pin it out: the test
		// process is outside every session, and the binary should know it.
		"TMUX=",
		// Pin config the same way state is pinned below: an XDG_CONFIG_HOME
		// in the developer's shell, or a real `rig config agent`, must never
		// reach into a test rig and choose its agent.
		"XDG_CONFIG_HOME="+filepath.Join(home, "config"),
		"PATH="+bin+":"+os.Getenv("PATH"),
		"SHELL=/bin/sh",
		"HISTFILE=/dev/null",
	)
	env = append(env, hermeticGitVars()...)

	mustRun(t, repoDir, env, "git", "init", "-q", "-b", "main")
	mustRun(t, repoDir, env, "git", "commit", "-q", "--allow-empty", "-m", "init")
	mustRun(t, repoDir, env, "jj", "git", "init", "--colocate")
	mustRun(t, repoDir, env, "jj", "config", "set", "--repo", `revset-aliases."trunk()"`, "main")

	env = append(env,
		"LINEAR_API_TOKEN=test-token",
		"RIG_LINEAR_GRAPHQL_ENDPOINT="+fakeLinearGraphQL(t),
	)

	socket := "rig-e2e-parkwake"
	tmuxWrap := fmt.Sprintf("#!/bin/sh\nexec %s -L %s \"$@\"\n", realTmux, socket)
	mustWriteExec(t, filepath.Join(bin, "tmux"), tmuxWrap)

	mustWriteExec(t, filepath.Join(bin, "recto"), rectoStub)
	// The agent has to look like one to the board: a script reads as `sh` in
	// its pane, the same as the shell a dead agent leaves. So the stub records
	// its args and then becomes a process named as Nix names the real binary.
	// It's compiled here because a symlink to sleep won't do: coreutils is
	// often one multicall binary that refuses to run under another name.
	agentSrc := filepath.Join(home, "fakeagent")
	mustMkdir(t, agentSrc)
	if err := os.WriteFile(filepath.Join(agentSrc, "main.go"), []byte("package main\n\nimport \"time\"\n\nfunc main() { time.Sleep(time.Duration(1<<62)) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentSrc, "go.mod"), []byte("module fakeagent\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", filepath.Join(bin, ".claude-wrapped"), ".")
	build.Dir = agentSrc
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building fake agent: %v\n%s", err, out)
	}
	claude := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %s\nexec %s\n", shellQuote(agentMarker), shellQuote(filepath.Join(bin, ".claude-wrapped")))
	mustWriteExec(t, filepath.Join(bin, "claude"), claude)

	t.Cleanup(func() {
		_ = exec.Command(realTmux, "-L", socket, "kill-server").Run()
	})

	upCmd := exec.Command(rigBin, "up", "FAKE-1")
	upCmd.Dir = repoDir
	upCmd.Env = env
	if out, err := upCmd.CombinedOutput(); err != nil {
		t.Fatalf("rig up: %v\n%s", err, out)
	}
	basedir := filepath.Join(home, "workspaces", "fake-1-do-the-thing")
	session := "~/workspaces/fake-1-do-the-thing"

	hasSession := func() bool {
		return exec.Command(realTmux, "-L", socket, "has-session", "-t", session).Run() == nil
	}
	if !hasSession() {
		t.Fatal("expected a session after up")
	}
	workspace := filepath.Join(basedir, "fakerepo")
	projectDir := filepath.Join(home, ".claude", "projects", claudeProjectDirName(workspace))
	mustMkdir(t, projectDir)
	if err := os.WriteFile(filepath.Join(projectDir, "resume-me.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// --- rig park --- from inside the basedir.
	parkOut := mustOutput(t, basedir, env, rigBin, "park")
	if !strings.Contains(parkOut, "parked fake-1") {
		t.Errorf("park output missing confirmation:\n%s", parkOut)
	}
	if m := string(mustReadFile(t, filepath.Join(basedir, manifestName))); !strings.Contains(m, "parked = \"") ||
		!strings.Contains(m, `session_id = "resume-me"`) {
		t.Errorf("manifest missing parked runtime hints:\n%s", m)
	}
	if hasSession() {
		t.Error("expected park to kill the session")
	}

	// ls still lists the rig, now marked parked.
	lsOut := mustOutput(t, home, env, rigBin, "ls")
	if !strings.Contains(lsOut, "fake-1") || !strings.Contains(lsOut, "parked") {
		t.Errorf("ls should show the parked rig:\n%s", lsOut)
	}

	// switch no longer offers it — the only rig is parked, so there's nothing
	// to switch to.
	switchCmd := exec.Command(rigBin, "switch")
	switchCmd.Dir = home
	switchCmd.Env = env
	if out, err := switchCmd.CombinedOutput(); err == nil {
		t.Errorf("expected switch to skip the parked rig, got:\n%s", out)
	} else if !strings.Contains(string(out), "no other rigs in flight") {
		t.Errorf("expected 'no other rigs in flight', got:\n%s", out)
	}

	// --- rig wake --- clears the mark and rebuilds the session at the same path.
	wakeOut := mustOutput(t, home, env, rigBin, "wake", "FAKE-1")
	if !strings.Contains(wakeOut, "woke fake-1") {
		t.Errorf("wake output missing confirmation:\n%s", wakeOut)
	}
	if m := string(mustReadFile(t, filepath.Join(basedir, manifestName))); strings.Contains(m, "parked = \"") {
		t.Errorf("manifest still parked after wake:\n%s", m)
	}
	if !hasSession() {
		t.Error("expected wake to stand the session back up")
	}
	waitFor(t, 3*time.Second, "woken agent resume", func() bool {
		raw, _ := os.ReadFile(agentMarker)
		return strings.Contains(string(raw), "--resume resume-me")
	})

	// Wake rebuilds the same repo-rooted layout as creation (the agent alone,
	// for an authoring rig), not the old bare shell at the rig root. The
	// metadata is part of the contract: recto relies on it when promoting repos
	// later.
	layout, err := exec.Command(realTmux, "-u", "-L", socket, "list-panes", "-s", "-t", session, "-F",
		"#{window_name}\t#{pane_current_path}\t#{@rig-window-role}\t#{@rig-pane-role}\t#{@rig-pane-repo}").CombinedOutput()
	if err != nil {
		t.Fatalf("reading wake layout: %v\n%s", err, layout)
	}
	lines := strings.Split(strings.TrimSpace(string(layout)), "\n")
	if len(lines) != 1 {
		t.Fatalf("wake layout has %d panes, want the agent alone:\n%s", len(lines), layout)
	}
	for _, line := range lines {
		if !strings.Contains(line, "main/fakerepo\t"+workspace+"\tmain\t") || !strings.HasSuffix(line, "\tfakerepo") {
			t.Errorf("wake pane lacks canonical repo layout metadata: %s", line)
		}
	}

	// If only the agent exits, `rig resume` repairs that half-live runtime in
	// place and chooses the manifest's agent without another flag or picker.
	agentPaneOut, err := exec.Command(realTmux, "-u", "-L", socket, "list-panes", "-s", "-t", session, "-F",
		"#{pane_id}\t#{@rig-pane-role}").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	agentPane := ""
	for line := range strings.SplitSeq(strings.TrimSpace(string(agentPaneOut)), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) == 2 && fields[1] == rigPaneAgent {
			agentPane = fields[0]
		}
	}
	if agentPane == "" {
		t.Fatal("wake layout has no marked agent pane")
	}
	mustRun(t, home, env, realTmux, "-L", socket, "send-keys", "-t", agentPane, "C-c")
	waitFor(t, 3*time.Second, "agent returning to its shell", func() bool {
		out, _ := exec.Command(realTmux, "-L", socket, "display-message", "-p", "-t", agentPane, "#{pane_current_command}").Output()
		return isShellCommand(strings.TrimSpace(string(out)))
	})
	// Exercise the real muscle-memory path: type `rig resume` into the shell
	// that replaced the agent, rather than invoking it from a separate process.
	mustRun(t, home, env, realTmux, "-L", socket, "send-keys", "-t", agentPane, shellQuote(rigBin)+" resume", "Enter")
	waitFor(t, 3*time.Second, "explicit agent resume", func() bool {
		raw, _ := os.ReadFile(agentMarker)
		return strings.Count(string(raw), "--resume resume-me") >= 2
	})

	// A server bounce leaves the session up with a bare shell in the agent
	// seat. The board has to say so rather than guess from the transcript,
	// and `resume --all` has to bring the agent back with nobody attached.
	waitFor(t, 3*time.Second, "resumed agent in its seat", func() bool {
		out, _ := exec.Command(realTmux, "-L", socket, "display-message", "-p", "-t", agentPane, "#{pane_current_command}").Output()
		return !isShellCommand(strings.TrimSpace(string(out)))
	})
	mustRun(t, home, env, realTmux, "-L", socket, "send-keys", "-t", agentPane, "C-c")
	waitFor(t, 3*time.Second, "agent returning to its shell again", func() bool {
		out, _ := exec.Command(realTmux, "-L", socket, "display-message", "-p", "-t", agentPane, "#{pane_current_command}").Output()
		return isShellCommand(strings.TrimSpace(string(out)))
	})
	var board struct {
		Rigs []struct {
			ID          string `json:"id"`
			State       string `json:"state"`
			Agent       string `json:"agent"`
			SessionLive bool   `json:"session_live"`
		} `json:"rigs"`
	}
	if err := json.Unmarshal([]byte(mustOutput(t, home, env, rigBin, "ls", "--format=json")), &board); err != nil {
		t.Fatal(err)
	}
	if len(board.Rigs) != 1 || board.Rigs[0].Agent != agentNone || board.Rigs[0].State != "stopped" || !board.Rigs[0].SessionLive {
		t.Errorf("board after the agent died = %+v, want one live session with agent none, state stopped", board.Rigs)
	}
	if out := mustOutput(t, home, env, rigBin, "resume", "--all", "--dry-run"); !strings.Contains(out, "session up, no agent") {
		t.Errorf("resume --all --dry-run should list the rig:\n%s", out)
	}
	allCmd := exec.Command(rigBin, "resume", "--all")
	allCmd.Dir = home
	allCmd.Env = env
	allCmd.Stdin = nil // no tty, as from a script or an agent's shell
	out, err := allCmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "resumed") {
		t.Fatalf("resume --all: %v\n%s", err, out)
	}
	if raw, _ := os.ReadFile(agentMarker); strings.Count(string(raw), "--resume resume-me") < 3 {
		t.Errorf("resume --all did not relaunch the recorded conversation:\n%s", raw)
	}
	if out := mustOutput(t, home, env, rigBin, "resume", "--all"); !strings.Contains(out, "every rig that should have an agent has one") {
		t.Errorf("second resume --all should find nothing to do:\n%s", out)
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return b
}

func waitFor(t *testing.T, timeout time.Duration, description string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ready() {
		if !time.Now().Before(deadline) {
			t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// canonicalTempDir is t.TempDir with symlinks resolved. On macOS the temp root
// lives under /var or /tmp, both symlinks into /private, and tmux and agents
// report their cwd by the physical path. A real HOME has no such split, so
// tests that compare paths against what tmux reports start from this.
func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWriteExec(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustRun(t *testing.T, dir string, env []string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

// rectoStub stands in for recto in a pane: it hangs so the pane stays open, but
// answers `recto asks` with none, since every board read asks it, and `recto
// state forget` at once, since teardown runs that inline and would otherwise
// wait on the pane command forever.
const rectoStub = "#!/bin/sh\nif [ \"$1\" = asks ]; then echo '{\"asks\":[]}'; exit 0; fi\nif [ \"$1\" = state ]; then exit 0; fi\nexec sleep infinity\n"

func mustOutput(t *testing.T, dir string, env []string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

// TestDownLeavesRecoverableTombstone is the round trip that justifies the
// tombstone existing at all: tear a rig down, then bring it back and land in
// the same conversation. It plants a claude session file first, because the
// agent stores key on cwd and the whole point is that teardown captures the
// session id at the one moment it's still resolvable.
func TestDownLeavesRecoverableTombstone(t *testing.T) {
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}

	home := canonicalTempDir(t)
	bin := filepath.Join(home, "bin")
	repoDir := filepath.Join(home, "src", "github.com", "fakeowner", "fakerepo")
	rigBin := filepath.Join(home, "rig")

	mustMkdir(t, bin)
	mustMkdir(t, repoDir)

	if out, err := exec.Command("go", "build", "-o", rigBin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	env := append(os.Environ(),
		"HOME="+home,
		// The developer's shell is usually inside tmux, and an inherited TMUX let
		// the binary under test ask the test server which session it is in and
		// be told the rig's own, so every in-session path (the down worker, the
		// park handoff) ran under test with nobody inside. Pin it out: the test
		// process is outside every session, and the binary should know it.
		"TMUX=",
		// Pin config the same way state is pinned below: an XDG_CONFIG_HOME
		// in the developer's shell, or a real `rig config agent`, must never
		// reach into a test rig and choose its agent.
		"XDG_CONFIG_HOME="+filepath.Join(home, "config"),
		"PATH="+bin+":"+os.Getenv("PATH"),
		"SHELL=/bin/sh",
		"HISTFILE=/dev/null",
		// The fixture below plants a Claude session for resurrection. Do not let
		// the developer's own RIG_AGENT turn this into a Codex-owned rig.
		"RIG_AGENT=claude",
		// Pin state explicitly so a set XDG_STATE_HOME in the developer's shell
		// can never route test tombstones into the real store.
		"XDG_STATE_HOME="+filepath.Join(home, "state"),
	)
	env = append(env, hermeticGitVars()...)

	mustRun(t, repoDir, env, "git", "init", "-q", "-b", "main")
	mustRun(t, repoDir, env, "git", "commit", "-q", "--allow-empty", "-m", "init")
	mustRun(t, repoDir, env, "jj", "git", "init", "--colocate")
	mustRun(t, repoDir, env, "jj", "config", "set", "--repo", `revset-aliases."trunk()"`, "main")

	env = append(env,
		"LINEAR_API_TOKEN=test-token",
		"RIG_LINEAR_GRAPHQL_ENDPOINT="+fakeLinearGraphQL(t),
	)
	mustWriteExec(t, filepath.Join(bin, "gh"), "#!/bin/sh\n"+
		"if [ \"$1\" = \"pr\" ] && [ \"$2\" = \"view\" ]; then\n"+
		"  echo 'no pull requests found for branch' >&2\n  exit 1\nfi\nexit 1\n")
	mustWriteExec(t, filepath.Join(bin, "tmux"),
		fmt.Sprintf("#!/bin/sh\nexec %s -L rig-e2e-tomb \"$@\"\n", realTmux))
	sleeper := "#!/bin/sh\nexec sleep infinity\n"
	mustWriteExec(t, filepath.Join(bin, "recto"), rectoStub)
	mustWriteExec(t, filepath.Join(bin, "claude"), sleeper)

	t.Cleanup(func() {
		_ = exec.Command(realTmux, "-L", "rig-e2e-tomb", "kill-server").Run()
	})

	upCmd := exec.Command(rigBin, "up", "FAKE-1")
	upCmd.Dir = repoDir
	upCmd.Env = env
	if out, err := upCmd.CombinedOutput(); err != nil {
		t.Fatalf("rig up: %v\n%s", err, out)
	}
	basedir := filepath.Join(home, "workspaces", "fake-1-do-the-thing")

	// The conversation this rig is "carrying". Claude names session files by
	// uuid, and that name is the id `--resume` takes.
	const sessionID = "11111111-2222-3333-4444-555555555555"
	projDir := filepath.Join(home, ".claude", "projects",
		claudeProjectDirName(filepath.Join(basedir, "fakerepo")))
	mustMkdir(t, projDir)
	if err := os.WriteFile(filepath.Join(projDir, sessionID+".jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	downCmd := exec.Command(rigBin, "down")
	downCmd.Dir = basedir
	downCmd.Env = env
	if out, err := downCmd.CombinedOutput(); err != nil {
		t.Fatalf("rig down: %v\n%s", err, out)
	}
	waitFor(t, 10*time.Second, "rig down to finish", func() bool {
		_, statErr := os.Stat(basedir)
		return os.IsNotExist(statErr)
	})

	// History should offer it back, and mark it as having a live session.
	hist := mustOutput(t, home, env, rigBin, "history")
	if !strings.Contains(hist, "fake-1") {
		t.Fatalf("torn-down rig missing from history:\n%s", hist)
	}
	if !strings.Contains(hist, "↺") {
		t.Errorf("history should mark the rig recoverable:\n%s", hist)
	}

	res := exec.Command(rigBin, "resurrect", "fake-1")
	res.Dir = home
	res.Env = env
	out, err := res.CombinedOutput()
	if err != nil {
		t.Fatalf("rig resurrect: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), sessionID) {
		t.Errorf("resurrect should report the session it resumed:\n%s", out)
	}

	if _, err := os.Stat(filepath.Join(basedir, manifestName)); err != nil {
		t.Errorf("resurrected rig has no manifest: %v", err)
	}
	if _, err := os.Stat(filepath.Join(basedir, "fakerepo", ".jj")); err != nil {
		t.Errorf("resurrected rig did not get its workspace back: %v", err)
	}
	wsList := mustOutput(t, repoDir, env, "jj", "workspace", "list")
	if !strings.Contains(wsList, "fake-1-fakerepo") {
		t.Errorf("workspace not re-registered after resurrect:\n%s", wsList)
	}
}

// TestUpFinishesHalfBuiltRig covers the hole that made an interrupted create
// permanent. createBasedir writes the manifest before addRepoWorkspace does the
// fetch and `jj workspace add`, so a ^C in that window left a rig that listed,
// matched by id, and could neither be entered nor finished: `up` claimed the id,
// handed off to activateRig, and died in ensureRigRuntime with "no available
// repo workspace", forever. Re-running the same command has to complete it.
//
// It finishes from $HOME rather than the checkout on purpose. There is no cwd
// repo to fall back on there, so the repo can only come from what the
// interrupted create recorded, which is the half of the fix that keeps the retry
// from re-asking a question you already answered.
func TestUpFinishesHalfBuiltRig(t *testing.T) {
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}

	home := canonicalTempDir(t)
	bin := filepath.Join(home, "bin")
	repoDir := filepath.Join(home, "src", "github.com", "fakeowner", "fakerepo")
	rigBin := filepath.Join(home, "rig")

	mustMkdir(t, bin)
	mustMkdir(t, repoDir)

	build := exec.Command("go", "build", "-o", rigBin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	env := append(os.Environ(),
		"HOME="+home,
		// The developer's shell is usually inside tmux, and an inherited TMUX let
		// the binary under test ask the test server which session it is in and
		// be told the rig's own, so every in-session path (the down worker, the
		// park handoff) ran under test with nobody inside. Pin it out: the test
		// process is outside every session, and the binary should know it.
		"TMUX=",
		"XDG_CONFIG_HOME="+filepath.Join(home, "config"),
		"PATH="+bin+":"+os.Getenv("PATH"),
	)
	env = append(env, hermeticGitVars()...)

	mustRun(t, repoDir, env, "git", "init", "-q", "-b", "main")
	mustRun(t, repoDir, env, "git", "commit", "-q", "--allow-empty", "-m", "init")
	mustRun(t, repoDir, env, "jj", "git", "init", "--colocate")
	mustRun(t, repoDir, env, "jj", "config", "set", "--repo", `revset-aliases."trunk()"`, "main")

	env = append(env,
		"LINEAR_API_TOKEN=test-token",
		"RIG_LINEAR_GRAPHQL_ENDPOINT="+fakeLinearGraphQL(t),
	)

	// The recorded repo is resolved through the same ghq path --repo uses, so
	// point ghq at the fixture checkout rather than letting it try to clone.
	mustWriteExec(t, filepath.Join(bin, "ghq"), fmt.Sprintf(
		"#!/bin/sh\nif [ \"$1\" = root ]; then echo %s/src; exit 0; fi\n"+
			"echo \"fake ghq: unsupported invocation $*\" >&2\nexit 1\n", home))

	// Answering "no PR" lets the teardown at the end see nothing unmerged.
	mustWriteExec(t, filepath.Join(bin, "gh"), "#!/bin/sh\n"+
		"if [ \"$1\" = \"pr\" ] && [ \"$2\" = \"view\" ]; then\n"+
		"  echo 'no pull requests found for branch' >&2\n  exit 1\nfi\n"+
		"echo \"fake gh: unsupported invocation $*\" >&2\nexit 1\n")

	tmuxWrap := fmt.Sprintf("#!/bin/sh\nexec %s -L rig-e2e-half \"$@\"\n", realTmux)
	mustWriteExec(t, filepath.Join(bin, "tmux"), tmuxWrap)
	sleeper := "#!/bin/sh\nexec sleep infinity\n"
	mustWriteExec(t, filepath.Join(bin, "recto"), rectoStub)
	mustWriteExec(t, filepath.Join(bin, "claude"), sleeper)

	t.Cleanup(func() {
		_ = exec.Command(realTmux, "-L", "rig-e2e-half", "kill-server").Run()
	})

	// Exactly what an interrupted `rig up FAKE-1` leaves behind: createBasedir's
	// manifest, and nothing at all from addRepoWorkspace.
	basedir := filepath.Join(home, "workspaces", "fake-1-do-the-thing")
	mustMkdir(t, filepath.Join(basedir, ".rig"))
	half := "id    = \"fake-1\"\n" +
		"title = \"do the thing\"\n" +
		"tracker = \"linear\"\n" +
		"tracker_id = \"FAKE-1\"\n" +
		"main_repo = \"fakerepo\"\n" +
		"building_repo = \"fakeowner/fakerepo\"\n" +
		"created = \"2026-01-01T00:00:00Z\"\n"
	if err := os.WriteFile(filepath.Join(basedir, manifestName), []byte(half), 0o644); err != nil {
		t.Fatal(err)
	}

	upCmd := exec.Command(rigBin, "up", "FAKE-1")
	upCmd.Dir = home
	upCmd.Env = env
	out, err := upCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("up on a half-built rig should finish it, not fail: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "half-built") {
		t.Errorf("expected up to say it was finishing a half-built rig:\n%s", out)
	}
	if !strings.Contains(string(out), "fakeowner/fakerepo") {
		t.Errorf("expected up to name the repo it reused rather than re-asking:\n%s", out)
	}

	if _, err := os.Stat(filepath.Join(basedir, "fakerepo", ".jj")); err != nil {
		t.Errorf("expected the workspace to exist after finishing: %v", err)
	}
	blob, err := os.ReadFile(filepath.Join(basedir, manifestName))
	if err != nil {
		t.Fatalf("reading manifest: %v", err)
	}
	if !strings.Contains(string(blob), `fakerepo = "fakeowner/fakerepo"`) {
		t.Errorf("manifest missing repos mapping after finishing:\n%s", blob)
	}
	// Cleared, or the finished rig would go on advertising itself as wreckage
	// and every board would keep flagging it.
	if strings.Contains(string(blob), "building_repo") {
		t.Errorf("building_repo should be cleared once the workspace exists:\n%s", blob)
	}
	// The task started when the first `up` ran; finishing it is not a new rig.
	if !strings.Contains(string(blob), `created = "2026-01-01T00:00:00Z"`) {
		t.Errorf("finishing a rig should preserve its original created time:\n%s", blob)
	}

	session := "~/workspaces/fake-1-do-the-thing"
	if err := exec.Command(realTmux, "-L", "rig-e2e-half", "has-session", "-t", session).Run(); err != nil {
		t.Errorf("expected tmux session %s after finishing: %v", session, err)
	}

	// Tear it down before returning: TempDir's cleanup runs last and fails while
	// a live pane still has its cwd inside the temp home.
	downCmd := exec.Command(rigBin, "down")
	downCmd.Dir = basedir
	downCmd.Env = env
	if out, err := downCmd.CombinedOutput(); err != nil {
		t.Fatalf("rig down on the finished rig: %v\n%s", err, out)
	}
	waitFor(t, 10*time.Second, "rig down to finish", func() bool {
		_, statErr := os.Stat(basedir)
		sessionGone := exec.Command(realTmux, "-L", "rig-e2e-half", "has-session", "-t", "="+session).Run() != nil
		return os.IsNotExist(statErr) && sessionGone
	})
}
