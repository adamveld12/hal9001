package sandbox

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hal9001/internal/spec"
)

// gitHub is a bare repo playing GitHub, and a clone of it for the commits of third parties.
type gitHub struct {
	bare, work string
}

func gitIdentity(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{{"config", "user.email", "t@t"}, {"config", "user.name", "t"}, {"config", "commit.gpgsign", "false"}} {
		runGit(t, dir, args...)
	}
}

// newGitHub returns a repo with main at two commits, a.txt "one" (tagged v1) and then "two".
func newGitHub(t *testing.T) *gitHub {
	t.Helper()
	if testing.Short() {
		t.Skip("runs git")
	}
	root := t.TempDir()
	gh := &gitHub{bare: filepath.Join(root, "github.git"), work: filepath.Join(root, "work")}
	runGit(t, root, "init", "-q", "--bare", "-b", "main", gh.bare)
	runGit(t, root, "clone", "-q", gh.bare, gh.work)
	gitIdentity(t, gh.work)
	runGit(t, gh.work, "checkout", "-q", "-b", "main")
	gh.commit(t, "a.txt", "one", "one")
	runGit(t, gh.work, "tag", "v1")
	gh.commit(t, "a.txt", "two", "two")
	runGit(t, gh.work, "push", "-q", "origin", "v1")
	return gh
}

// commit commits a file on the current branch of the third party's clone and pushes the branch.
func (gh *gitHub) commit(t *testing.T, file, content, msg string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(gh.work, file), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, gh.work, "add", ".")
	runGit(t, gh.work, "commit", "-qm", msg)
	runGit(t, gh.work, "push", "-q", "origin", "HEAD")
}

// sh runs a command in the sandbox and fails the test unless it exits 0.
func sh(t *testing.T, s Session, cmd string) string {
	t.Helper()
	res, err := s.Exec(context.Background(), cmd, nil, time.Minute)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("%s: exit %d err %v\n%s%s", cmd, res.ExitCode, err, res.Stdout, res.Stderr)
	}
	return strings.TrimSpace(res.Stdout)
}

