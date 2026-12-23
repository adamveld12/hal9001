package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hal9001/internal/sandbox"
	"hal9001/internal/spec"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// gitShellTools returns the shell tools of a local sandbox whose clone has a stand-in origin for a bare repo playing
// GitHub. Its policy lets every command run except pushes, which need approval.
func gitShellTools(t *testing.T) (*sandboxTools, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("runs git")
	}
	root := t.TempDir()
	bare, work := filepath.Join(root, "github.git"), filepath.Join(root, "work")
	gitIn(t, root, "init", "-q", "--bare", "-b", "main", bare)
	gitIn(t, root, "clone", "-q", bare, work)
	for _, kv := range [][]string{{"user.email", "t@t"}, {"user.name", "t"}, {"commit.gpgsign", "false"}} {
		gitIn(t, work, "config", kv[0], kv[1])
	}
	gitIn(t, work, "checkout", "-q", "-b", "main")
	gitIn(t, work, "commit", "-q", "--allow-empty", "-m", "init")
	gitIn(t, work, "push", "-q", "origin", "main")

	cfg := spec.DefaultSandbox(spec.SandboxLocal)
	cfg.Enabled, cfg.Root = true, t.TempDir()
	cfg.Approval = spec.ApprovalRules
	cfg.Rules.Shell = []spec.SandboxShellRule{{Match: `git push`, Action: spec.RuleApprove}, {Match: `.`, Action: spec.RuleAuto}}
	b, err := sandbox.New(spec.SandboxLocal, cfg, sandbox.Env{}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess, err := b.Prepare(context.Background(), sandbox.RunSpec{RunID: "r1", Repo: bare, GitDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := sandbox.NewPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &sandboxTools{name: "local", sess: sess, policy: policy}, bare
}

func runShell(t *testing.T, st *sandboxTools, approval, command string) string {
	t.Helper()
	args, _ := json.Marshal(map[string]string{"command": command})
	res, err := st.shell(context.Background(), Call{Name: "shell", Args: args, Approval: approval})
	if err != nil {
		t.Fatal(err)
	}
	return res.Text
}

func TestShellForwardsPushesUnderThePolicy(t *testing.T) {
	st, bare := gitShellTools(t)
	commit := `git checkout -q -b feature && git -c user.name=t -c user.email=t@t -c commit.gpgsign=false commit -q --allow-empty -m work`
	runShell(t, st, "auto: rule 2", commit)

	// The policy asks for approval of a push and the command was only auto-allowed.
	out := runShell(t, st, "auto: rule 2", "git push -q origin feature")
	if !strings.Contains(out, "git:\nrefused: the local sandbox policy asks for approval of `git push origin feature`") {
		t.Fatalf("result:\n%s", out)
	}
	if got := gitIn(t, bare, "branch", "--list", "feature"); got != "" {
		t.Fatalf("feature was pushed: %q", got)
	}

	// The user's approval of a command that does not push cannot authorize the push it makes.
	if err := st.sess.WriteFile(context.Background(), "p.sh", []byte("git push -q origin feature\n")); err != nil {
		t.Fatal(err)
	}
	out = runShell(t, st, "approved by user", "sh p.sh")
	if !strings.Contains(out, "git:\nrefused: ") || gitIn(t, bare, "branch", "--list", "feature") != "" {
		t.Fatalf("hidden push was forwarded:\n%s", out)
	}

	out = runShell(t, st, "approved by user", "git push -q origin feature")
	if !strings.Contains(out, "git:\npushed feature to "+bare+" (new branch, ") {
		t.Fatalf("result:\n%s", out)
	}
}

func TestShellAsksBeforeFetchingARepo(t *testing.T) {
	cfg := spec.DefaultSandbox(spec.SandboxLocal)
	cfg.Enabled, cfg.Root = true, t.TempDir()
	cfg.Approval = spec.ApprovalAuto
	b, err := sandbox.New(spec.SandboxLocal, cfg, sandbox.Env{}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess, err := b.Prepare(context.Background(), sandbox.RunSpec{RunID: "r1", GitDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := sandbox.NewPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	st := &sandboxTools{name: "docker", sess: sess, policy: policy, remote: true}
	const repo = "https://github.com/o/r"
	const clone = "git clone " + repo + " x"
	args := func(command string) json.RawMessage {
		raw, _ := json.Marshal(map[string]string{"command": command})
		return raw
	}

	// The policy allows every command, but not that hal fetches a repo with the user's login: not in auto mode either.
	if v, text := st.shellPolicy(args(clone)); v != VerdictApprove || !strings.Contains(text, repo) {
		t.Fatalf("policy = %v %q, want an approval that names the repo", v, text)
	}
	if why := st.sensitiveShell(args(clone)); !strings.Contains(why, repo) {
		t.Errorf("sensitive = %q, want a reason that names the repo", why)
	}
	if v, _ := st.shellPolicy(args("curl " + repo)); v != VerdictAllow {
		t.Errorf("policy of a command that is not git = %v, want allow", v)
	}

	// A call that ran without the user's approval fetches nothing. (echo keeps the test off the network.)
	out := runShell(t, st, "auto: policy", "echo "+clone)
	if !strings.Contains(out, "git:\nnot fetched "+repo+": needs your approval") {
		t.Fatalf("result:\n%s", out)
	}
	if sandbox.GitOf(sess).Has(repo) {
		t.Fatal("the repo was fetched without approval")
	}

	st.granted = map[string]bool{repo: true}
	if v, _ := st.shellPolicy(args(clone)); v != VerdictAllow {
		t.Errorf("policy of an approved repo = %v, want allow", v)
	}
	if v, _ := st.shellPolicy(args("git clone https://github.com/O/R.git x")); v != VerdictAllow {
		t.Errorf("policy of another spelling of an approved repo = %v, want allow", v)
	}
}

func TestRunSpecLooksUpTheGitTokenOnlyForARepo(t *testing.T) {
	calls := 0
	m := sandbox.NewManager(sandbox.ManagerOptions{Home: t.TempDir()})
	t.Cleanup(m.Close)
	p := &sandboxProvider{m: m, tokens: sandbox.NewTokenCache(func(context.Context) string { calls++; return "tok" })}
	rs := p.runSpec(context.Background(), RunSpec{Sandbox: spec.SandboxDocker}, RunInfo{}, "r1")
	if calls != 0 || rs.GitTokens == nil {
		t.Errorf("without a repo: %d lookups, cache set = %v; want the lookup left to the first fetch", calls, rs.GitTokens != nil)
	}
	// The token is looked up once for every sandbox of the provider.
	for range 2 {
		rs = p.runSpec(context.Background(), RunSpec{Sandbox: spec.SandboxDocker, Repo: "https://github.com/o/r"}, RunInfo{}, "r1")
		if calls != 1 || rs.GitToken != "tok" {
			t.Errorf("with a repo: %d lookups, token %q; want the token from one lookup", calls, rs.GitToken)
		}
	}
}

func TestGitHubReposOffLeavesGitCommandsAlone(t *testing.T) {
	const clone = "git clone https://github.com/o/r x"
	for line, want := range map[string]Verdict{"": VerdictApprove, "github_repos: false\n": VerdictAllow} {
		home := t.TempDir()
		cfg := []byte("enabled: true\napproval: auto\n" + line)
		if _, err := spec.WriteFile(home, spec.KindSandbox, spec.SandboxDocker, cfg, ""); err != nil {
			t.Fatal(err)
		}
		m := sandbox.NewManager(sandbox.ManagerOptions{Home: home})
		t.Cleanup(m.Close)
		// A conversation's tools are built without creating its sandbox.
		ext, err := SandboxProvider(m, SandboxOptions{})(context.Background(), RunSpec{
			Sandbox: spec.SandboxDocker, Info: func() RunInfo { return RunInfo{} },
			Conversation: &ConversationSandbox{ConversationID: "c1"},
		})
		if err != nil {
			t.Fatal(err)
		}
		shell := ext.Tools[slices.IndexFunc(ext.Tools, func(tool Tool) bool { return tool.Name == "shell" })]
		if v, text := shell.Policy(json.RawMessage(`{"command":"` + clone + `"}`)); v != want {
			t.Errorf("%q: policy = %v %q, want %v", line, v, text, want)
		}
	}
	// The node's repo still has stand-ins when the option is off; an approved call must not add a repo to them.
	if lines := (&sandboxTools{}).provision(context.Background(), Call{Approval: "approved by user"}, nil, nil, clone); lines != nil {
		t.Errorf("provision = %q, want nothing", lines)
	}
}

func TestPushingAFetchedRepoNeedsItsOwnApproval(t *testing.T) {
	cfg := spec.DefaultSandbox(spec.SandboxLocal)
	cfg.Approval = spec.ApprovalAuto
	policy, err := sandbox.NewPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const repo = "https://github.com/o/r"
	const push = "git push " + repo + " feature"
	const other = "git push https://github.com/o/other feature"
	// The user approved fetching the repo, which does not cover pushes.
	st := &sandboxTools{name: "docker", policy: policy, remote: true, granted: map[string]bool{repo: true}}
	auto, approved := Call{Approval: "auto: policy"}, Call{Approval: "approved by user"}
	raw, _ := json.Marshal(map[string]string{"command": push})

	if err := st.allowPush(auto, push)(push); err == nil || !strings.Contains(err.Error(), "`"+push+"`") {
		t.Fatalf("unapproved push: err = %v, want a refusal that names the command to run", err)
	}
	if v, text := st.shellPolicy(raw); v != VerdictApprove || !strings.Contains(text, repo) {
		t.Errorf("policy = %v %q, want an approval that names the repo", v, text)
	}
	if st.sensitiveShell(raw) == "" {
		t.Error("the first push is not sensitive: auto approval mode would not ask")
	}
	// The approval grants the repo even when the approved command had nothing new to push.
	st.allowPush(approved, push)
	if err := st.allowPush(auto, "cd c && git push origin feature")(push); err != nil {
		t.Errorf("later push to the approved repo: %v", err)
	}
	if v, _ := st.shellPolicy(raw); v != VerdictAllow {
		t.Errorf("policy of a later push = %v, want allow", v)
	}
	if err := st.allowPush(auto, other)(other); err == nil {
		t.Error("the grant covered a push to another repo")
	}
}

func TestShellAsksAgainForLeftoverClones(t *testing.T) {
	if testing.Short() {
		t.Skip("runs git")
	}
	cfg := spec.DefaultSandbox(spec.SandboxLocal)
	cfg.Enabled, cfg.Root, cfg.Lifecycle = true, t.TempDir(), spec.LifecyclePersistent
	cfg.Approval = spec.ApprovalAuto
	if err := os.MkdirAll(filepath.Join(cfg.Root, ".hal/origins/https_/github.com/o/r.git"), 0o750); err != nil {
		t.Fatal(err)
	}
	b, err := sandbox.New(spec.SandboxLocal, cfg, sandbox.Env{}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess, err := b.Prepare(context.Background(), sandbox.RunSpec{RunID: "r1", Lifecycle: cfg.Lifecycle, GitDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := sandbox.NewPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	st := &sandboxTools{name: "ssh", sess: sess, policy: policy, remote: true}
	const repo = "https://github.com/o/r"
	const fetch = "git -C c fetch"
	args, _ := json.Marshal(map[string]string{"command": fetch})

	// The command names no repo, but the clone it fetches in works only through the stand-in.
	if v, text := st.shellPolicy(args); v != VerdictApprove || !strings.Contains(text, "clones of "+repo+" from an earlier session") {
		t.Fatalf("policy = %v %q, want an approval that names the leftover repo", v, text)
	}
	out := runShell(t, st, "auto: policy", fetch)
	if !strings.Contains(out, "git:\nnot fetched "+repo+": needs your approval") {
		t.Fatalf("result:\n%s", out)
	}

	st.blocked(Blocked{Tool: "shell", Args: args, By: BlockedUser})
	if v, _ := st.shellPolicy(args); v != VerdictAllow {
		t.Errorf("policy after the user denied = %v, want allow", v)
	}
}

func TestApprovedPushCoversOnlyTheRepoItNames(t *testing.T) {
	cfg := spec.DefaultSandbox(spec.SandboxLocal)
	cfg.Approval = spec.ApprovalRules
	cfg.Rules.Shell = []spec.SandboxShellRule{{Match: `git push`, Action: spec.RuleApprove}, {Match: `.`, Action: spec.RuleAuto}}
	policy, err := sandbox.NewPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	st := &sandboxTools{name: "docker", policy: policy, remote: true}
	approved := Call{Approval: "approved by user"}
	const toRepo = "git push https://github.com/o/r feature"
	for _, tc := range []struct {
		command, push string
		allowed       bool
	}{
		{toRepo, toRepo, true},
		{"git push https://github.com/O/R feature", toRepo, true},
		{"cd c && git push origin feature", toRepo, false},
		{"git push https://github.com/o/other feature", toRepo, false},
		{"git clone https://github.com/o/push-tools x", "git push origin feature", false},
		{"git push origin feature", "git push origin feature", true},
	} {
		if err := st.allowPush(approved, tc.command)(tc.push); (err == nil) != tc.allowed {
			t.Errorf("approved %q, push %q: err = %v, want allowed = %v", tc.command, tc.push, err, tc.allowed)
		}
	}
}
