package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// sh runs a command in the sandbox as the agent's and fails the test unless it exits 0.
func sh(t *testing.T, s Session, cmd string) string {
	t.Helper()
	res, err := s.Exec(WithStandIns(context.Background()), cmd, nil, time.Minute)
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

func TestPersistentWorkdirListsLeftoverStandIns(t *testing.T) {
	b, root := newLocal(t, spec.LifecyclePersistent, Env{})
	// What an earlier session, or the agent, left under .hal/: one real stand-in name and two that name no repo. The
	// same under the workdir a per-run session gets.
	for _, dir := range []string{root, filepath.Join(root, "runs", "r2")} {
		for _, name := range []string{"o/r.git", "o/r.git.git", "o/a b.git"} {
			if err := os.MkdirAll(filepath.Join(dir, ".hal/origins/https_/github.com", name), 0o750); err != nil {
				t.Fatal(err)
			}
		}
	}
	gitDir := t.TempDir()
	persistent := prepare(t, b, gitDir, RunSpec{RunID: "r1", Lifecycle: spec.LifecyclePersistent})
	if got, want := GitOf(persistent).Leftovers(), []string{"https://github.com/o/r"}; !slices.Equal(got, want) {
		t.Errorf("leftovers = %q, want %q", got, want)
	}
	perRun := prepare(t, b, gitDir, RunSpec{RunID: "r2", Lifecycle: spec.LifecyclePerRun})
	if got := GitOf(perRun).Leftovers(); len(got) != 0 {
		t.Errorf("per-run leftovers = %q, want none", got)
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

func TestGitHubRepos(t *testing.T) {
	for _, tc := range []struct {
		command string
		want    []string
	}{
		{"git clone --depth 50 --branch b https://github.com/o/r.git x", []string{"https://github.com/o/r"}},
		{
			"git clone https://github.com/a/one && git clone https://github.com/b/two.git && git -C one fetch https://github.com/a/one/",
			[]string{"https://github.com/a/one", "https://github.com/b/two"},
		},
		{"git clone https://gitlab.com/o/r", nil},
		{"git clone git@github.com:o/r.git", nil},
		{"git clone https://github.com/o/..", nil},
		{`git commit -m "fixes https://github.com/o/r/issues/5"`, nil},
		{"apt-get install -y git && curl -L https://github.com/o/r/releases/download/v1/x.tgz", nil},
		{`git clone "https://github.com/o/r"; git fetch https://github.com/o/r.git/`, []string{"https://github.com/o/r"}},
		{"git clone https://github.com/Acme/App && git fetch https://github.com/acme/app", []string{"https://github.com/Acme/App"}},
	} {
		if got := GitHubRepos(tc.command); strings.Join(got, " ") != strings.Join(tc.want, " ") {
			t.Errorf("GitHubRepos(%q) = %q, want %q", tc.command, got, tc.want)
		}
	}
}

func TestRepoID(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/Acme/App":               "https://github.com/acme/app",
		"https://GitHub.com/Acme/App.git":           "https://github.com/acme/app",
		"https://github.com/Acme/App/":              "https://github.com/acme/app",
		"https://user:secret@github.com/Acme/App":   "https://github.com/acme/app",
		"https://gitlab.com/Acme/App.git":           "https://gitlab.com/Acme/App",
		"/Users/Me/github.com/App.git":              "/Users/Me/github.com/App",
		"https://github.com.example.test/Acme/App/": "https://github.com.example.test/Acme/App",
	} {
		if got := RepoID(in); got != want {
			t.Errorf("RepoID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAnotherSpellingSharesTheStandIn(t *testing.T) {
	gs := newGitSet(RunSpec{GitDir: t.TempDir()})
	g, err := newGitRemote(RunSpec{Repo: "https://github.com/Acme/App", GitDir: gs.dir}, false)
	if err != nil {
		t.Fatal(err)
	}
	gs.add(g)
	// No session: a repo the set has is neither fetched nor set up again.
	if err := gs.Provision(context.Background(), nil, "https://github.com/acme/app.git"); err != nil {
		t.Fatal(err)
	}
	gs.AddSpellings("git fetch https://github.com/ACME/app")
	if n := len(gs.snapshot()); n != 1 {
		t.Fatalf("remotes = %d, want 1", n)
	}
	rewritten := map[string]string{} // URL to the stand-in git uses for it
	for _, kv := range gs.gitConfig("/w") {
		rewritten[kv[1]] = strings.TrimSuffix(strings.TrimPrefix(kv[0], "url."), ".insteadOf")
	}
	const standIn = "/w/.hal/origins/https_/github.com/acme/app"
	for _, url := range []string{"https://github.com/Acme/App", "https://github.com/acme/app", "https://github.com/ACME/app"} {
		if rewritten[url] != standIn || rewritten[url+".git"] != standIn+".git" {
			t.Errorf("%s is rewritten to %q and %q, want the one stand-in", url, rewritten[url], rewritten[url+".git"])
		}
	}
}

// asTester is git with the identity a commit in the sandbox needs.
const asTester = "git -c user.name=t -c user.email=t@t -c commit.gpgsign=false"

// newBareSandbox opens a local session without a repo that can get stand-ins.
func newBareSandbox(t *testing.T) Session {
	t.Helper()
	b, _ := newLocal(t, spec.LifecyclePerRun, Env{})
	return prepare(t, b, t.TempDir(), RunSpec{RunID: "r1"})
}

func provision(t *testing.T, s Session, repo string) {
	t.Helper()
	if err := GitOf(s).Provision(context.Background(), s, repo); err != nil {
		t.Fatal(err)
	}
}

func TestProvisionedRepoIsUsedThroughItsStandIn(t *testing.T) {
	gh := newGitHub(t)
	s := newBareSandbox(t)
	provision(t, s, gh.bare)
	// The spelling without .git, which the shell tool recommends.
	url := strings.TrimSuffix(gh.bare, ".git")
	sh(t, s, "git clone -q "+url+" c && cd c && git checkout -q -b feature && "+asTester+" commit -q --allow-empty -m work && git push -q origin feature")
	want := sh(t, s, "git -C c rev-parse HEAD")
	if out := gitOut(t, gh.bare, "branch", "--list", "feature"); out != "" {
		t.Fatalf("the push went to GitHub directly, not to the stand-in: %q", out)
	}
	lines := syncGit(t, s, allowAll)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "pushed feature to "+gh.bare+" (new branch, ") {
		t.Fatalf("lines = %q", lines)
	}
	if got := gh.head(t, "feature"); got != want {
		t.Errorf("GitHub feature = %s, want %s", got, want)
	}
	// The clone records the repo's own URL: a later command reaches the stand-in all the same.
	if got := sh(t, s, "git -C c config remote.origin.url"); got != url {
		t.Errorf("recorded origin = %q, want %q", got, url)
	}
	if got := sh(t, s, "git -C c remote get-url origin"); !strings.Contains(got, "/.hal/origins/") {
		t.Errorf("origin resolves to %q, want the stand-in", got)
	}
	sh(t, s, "git -C c fetch -q origin")
}

func TestStandInsOnlyForMarkedCommands(t *testing.T) {
	gh := newGitHub(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	remote := &remoteSession{workdir: dir, run: shRun, timeout: time.Minute}
	if err := seed(context.Background(), remote, RunSpec{RunID: "r1", GitDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]Session{"local": newBareSandbox(t), "remote": remote} {
		provision(t, s, gh.bare)
		// --get-url prints where git would go for the URL.
		cmd := "git ls-remote --get-url " + gh.bare
		if got := sh(t, s, cmd); !strings.Contains(got, "/.hal/origins/") {
			t.Errorf("%s: marked command reaches %q, want the stand-in", name, got)
		}
		res, err := s.Exec(context.Background(), cmd, nil, time.Minute)
		if err != nil || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != gh.bare {
			t.Errorf("%s: unmarked command reaches %q (exit %d, err %v), want the repo itself", name, res.Stdout, res.ExitCode, err)
		}
	}
}

func TestProvisionedReposSyncSeparately(t *testing.T) {
	a, b := newGitHub(t), newGitHub(t)
	s := newBareSandbox(t)
	provision(t, s, a.bare)
	provision(t, s, b.bare)
	push := func(gh *gitHub, dir, branch string) {
		sh(t, s, "git clone -q "+gh.bare+" "+dir+" && cd "+dir+" && git checkout -q -b "+branch+" && "+asTester+" commit -q --allow-empty -m work && git push -q origin "+branch)
	}
	push(a, "ca", "from-a")
	push(b, "cb", "from-b")
	var commands []string
	lines := syncGit(t, s, func(c string) error { commands = append(commands, c); return nil })
	if want := []string{"git push " + a.bare + " from-a", "git push " + b.bare + " from-b"}; strings.Join(commands, "\n") != strings.Join(want, "\n") {
		t.Errorf("allow saw %q, want %q: each push must name its repo", commands, want)
	}
	if len(lines) != 2 || !strings.HasPrefix(lines[0], a.bare+": pushed from-a to "+a.bare+" (new branch, ") ||
		!strings.HasPrefix(lines[1], b.bare+": pushed from-b to "+b.bare+" (new branch, ") {
		t.Fatalf("lines = %q", lines)
	}
	if got := gitOut(t, a.bare, "branch", "--format=%(refname:short)"); got != "from-a\nmain" {
		t.Errorf("branches of the first repo = %q", got)
	}
	if got := gitOut(t, b.bare, "branch", "--format=%(refname:short)"); got != "from-b\nmain" {
		t.Errorf("branches of the second repo = %q", got)
	}
}

func TestProvisionedRepoNeverSeesToken(t *testing.T) {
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
	if err := seed(context.Background(), rec, RunSpec{RunID: "r1", GitToken: token, GitDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	provision(t, rec, gh.bare)
	sh(t, rec, "git clone -q "+gh.bare+" c && cd c && git checkout -q -b feature && "+asTester+" commit -q --allow-empty -m x && git push -q origin feature")
	if lines := syncGit(t, rec, allowAll); len(lines) != 1 {
		t.Fatalf("lines = %q", lines)
	}
	if err := GitOf(rec).Refresh(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	enc := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	for _, c := range append(rec.seen, appendGitConfig(nil, GitOf(rec).gitConfig(phys))...) {
		if strings.Contains(c, token) || strings.Contains(c, enc) {
			t.Fatalf("token reached the sandbox: %q", c)
		}
	}
}

func TestProvisionAsksForTheTokenOnce(t *testing.T) {
	a, b := newGitHub(t), newGitHub(t)
	backend, _ := newLocal(t, spec.LifecyclePerRun, Env{})
	calls := 0
	// No answer is an answer too: a public repo needs no token.
	s := prepare(t, backend, t.TempDir(), RunSpec{RunID: "r1", GitTokens: NewTokenCache(func(context.Context) string { calls++; return "" })})
	if calls != 0 {
		t.Fatalf("opening the session asked for the token %d times", calls)
	}
	provision(t, s, a.bare)
	provision(t, s, b.bare)
	if calls != 1 {
		t.Errorf("two repos asked for the token %d times, want 1", calls)
	}
}

func TestRejectedTokenIsLookedUpAgain(t *testing.T) {
	ctx := context.Background()
	calls := 0
	tokens := NewTokenCache(func(context.Context) string { calls++; return "tok" + string(rune('0'+calls)) })
	const repo = "https://github.com/o/r"
	const refused = "remote: Invalid username or token.\nfatal: Authentication failed for 'https://github.com/o/r/'"
	g := &GitRemote{repo: repo, token: tokens.Token(ctx), tokens: tokens}
	if tokens.Token(ctx) != "tok1" || calls != 1 {
		t.Fatalf("token %q after %d lookups, want the first answer kept", tokens.Token(ctx), calls)
	}
	if g.renewToken(ctx, "fatal: unable to access 'https://github.com/o/r/': Could not resolve host: github.com") || calls != 1 {
		t.Error("a failure that is not about credentials looked the token up again")
	}
	if !g.renewToken(ctx, refused) || g.token != "tok2" {
		t.Errorf("after a refusal the token is %q, want a new one", g.token)
	}
	// Another remote still holds the refused token: it gets the new one without asking again.
	other := &GitRemote{repo: repo, token: "tok1", tokens: tokens}
	if !other.renewToken(ctx, refused) || other.token != "tok2" || calls != 2 {
		t.Errorf("second remote: token %q after %d lookups, want tok2 after 2", other.token, calls)
	}
	// The user has no other token: the command is not run again.
	same := NewTokenCache(func(context.Context) string { return "tok" })
	if (&GitRemote{repo: repo, token: same.Token(ctx), tokens: same}).renewToken(ctx, refused) {
		t.Error("the same token counts as a new one")
	}
	// Only github.com gets the token, so no other host can have refused it.
	if (&GitRemote{repo: "https://example.com/o/r", token: "tok1", tokens: tokens}).renewToken(ctx, refused) || calls != 2 {
		t.Error("a refusal of another host looked the token up again")
	}
}

// shRun is the transport of a remote session that runs its scripts on this machine.
func shRun(ctx context.Context, script string, stdin []byte, _ time.Duration, _ int) (rawResult, error) {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := rawResult{Stdout: out.Bytes(), Stderr: errb.Bytes()}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.ExitCode, err = ee.ExitCode(), nil
	}
	return res, err
}

func TestProvisionedRepoOnARemoteSession(t *testing.T) {
	gh := newGitHub(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The sandbox has git settings of its own in the environment: they must stay in effect.
	s := &remoteSession{workdir: dir, run: shRun, timeout: time.Minute, inlineEnv: true, env: map[string]string{
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "user.name", "GIT_CONFIG_VALUE_0": "preset",
	}}
	if err := seed(context.Background(), s, RunSpec{RunID: "r1", GitDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	provision(t, s, gh.bare)
	sh(t, s, "git clone -q "+gh.bare+" c && cd c && git checkout -q -b feature && git -c user.email=t@t -c commit.gpgsign=false commit -q --allow-empty -m work && git push -q origin feature")
	if got := sh(t, s, "git -C c log -1 --format=%an"); got != "preset" {
		t.Errorf("author = %q, want the name from the sandbox's own GIT_CONFIG_* settings", got)
	}
	if out := gitOut(t, gh.bare, "branch", "--list", "feature"); out != "" {
		t.Fatalf("the push went to GitHub directly, not to the stand-in: %q", out)
	}
	if lines := syncGit(t, s, allowAll); len(lines) != 1 || !strings.HasPrefix(lines[0], "pushed feature to ") {
		t.Fatalf("lines = %q", lines)
	}
	if got, want := gh.head(t, "feature"), sh(t, s, "git -C c rev-parse HEAD"); got != want {
		t.Errorf("GitHub feature = %s, want %s", got, want)
	}
}

func TestStandInFollowsADefaultBranchChange(t *testing.T) {
	noThrottle(t)
	gh := newGitHub(t)
	s := newSandbox(t, gh)
	runGit(t, gh.work, "push", "-q", "origin", "HEAD:refs/heads/trunk")
	runGit(t, gh.bare, "symbolic-ref", "HEAD", "refs/heads/trunk")
	if err := GitOf(s).Refresh(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	before := gh.head(t, "trunk")
	sh(t, s, "git fetch -q && git checkout -q trunk")
	commitIn(t, s, "sneaky")
	sh(t, s, "git push -q origin trunk")
	lines := syncGit(t, s, allowAll)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "refused: pushing to the default branch trunk is not allowed") {
		t.Fatalf("lines = %q", lines)
	}
	if got := gh.head(t, "trunk"); got != before {
		t.Errorf("GitHub trunk moved to %s", got)
	}
}