// prepare opens a session of b on rs, seeded through the mirrors in gitDir.
func prepare(t *testing.T, b Backend, gitDir string, rs RunSpec) Session {
	t.Helper()
	rs.GitDir = gitDir
	s, err := b.Prepare(context.Background(), rs)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStandInSeeding(t *testing.T) {
	gh := newGitHub(t)
	b, _ := newLocal(t, spec.LifecyclePerRun, Env{})
	s := prepare(t, b, t.TempDir(), RunSpec{RunID: "r1", Repo: gh.bare, Ref: "v1", GitToken: "tok-secret-123"})
	ctx := context.Background()
	if got, _ := s.ReadFile(ctx, "a.txt"); string(got) != "one" {
		t.Fatalf("a.txt = %q, want the content at v1", got)
	}
	if out := sh(t, s, "git status --porcelain"); out != "" {
		t.Errorf("git status is not clean:\n%s", out)
	}
	if url := sh(t, s, "git remote get-url origin"); !strings.HasSuffix(url, "/.hal/origin.git") {
		t.Errorf("origin = %q, want the stand-in", url)
	}
	if GitOf(s) == nil {
		t.Error("session has no git remote")
	}
	if got := sh(t, s, "git -C .hal/origin.git for-each-ref --format='%(refname)' refs/heads"); got != "refs/heads/main" {
		t.Errorf("stand-in branches = %q", got)
	}
}

func TestStandInSeedingKeepsPersistentClone(t *testing.T) {
	gh := newGitHub(t)
	b, _ := newLocal(t, spec.LifecyclePersistent, Env{})
	dir := t.TempDir()
	first := prepare(t, b, dir, RunSpec{RunID: "r1", Repo: gh.bare})
	sh(t, first, "echo mine > local.txt && git checkout -q -b feature && git -c user.name=t -c user.email=t@t -c commit.gpgsign=false commit -q --allow-empty -m wip && git push -q origin feature")
	gh.commit(t, "b.txt", "three", "three")

	second := prepare(t, b, dir, RunSpec{RunID: "r2", Repo: gh.bare})
	if got, _ := second.ReadFile(context.Background(), "local.txt"); strings.TrimSpace(string(got)) != "mine" {
		t.Errorf("local.txt = %q, the clone was replaced", got)
	}
	if got := sh(t, second, "git log -1 --format=%s origin/main"); got != "three" {
		t.Errorf("origin/main = %q, want the new GitHub commit", got)
	}
	if got := sh(t, second, "git -C .hal/origin.git for-each-ref --format='%(refname)' refs/heads"); got != "refs/heads/main" {
		t.Errorf("stand-in branches = %q, the unsynced leftover of the earlier run must be dropped", got)
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := execCommand("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (gh *gitHub) head(t *testing.T, branch string) string {
	t.Helper()
	return gitOut(t, gh.bare, "rev-parse", "--verify", "refs/heads/"+branch)
}

func noThrottle(t *testing.T) {
	t.Helper()
	old := refreshInterval
	refreshInterval = 0
	t.Cleanup(func() { refreshInterval = old })
}

func allowAll(string) error { return nil }

// commitIn commits in the sandbox clone.
func commitIn(t *testing.T, s Session, msg string) {
	t.Helper()
	sh(t, s, "echo "+msg+" >> f.txt && git add f.txt && git -c user.name=t -c user.email=t@t -c commit.gpgsign=false commit -qm "+msg)
}

func syncGit(t *testing.T, s Session, allow func(string) error) []string {
	t.Helper()
	lines, err := GitOf(s).Sync(context.Background(), s, allow)
	if err != nil {
		t.Fatal(err)
	}
	return lines
}

func newSandbox(t *testing.T, gh *gitHub) Session {
	t.Helper()
	b, _ := newLocal(t, spec.LifecyclePerRun, Env{})
	return prepare(t, b, t.TempDir(), RunSpec{RunID: "r1", Repo: gh.bare})
}

func TestStandInPushIsForwarded(t *testing.T) {
	gh := newGitHub(t)
	s := newSandbox(t, gh)
	sh(t, s, "git checkout -q -b feature")
	commitIn(t, s, "feat")
	sh(t, s, "git push -q origin feature")
	want := sh(t, s, "git rev-parse HEAD")
	lines := syncGit(t, s, allowAll)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "pushed feature to "+gh.bare+" (new branch, ") {
		t.Fatalf("lines = %q", lines)
	}
	if got := gh.head(t, "feature"); got != want {
		t.Errorf("GitHub feature = %s, want %s", got, want)
	}
	// Nothing new: nothing to report.
	if lines := syncGit(t, s, allowAll); len(lines) != 0 {
		t.Errorf("second sync: %q", lines)
	}
	// A fast-forward.
	commitIn(t, s, "more")
	sh(t, s, "git push -q origin feature")
	if lines := syncGit(t, s, allowAll); len(lines) != 1 || !strings.Contains(lines[0], "..") || strings.Contains(lines[0], "forced") {
		t.Errorf("fast-forward lines = %q", lines)
	}
	if got, want := gh.head(t, "feature"), sh(t, s, "git rev-parse HEAD"); got != want {
		t.Errorf("GitHub feature = %s, want %s", got, want)
	}
}

func TestStandInRefusesDefaultBranch(t *testing.T) {
	gh := newGitHub(t)
	s := newSandbox(t, gh)
	before := gh.head(t, "main")
	commitIn(t, s, "sneaky")
	sh(t, s, "git push -q origin main")
	lines := syncGit(t, s, allowAll)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "refused: pushing to the default branch main is not allowed") {
		t.Fatalf("lines = %q", lines)
	}
	if got := gh.head(t, "main"); got != before {
		t.Errorf("GitHub main moved to %s", got)
	}
	if got := sh(t, s, "git -C .hal/origin.git rev-parse refs/heads/main"); got != before {
		t.Errorf("stand-in main = %s, want it restored to %s", got, before)
	}
}

func TestStandInForcePushAndLease(t *testing.T) {
	gh := newGitHub(t)
	s := newSandbox(t, gh)
	sh(t, s, "git checkout -q -b feature")
	commitIn(t, s, "one")
	sh(t, s, "git push -q origin feature")
	syncGit(t, s, allowAll)

	var commands []string
	record := func(c string) error { commands = append(commands, c); return nil }
	sh(t, s, "git -c user.name=t -c user.email=t@t -c commit.gpgsign=false commit -q --amend -m amended && git push -q -f origin feature")
	amended := sh(t, s, "git rev-parse HEAD")
	lines := syncGit(t, s, record)
	if len(lines) != 1 || !strings.Contains(lines[0], "(forced, ") {
		t.Fatalf("lines = %q", lines)
	}
	if gh.head(t, "feature") != amended {
		t.Error("forced update did not reach GitHub")
	}
	if len(commands) != 1 || commands[0] != "git push --force-with-lease origin feature" {
		t.Errorf("allow saw %q", commands)
	}

	// A third party moves the branch; the sandbox has not fetched it.
	runGit(t, gh.work, "fetch", "-q", "origin")
	runGit(t, gh.work, "checkout", "-q", "-b", "feature", "origin/feature")
	gh.commit(t, "third.txt", "x", "third party")
	theirs := gh.head(t, "feature")
	sh(t, s, "git -c user.name=t -c user.email=t@t -c commit.gpgsign=false commit -q --amend -m again && git push -q -f origin feature")
	lines = syncGit(t, s, allowAll)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "rejected feature: ") || !strings.Contains(lines[0], "git fetch and rebase") {
		t.Fatalf("lines = %q", lines)
	}
	if got := gh.head(t, "feature"); got != theirs {
		t.Errorf("GitHub feature = %s, want the third party's %s", got, theirs)
	}
	if got := sh(t, s, "git -C .hal/origin.git rev-parse refs/heads/feature"); got != amended {
		t.Errorf("stand-in feature = %s, want it restored to %s", got, amended)
	}
}

