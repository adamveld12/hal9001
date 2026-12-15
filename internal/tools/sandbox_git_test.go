package tools

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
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