func TestStandInRefreshBringsGitHubCommits(t *testing.T) {
	noThrottle(t)
	gh := newGitHub(t)
	s := newSandbox(t, gh)
	runGit(t, gh.work, "checkout", "-q", "main")
	gh.commit(t, "new.txt", "n", "from github")
	if err := GitOf(s).Refresh(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	sh(t, s, "git pull -q")
	if got := sh(t, s, "git log -1 --format=%s"); got != "from github" {
		t.Errorf("after pull HEAD = %q", got)
	}
	if lines := syncGit(t, s, allowAll); len(lines) != 0 {
		t.Errorf("a refresh must not look like an agent push: %q", lines)
	}
	// Deleted on GitHub: gone from the stand-in too.
	runGit(t, gh.work, "push", "-q", "origin", "HEAD:refs/heads/tmp")
	if err := GitOf(s).Refresh(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	runGit(t, gh.work, "push", "-q", "origin", ":tmp")
	if err := GitOf(s).Refresh(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if got := sh(t, s, "git -C .hal/origin.git for-each-ref --format='%(refname)' refs/heads"); got != "refs/heads/main" {
		t.Errorf("stand-in branches = %q", got)
	}
}

func TestStandInAllowRefusal(t *testing.T) {
	gh := newGitHub(t)
	s := newSandbox(t, gh)
	sh(t, s, "git checkout -q -b feature")
	commitIn(t, s, "nope")
	sh(t, s, "git push -q origin feature")
	lines := syncGit(t, s, func(c string) error { return errors.New("policy asks for approval of `" + c + "`") })
	if len(lines) != 1 || !strings.Contains(lines[0], "policy asks for approval of `git push origin feature`") {
		t.Fatalf("lines = %q", lines)
	}
	if out := gitOut(t, gh.bare, "branch", "--list", "feature"); out != "" {
		t.Errorf("feature was pushed: %q", out)
	}
	if out := sh(t, s, "git -C .hal/origin.git for-each-ref refs/heads/feature"); out != "" {
		t.Errorf("stand-in feature not restored: %q", out)
	}
}

// recordingSession keeps every command and file written through it.
type recordingSession struct {
	*localSession
	seen []string
}

func (r *recordingSession) Exec(ctx context.Context, cmd string, stdin []byte, timeout time.Duration) (ExecResult, error) {
	r.seen = append(r.seen, cmd)
	return r.localSession.Exec(ctx, cmd, stdin, timeout)
}

func (r *recordingSession) WriteFile(ctx context.Context, p string, data []byte) error {
	r.seen = append(r.seen, p, string(data))
	return r.localSession.WriteFile(ctx, p, data)
}

func TestStandInNeverSeesToken(t *testing.T) {
	noThrottle(t)
	gh := newGitHub(t)
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	phys, _ := filepath.EvalSymlinks(dir)
	rec := &recordingSession{localSession: &localSession{dir: phys, root: root, timeout: time.Minute, env: map[string]string{}}}
	const token = "not-a-real-token-for-test"
	if err := seed(context.Background(), rec, RunSpec{RunID: "r1", Repo: gh.bare, GitToken: token, GitDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	sh(t, rec, "git checkout -q -b feature")
	commitIn(t, rec, "x")
	sh(t, rec, "git push -q origin feature")
	syncGit(t, rec, allowAll)
	if err := GitOf(rec).Refresh(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	enc := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	for _, c := range rec.seen {
		if strings.Contains(c, token) || strings.Contains(c, enc) {
			t.Fatalf("token reached the sandbox: %q", c)
		}
	}
	if len(rec.seen) == 0 {
		t.Fatal("recorded nothing")
	}
}
