package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Locations of the node's repo inside the sandbox workdir. Repos added later get their own (newGitRemote).
const (
	standInDir = ".hal/origin.git"
	xferDir    = ".hal/xfer"
)

// gitTimeout bounds one git script in the sandbox.
const gitTimeout = 5 * time.Minute

// GitRemote is the host side of a sandbox's stand-in origin (see doc.go). The GitHub token lives here and nowhere
// in the sandbox; everything read from the sandbox is validated before the host acts on it.
type GitRemote struct {
	mu    sync.Mutex // serializes Refresh and Sync
	repo  string
	token string
	// mirror is the host's bare mirror of repo, shared by every session of the repo.
	mirror string
	// id names this session's refs in the mirror (RunSpec.RunID).
	id string
	// standIn and xfer are the workdir-relative paths of the stand-in and of the directory bundles pass through.
	standIn, xfer string
	// pushTo names the repo in the push command lines shown to Sync's allow function: origin for the node's repo, the
	// repo itself for every other one.
	pushTo string
	// spellings are the NormalizeRepo forms of repo, in exact case, that commands used. Git matches insteadOf
	// case-sensitively, so each needs its own entry. Guarded by GitSet.mu once the remote is in a set.
	spellings []string
	// tokens, when set, gives a new token after GitHub rejected token (renewToken).
	tokens        *TokenCache
	defaultBranch string
	// known maps branch to commit: the branches of GitHub as the host last saw them, which is also what the stand-in's
	// branches were set to. Whatever else the stand-in holds under refs/heads was pushed by the agent since.
	known     map[string]string
	refreshed time.Time
}

// GitSet is the stand-in remotes of one session and what the host needs to add more.
type GitSet struct {
	dir, token, runID string      // RunSpec.GitDir, GitToken, RunID
	tokens            *TokenCache // RunSpec.GitTokens
	provMu            sync.Mutex  // serializes Provision
	mu                sync.Mutex  // guards remotes and leftovers; never held while running a command
	remotes           []*GitRemote
	// leftovers are the GitHub repos with a stand-in in the workdir from an earlier session (findLeftovers).
	leftovers []string
}

func newGitSet(rs RunSpec) *GitSet {
	return &GitSet{dir: rs.GitDir, token: rs.GitToken, tokens: rs.GitTokens, runID: rs.RunID}
}

func (gs *GitSet) snapshot() []*GitRemote {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	return slices.Clone(gs.remotes)
}

func (gs *GitSet) add(g *GitRemote) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	gs.remotes = append(gs.remotes, g)
}

// leftoverDir holds the stand-ins of the GitHub repos added with Provision.
const leftoverDir = ".hal/origins/https_/github.com/"

// findLeftovers records the GitHub repos that have a stand-in in the workdir. A stand-in is no proof that the user
// approved the repo (the sandbox can write under .hal/), so they are only names to ask about. The listing is sandbox
// output: only what GitHubRepos reads back unchanged is kept. A failed listing finds nothing.
func (gs *GitSet) findLeftovers(ctx context.Context, s Session) {
	res, err := runSandbox(ctx, s, "ls -d "+leftoverDir+"*/*.git 2>/dev/null || true\n")
	if err != nil {
		return
	}
	var repos []string
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		name, listed := strings.CutPrefix(line, leftoverDir)
		name, bare := strings.CutSuffix(name, ".git")
		repo := "https://github.com/" + name
		if listed && bare && slices.Equal(GitHubRepos(repo), []string{repo}) {
			repos = append(repos, repo)
		}
	}
	gs.mu.Lock()
	defer gs.mu.Unlock()
	gs.leftovers = repos
}

// Leftovers returns the repos of the leftover stand-ins that the session has no remote for.
func (gs *GitSet) Leftovers() []string {
	gs.mu.Lock()
	repos := slices.Clone(gs.leftovers)
	gs.mu.Unlock()
	return slices.DeleteFunc(repos, gs.Has)
}

// ForgetLeftovers drops the leftover repos, once the user has decided about them.
func (gs *GitSet) ForgetLeftovers() {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	gs.leftovers = nil
}

// NormalizeRepo is a repo URL or path without trailing slashes and without the .git suffix.
func NormalizeRepo(raw string) string {
	return strings.TrimSuffix(strings.TrimRight(raw, "/"), ".git")
}

// RepoID is the identity of a repo: two spellings with the same id name the same repository. GitHub ignores the
// case of owner and repo names; local paths and other hosts keep theirs.
func RepoID(repo string) string {
	id := NormalizeRepo(CleanRepo(repo))
	if isGitHub(id) {
		return strings.ToLower(id)
	}
	return id
}

// isGitHub reports whether repo is an https URL of github.com.
func isGitHub(repo string) bool {
	u, err := url.Parse(repo)
	return err == nil && u.Scheme == "https" && strings.EqualFold(u.Hostname(), "github.com")
}

// Has reports whether the session has a stand-in for repo.
func (gs *GitSet) Has(repo string) bool {
	id := RepoID(repo)
	return slices.ContainsFunc(gs.snapshot(), func(g *GitRemote) bool { return RepoID(g.repo) == id })
}

// alias makes the stand-in of repo reachable under this spelling too. It reports false when the set has no stand-in
// for repo.
func (gs *GitSet) alias(repo string) bool {
	id, spelling := RepoID(repo), NormalizeRepo(CleanRepo(repo))
	gs.mu.Lock()
	defer gs.mu.Unlock()
	for _, g := range gs.remotes {
		if RepoID(g.repo) != id {
			continue
		}
		if !slices.Contains(g.spellings, spelling) {
			g.spellings = append(g.spellings, spelling)
		}
		return true
	}
	return false
}

// AddSpellings makes every GitHub URL in command reach its repo's stand-in, where the set has one, however the URL
// is capitalized.
func (gs *GitSet) AddSpellings(command string) {
	for _, repo := range gitHubSpellings(command) {
		gs.alias(repo)
	}
}

// Provision mirrors repo on the host and creates its stand-in in the sandbox, unless the session already has one.
// From then on git in the sandbox reads and pushes repo through the stand-in (gitConfig).
func (gs *GitSet) Provision(ctx context.Context, s Session, repo string) error {
	gs.provMu.Lock()
	defer gs.provMu.Unlock()
	if gs.alias(repo) {
		return nil
	}
	token := gs.token
	if gs.tokens != nil {
		token = gs.tokens.Token(ctx)
	}
	g, err := newGitRemote(RunSpec{Repo: repo, GitDir: gs.dir, GitToken: token, GitTokens: gs.tokens, RunID: gs.runID}, false)
	if err != nil {
		return err
	}
	if err := checkSandboxGit(ctx, s); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.prepareStandIn(ctx, s); err != nil {
		return err
	}
	g.refreshed = time.Now()
	gs.add(g)
	return nil
}

// checkSandboxGit reports why the sandbox cannot use a stand-in added later: it has no git, or one that ignores
// the GIT_CONFIG_* variables (older than 2.31).
func checkSandboxGit(ctx context.Context, s Session) error {
	res, err := s.Exec(ctx, "git --version", nil, gitTimeout)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return errors.New("git is not installed in the sandbox; install it in a separate command first")
	}
	// "git version 2.39.5 (Apple Git-154)"
	if f := strings.Fields(res.Stdout); len(f) >= 3 {
		v := strings.SplitN(f[2], ".", 3)
		major, _ := strconv.Atoi(v[0])
		minor := 0
		if len(v) > 1 {
			minor, _ = strconv.Atoi(v[1])
		}
		if major > 0 && (major < 2 || major == 2 && minor < 31) {
			return fmt.Errorf("the sandbox has git %s; hal needs git 2.31 or newer there", f[2])
		}
	}
	return nil
}

// named says which repo err is about when the session has more than one.
func named(g *GitRemote, several bool, err error) error {
	if err == nil || !several {
		return err
	}
	return fmt.Errorf("%s: %w", g.Repo(), err)
}

// Refresh refreshes every remote (GitRemote.Refresh) and returns their errors.
func (gs *GitSet) Refresh(ctx context.Context, s Session) error {
	remotes := gs.snapshot()
	var errs []error
	for _, g := range remotes {
		errs = append(errs, named(g, len(remotes) > 1, g.Refresh(ctx, s)))
	}
	return errors.Join(errs...)
}

// Sync forwards the pushes of every remote (GitRemote.Sync) and returns their errors. With more than one remote
// each line and error starts with the repo it is about.
func (gs *GitSet) Sync(ctx context.Context, s Session, allow func(command string) error) ([]string, error) {
	remotes := gs.snapshot()
	var all []string
	var errs []error
	for _, g := range remotes {
		lines, err := g.Sync(ctx, s, allow)
		for _, line := range lines {
			if len(remotes) > 1 {
				line = g.Repo() + ": " + line
			}
			all = append(all, line)
		}
		errs = append(errs, named(g, len(remotes) > 1, err))
	}
	return all, errors.Join(errs...)
}

// gitConfig is the git settings (key, value) that make git in the sandbox use the stand-in wherever a command or a
// clone's recorded URL names the repo of a remote. Git takes the longest matching insteadOf prefix, so both
// forms of a URL (with and without .git) reach the stand-in, for every spelling of the repo.
func (gs *GitSet) gitConfig(workdir string) [][2]string {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	var settings [][2]string
	for _, g := range gs.remotes {
		p := path.Join(workdir, g.standIn)
		for _, base := range g.spellings {
			settings = append(settings,
				[2]string{"url." + p + ".insteadOf", base + ".git"},
				[2]string{"url." + strings.TrimSuffix(p, ".git") + ".insteadOf", base},
			)
		}
	}
	return settings
}

// appendGitConfig adds settings to env as GIT_CONFIG_* entries, after the ones env already holds.
func appendGitConfig(env []string, settings [][2]string) []string {
	if len(settings) == 0 {
		return env
	}
	n := 0
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GIT_CONFIG_COUNT="); ok {
			n, _ = strconv.Atoi(v)
		}
	}
	for i, kv := range settings {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", n+i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", n+i, kv[1]))
	}
	return append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", n+len(settings)))
}

// gitConfigExports is the shell lines that export settings as GIT_CONFIG_* entries, after the ones already set.
func gitConfigExports(settings [][2]string) string {
	if len(settings) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("_hal_n=${GIT_CONFIG_COUNT:-0}\n")
	for i, kv := range settings {
		fmt.Fprintf(&b, "export \"GIT_CONFIG_KEY_$((_hal_n+%d))=\"%s \"GIT_CONFIG_VALUE_$((_hal_n+%d))=\"%s\n", i, shQuote(kv[0]), i, shQuote(kv[1]))
	}
	fmt.Fprintf(&b, "export GIT_CONFIG_COUNT=$((_hal_n+%d))\nunset _hal_n\n", len(settings))
	return b.String()
}

var gitHubRepoRE = regexp.MustCompile(`https://github\.com/([A-Za-z0-9][A-Za-z0-9._-]*)/([A-Za-z0-9._-]+)`)

// GitHubRepos returns the GitHub repositories that command names by their https URL, each once (RepoID) as
// https://github.com/<owner>/<repo> in its first spelling, in order of first appearance. A URL that goes on after
// the repo (an issue, a release download) does not name a repo to fetch.
func GitHubRepos(command string) []string {
	var repos []string
	for _, repo := range gitHubSpellings(command) {
		id := RepoID(repo)
		if !slices.ContainsFunc(repos, func(r string) bool { return RepoID(r) == id }) {
			repos = append(repos, repo)
		}
	}
	return repos
}

// gitHubSpellings is every distinct spelling of the URLs that GitHubRepos reads from command.
func gitHubSpellings(command string) []string {
	var repos []string
	for _, m := range gitHubRepoRE.FindAllStringSubmatchIndex(command, -1) {
		owner, name := command[m[2]:m[3]], strings.TrimSuffix(command[m[4]:m[5]], ".git")
		if name == "" || name == "." || name == ".." {
			continue
		}
		if rest := strings.TrimPrefix(command[m[1]:], "/"); rest != "" && !strings.ContainsRune(" \t\n\"'`;&|()<>", rune(rest[0])) {
			continue
		}
		if repo := "https://github.com/" + owner + "/" + name; !slices.Contains(repos, repo) {
			repos = append(repos, repo)
		}
	}
	return repos
}

// GitHolder is implemented by sessions that can have stand-in origins.
type GitHolder interface {
	Git() *GitSet
}

// GitOf returns the stand-in remotes of a session, or nil when it cannot have any (no RunSpec.GitDir).
func GitOf(s Session) *GitSet {
	if h, ok := s.(GitHolder); ok {
		return h.Git()
	}
	return nil
}

// gitAttacher is implemented by the sessions of the backends, which seeding gives their remotes.
type gitAttacher interface {
	attachGit(*GitSet)
}

// Repo is the cleaned repo name for messages (CleanRepo).
func (g *GitRemote) Repo() string { return CleanRepo(g.repo) }

// newGitRemote returns the remote of rs.Repo. The primary remote is the node's repo, whose stand-in is the origin of
// the workdir's clone; every other repo gets a stand-in and a transfer directory named after it.
func newGitRemote(rs RunSpec, primary bool) (*GitRemote, error) {
	// Only a local path and an https URL are fetched and pushed on the host: no other transport (ext::, ssh, file
	// URLs with helpers) can run a command there.
	if !filepath.IsAbs(rs.Repo) {
		if u, err := url.Parse(rs.Repo); err != nil || u.Scheme != "https" || u.Host == "" {
			return nil, fmt.Errorf("unsupported git repository %q: use an https URL or an absolute path", CleanRepo(rs.Repo))
		}
	}
	mirror, err := mirrorPath(rs.GitDir, rs.Repo)
	if err != nil {
		return nil, err
	}
	g := &GitRemote{
		repo: rs.Repo, token: rs.GitToken, tokens: rs.GitTokens, mirror: mirror, id: rs.RunID, standIn: standInDir, xfer: xferDir, pushTo: "origin",
		spellings: []string{NormalizeRepo(CleanRepo(rs.Repo))},
	}
	if !primary {
		key, _ := repoKey(rs.Repo) // mirrorPath accepted it
		g.standIn, g.xfer = ".hal/origins/"+key+".git", ".hal/xfer-"+strings.ReplaceAll(key, "/", "__")
		g.pushTo = g.Repo()
	}
	return g, nil
}

// repoKey is the name of repo in paths: its cleaned form, for a GitHub repo its RepoID, with every other character
// replaced.
func repoKey(repo string) (string, error) {
	clean := CleanRepo(repo)
	if isGitHub(clean) {
		clean = RepoID(clean)
	}
	var b strings.Builder
	for _, r := range clean {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_', r == '/':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	name := strings.Trim(b.String(), "/")
	if name == "" || strings.Contains(name, "..") {
		return "", fmt.Errorf("invalid repo %q", CleanRepo(repo))
	}
	return name, nil
}

// mirrorPath is the directory of the bare mirror of repo under dir.
func mirrorPath(dir, repo string) (string, error) {
	name, err := repoKey(repo)
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, filepath.FromSlash(name)+".git")
	if rel, err := filepath.Rel(dir, p); err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("invalid repo %q", CleanRepo(repo))
	}
	return p, nil
}

// mirrorLocks serializes the host's operations on one mirror: several sessions share it.
var mirrorLocks sync.Map // path -> *sync.Mutex

func lockMirror(path string) (unlock func()) {
	mu, _ := mirrorLocks.LoadOrStore(path, new(sync.Mutex))
	m := mu.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// hostError is a failed git command on the host. Message is its stderr, without the token.
type hostError struct {
	args    string
	message string
	stdout  string
	err     error
}

func (e *hostError) Error() string { return "git " + e.args + ": " + e.message }
func (e *hostError) Unwrap() error { return e.err }

func (g *GitRemote) redact(s string) string {
	if g.token == "" {
		return s
	}
	cred := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + g.token))
	return strings.NewReplacer(g.token, Redacted, cred, Redacted).Replace(s)
}

// hostGit runs git on the host in dir ("" for the current directory) and returns its stdout. A command that GitHub
// refused for its credentials runs once more when the user has another token by now. The caller holds g.mu.
func (g *GitRemote) hostGit(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	out, err := g.hostGitOnce(ctx, dir, stdin, args...)
	var he *hostError
	if errors.As(err, &he) && g.renewToken(ctx, he.message) {
		return g.hostGitOnce(ctx, dir, stdin, args...)
	}
	return out, err
}

// renewToken replaces a token that GitHub rejected (message is git's error) by the one the user has now. It reports
// whether the token changed.
func (g *GitRemote) renewToken(ctx context.Context, message string) bool {
	if g.tokens == nil || !g.credentialed() || !authFailure(message) {
		return false
	}
	fresh := g.tokens.Renew(ctx, g.token)
	if fresh == g.token {
		return false
	}
	g.token = fresh
	return true
}

// hostGitOnce runs git on the host. Only here the token is handed to git, as a transient config entry of the process.
func (g *GitRemote) hostGitOnce(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	args = append([]string{"-c", "core.hooksPath=/dev/null", "-c", "protocol.ext.allow=never"}, args...)
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // the arguments are built by this package
	cmd.Dir = dir
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	if g.token != "" && g.credentialed() {
		cred := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + g.token))
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+cred)
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(g.redact(errb.String()))
		if msg == "" {
			msg = err.Error()
		}
		name := ""
		if len(args) > 0 {
			name = args[0]
			if name == "-c" && len(args) > 2 {
				name = args[2]
			}
		}
		return out.Bytes(), &hostError{args: name, message: msg, stdout: g.redact(out.String()), err: err}
	}
	return out.Bytes(), nil
}

// credentialed reports whether the token goes to the repo's host: only github.com ever gets it.
func (g *GitRemote) credentialed() bool {
	return isGitHub(g.repo)
}

// mirrorGit runs git in the mirror.
func (g *GitRemote) mirrorGit(ctx context.Context, args ...string) ([]byte, error) {
	return g.hostGit(ctx, g.mirror, nil, args...)
}

// updateMirror creates the mirror or brings it up to date with GitHub. The caller holds the mirror lock.
func (g *GitRemote) updateMirror(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(g.mirror, "HEAD")); err != nil {
		if err := os.MkdirAll(filepath.Dir(g.mirror), 0o700); err != nil {
			return err
		}
		_, err := g.hostGit(ctx, "", nil, "clone", "--bare", "--quiet", "--", g.repo, g.mirror)
		return err
	}
	if _, err := g.mirrorGit(ctx, "fetch", "--quiet", "--prune", "--force", g.repo, "+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*"); err != nil {
		return err
	}
	// A fetch leaves HEAD alone. The default branch may have changed on GitHub, and it is the branch Sync refuses to push.
	out, err := g.hostGit(ctx, "", nil, "ls-remote", "--symref", g.repo, "HEAD")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if ref, ok := strings.CutPrefix(strings.TrimSuffix(line, "\tHEAD"), "ref: "); ok && strings.HasPrefix(ref, "refs/heads/") {
			_, err = g.mirrorGit(ctx, "symbolic-ref", "HEAD", ref)
			return err
		}
	}
	return nil
}

// mirrorHeads maps the mirror's branches to their commits and reads its default branch.
func (g *GitRemote) mirrorHeads(ctx context.Context) (map[string]string, error) {
	out, err := g.mirrorGit(ctx, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads")
	if err != nil {
		return nil, err
	}
	heads := map[string]string{}
	for line := range strings.SplitSeq(string(out), "\n") {
		sha, ref, ok := strings.Cut(strings.TrimSpace(line), " ")
		if name, found := strings.CutPrefix(ref, "refs/heads/"); ok && found {
			heads[name] = sha
		}
	}
	def, err := g.mirrorGit(ctx, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return nil, err
	}
	g.defaultBranch = strings.TrimSpace(string(def))
	return heads, nil
}

// existing returns the distinct values of shas that are commits in the mirror.
func (g *GitRemote) existing(ctx context.Context, shas map[string]string) []string {
	seen := map[string]bool{}
	var in strings.Builder
	for _, sha := range shas {
		if !seen[sha] {
			seen[sha] = true
			in.WriteString(sha + "\n")
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out, err := g.hostGit(ctx, g.mirror, []byte(in.String()), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil
	}
	var have []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if sha, typ, ok := strings.Cut(line, " "); ok && typ == "commit" {
			have = append(have, sha)
		}
	}
	sort.Strings(have)
	return have
}

// tempBundle returns the path of a new empty host file for a bundle and a function that removes it.
func tempBundle() (string, func(), error) {
	f, err := os.CreateTemp("", "hal-git-*.bundle")
	if err != nil {
		return "", nil, err
	}
	name := f.Name()
	_ = f.Close()
	return name, func() { _ = os.Remove(name) }, nil
}

// plan is what has to reach the stand-in for its branches to equal the mirror's.
type plan struct {
	want    map[string]string
	changed []string // branches whose commit differs from the stand-in's, or that it lacks
	deleted []string // branches the stand-in has and GitHub does not
	// bundle is the host file holding the commits the stand-in lacks; empty when it lacks none.
	bundle string
	drop   func()
}

func (p *plan) release() {
	if p.drop != nil {
		p.drop()
	}
}

// hostPlan compares the mirror (fetched first when fetch is set) with the branches current of the stand-in and bundles
// the commits the stand-in lacks. With haves, only the commits that current does not reach are bundled: the stand-in
// is assumed to hold current's commits.
func (g *GitRemote) hostPlan(ctx context.Context, fetch, haves bool, current map[string]string) (*plan, error) {
	defer lockMirror(g.mirror)()
	if fetch {
		if err := g.updateMirror(ctx); err != nil {
			return nil, err
		}
	}
	want, err := g.mirrorHeads(ctx)
	if err != nil {
		return nil, err
	}
	p := &plan{want: want}
	for b, sha := range want {
		if current[b] != sha {
			p.changed = append(p.changed, b)
		}
	}
	for b := range current {
		if _, ok := want[b]; !ok {
			p.deleted = append(p.deleted, b)
		}
	}
	sort.Strings(p.changed)
	sort.Strings(p.deleted)
	if len(p.changed) == 0 {
		return p, nil
	}
	var have []string
	if haves {
		have = g.existing(ctx, current)
	}
	tips := make([]string, len(p.changed))
	refs := make([]string, len(p.changed))
	for i, b := range p.changed {
		tips[i], refs[i] = want[b], "refs/heads/"+b
	}
	if len(have) > 0 {
		out, err := g.mirrorGit(ctx, append(append([]string{"rev-list", "-n1"}, tips...), append([]string{"--not"}, have...)...)...)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(out)) == "" {
			return p, nil
		}
		refs = append(refs, "--not")
		refs = append(refs, have...)
	}
	file, drop, err := tempBundle()
	if err != nil {
		return nil, err
	}
	p.bundle, p.drop = file, drop
	if _, err := g.mirrorGit(ctx, append([]string{"bundle", "create", "--quiet", file}, refs...)...); err != nil {
		p.release()
		return nil, err
	}
	return p, nil
}

// sandboxFailure is a script in the sandbox that did not succeed.
type sandboxFailure struct {
	code int
	msg  string
}

func (e *sandboxFailure) Error() string { return e.msg }

// exitMissing is the exit status of the stand-in scripts when a commit they were told to use is not there.
const exitMissing = 3

// runSandbox runs a script in the sandbox workdir.
func runSandbox(ctx context.Context, s Session, script string) (ExecResult, error) {
	res, err := s.Exec(ctx, "set -e\n"+script, nil, gitTimeout)
	if err != nil {
		return res, err
	}
	if res.TimedOut {
		return res, &sandboxFailure{-1, "timed out"}
	}
	if res.ExitCode != 0 {
		msg := oneLine(res.Stderr)
		if msg == "" {
			msg = fmt.Sprintf("exit %d", res.ExitCode)
		}
		return res, &sandboxFailure{res.ExitCode, msg}
	}
	return res, nil
}

// putFile copies the host file local to the workdir-relative path remote in chunks of at most MaxFileSize, the most
// WriteFile accepts, then joins the chunks in the sandbox. The chunks go through the workdir-relative directory dir.
func putFile(ctx context.Context, s Session, log RunLog, local, remote, dir string) error {
	f, err := os.Open(local) //nolint:gosec // local is a bundle this package created
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	logStep(log, fmt.Sprintf("Sending %s to the sandbox (%d bytes)", path.Base(remote), st.Size()), nil)
	if _, err := runSandbox(ctx, s, "mkdir -p "+dir+"\nrm -f "+dir+"/part-*\n"); err != nil {
		return err
	}
	buf := make([]byte, max(1, min(st.Size(), MaxFileSize)))
	var parts int
	for {
		n, err := io.ReadFull(f, buf)
		if n > 0 {
			if werr := s.WriteFile(ctx, fmt.Sprintf("%s/part-%05d", dir, parts), buf[:n]); werr != nil {
				return werr
			}
			parts++
		}
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			return err
		}
	}
	join := "cat " + dir + "/part-* > " + shQuote(remote)
	if parts == 0 {
		join = ": > " + shQuote(remote)
	}
	_, err = runSandbox(ctx, s, join+"\nrm -f "+dir+"/part-*\n")
	return err
}

// standInPath is the absolute path of the stand-in in the sandbox.
func (g *GitRemote) standInPath(s Session) string { return path.Join(s.Workdir(), g.standIn) }

// converge brings the stand-in's branches to the mirror's (fetched from GitHub first when fetch is set). current maps
// the stand-in's branches to their commits, which it is assumed to hold. With cas, a branch that moved away from current
// meanwhile (a push of the agent) is left alone and returned in skipped. It returns the mirror's branches.
func (g *GitRemote) converge(ctx context.Context, s Session, log RunLog, current map[string]string, fetch, cas bool) (map[string]string, map[string]bool, error) {
	haves := true
	for {
		p, err := g.hostPlan(ctx, fetch, haves, current)
		if err != nil {
			return nil, nil, err
		}
		skipped, err := g.applyPlan(ctx, s, log, p, current, cas)
		p.release()
		var sf *sandboxFailure
		if err != nil && haves && errors.As(err, &sf) {
			// The stand-in does not hold what it was assumed to hold: send everything.
			haves, fetch = false, false
			continue
		}
		return p.want, skipped, err
	}
}

// applyPlan unpacks the bundle of p in the stand-in and sets its branches. All commits are checked before any branch
// moves.
func (g *GitRemote) applyPlan(ctx context.Context, s Session, log RunLog, p *plan, current map[string]string, cas bool) (map[string]bool, error) {
	if len(p.changed) == 0 && len(p.deleted) == 0 {
		return nil, nil
	}
	var sb strings.Builder
	sb.WriteString("trap 'rm -rf " + g.xfer + "' EXIT\n")
	if p.bundle != "" {
		remote := path.Join(s.Workdir(), g.xfer, "in.bundle")
		if err := putFile(ctx, s, log, p.bundle, g.xfer+"/in.bundle", g.xfer); err != nil {
			return nil, err
		}
		sb.WriteString("git -C " + g.standIn + " bundle unbundle " + shQuote(remote) + " >/dev/null\n")
	}
	for _, b := range p.changed {
		sb.WriteString("git -C " + g.standIn + " cat-file -e " + shQuote(p.want[b]+"^{commit}") + " || exit " + fmt.Sprint(exitMissing) + "\n")
	}
	for _, b := range p.changed {
		ref := shQuote("refs/heads/" + b)
		cmd := "git -C " + g.standIn + " update-ref " + ref + " " + p.want[b]
		if cas {
			cmd += " " + shQuote(current[b])
		}
		sb.WriteString(skipOnFail(cmd, b, cas))
	}
	for _, b := range p.deleted {
		ref := shQuote("refs/heads/" + b)
		cmd := "git -C " + g.standIn + " update-ref -d " + ref
		if cas {
			cmd += " " + shQuote(current[b])
		}
		sb.WriteString(skipOnFail(cmd, b, cas))
	}
	res, err := runSandbox(ctx, s, sb.String())
	if err != nil {
		return nil, err
	}
	skipped := map[string]bool{}
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		if name, ok := strings.CutPrefix(line, "skip "); ok {
			skipped[name] = true
		}
	}
	return skipped, nil
}

// skipOnFail wraps a ref update whose failure means the agent moved the branch: it is reported, not an error.
func skipOnFail(cmd, branch string, cas bool) string {
	if !cas {
		return cmd + "\n"
	}
	return cmd + " || printf 'skip %s\\n' " + shQuote(branch) + "\n"
}

// standInHeads lists the branches of the stand-in. Lines that are not valid are returned as bad, as they are.
func (g *GitRemote) standInHeads(ctx context.Context, s Session) (heads map[string]string, bad []string, err error) {
	res, err := runSandbox(ctx, s, "git -C "+g.standIn+" for-each-ref --format='%(objectname) %(refname)' refs/heads\n")
	if err != nil {
		return nil, nil, err
	}
	heads = map[string]string{}
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		sha, ref, ok := strings.Cut(line, " ")
		name, found := strings.CutPrefix(ref, "refs/heads/")
		if !ok || !found || !validSHA(sha) {
			bad = append(bad, line)
			continue
		}
		heads[name] = sha
	}
	return heads, bad, nil
}

func validSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// validBranch reports whether a branch name read from the sandbox is safe to pass on.
func validBranch(name string) bool {
	if name == "" || strings.Contains(name, "..") || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") ||
		strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".lock") {
		return false
	}
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '/', c == '-':
		default:
			return false
		}
	}
	return true
}

// refreshInterval is how long a successful Refresh makes the next ones do nothing. A variable so tests can turn it off.
var refreshInterval = 10 * time.Second

// Refresh fetches GitHub into the mirror and brings the stand-in's branches up to date. It does nothing when the
// last successful refresh is younger than refreshInterval.
func (g *GitRemote) Refresh(ctx context.Context, s Session) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if time.Since(g.refreshed) < refreshInterval {
		return nil
	}
	want, skipped, err := g.converge(ctx, s, nil, g.known, true, true)
	if err != nil {
		return err
	}
	// A branch the agent moved meanwhile keeps its old known value, so Sync treats the move as the agent's push and
	// the lease on the old value rejects it when GitHub moved too.
	for b := range skipped {
		if old, ok := g.known[b]; ok {
			want[b] = old
		} else {
			delete(want, b)
		}
	}
	g.known = want
	g.refreshed = time.Now()
	return nil
}

// Sync forwards what was pushed to the stand-in since the last sync to GitHub and returns one line per branch for
// the agent. allow decides on the equivalent command line (`git push origin <branch>` or
// `git push --force-with-lease origin <branch>`; a repo added with Provision is named by its URL instead of origin):
// a non-nil error refuses the push and its text is reported.
func (g *GitRemote) Sync(ctx context.Context, s Session, allow func(command string) error) ([]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	heads, bad, err := g.standInHeads(ctx, s)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, line := range bad {
		lines = append(lines, fmt.Sprintf("ignored invalid ref in the stand-in: %q", line))
	}
	var names []string
	for b, sha := range heads {
		switch {
		case g.known[b] == sha:
		case !validBranch(b):
			lines = append(lines, fmt.Sprintf("ignored branch %q: invalid name", b))
		default:
			names = append(names, b)
		}
	}
	sort.Strings(names)
	restore := map[string]string{}
	for _, b := range names {
		line, forced, ok := g.forward(ctx, s, b, g.known[b], heads[b], allow)
		if !ok {
			restore[b] = g.known[b]
			lines = append(lines, line)
			continue
		}
		old, sha := g.known[b], heads[b]
		g.known[b] = sha
		switch {
		case old == "":
			line = fmt.Sprintf("pushed %s to %s (new branch, %s)", b, g.Repo(), short(sha))
		case forced:
			line = fmt.Sprintf("pushed %s to %s (forced, %s...%s)", b, g.Repo(), short(old), short(sha))
		default:
			line = fmt.Sprintf("pushed %s to %s (%s..%s)", b, g.Repo(), short(old), short(sha))
		}
		lines = append(lines, line)
	}
	var gone []string
	for b := range g.known {
		if _, ok := heads[b]; !ok && validBranch(b) {
			gone = append(gone, b)
		}
	}
	sort.Strings(gone)
	for _, b := range gone {
		restore[b] = g.known[b]
		lines = append(lines, "deleting branches on GitHub is not supported; restored "+b)
	}
	if len(restore) > 0 {
		if err := restoreBranches(ctx, s, g.standIn, restore); err != nil {
			return lines, err
		}
	}
	return lines, nil
}

func short(sha string) string { return sha[:min(7, len(sha))] }

// restoreBranches sets the branches of the stand-in at the workdir-relative dir back to the given commits (deleting
// those with an empty one).
func restoreBranches(ctx context.Context, s Session, dir string, to map[string]string) error {
	var sb strings.Builder
	for b, sha := range to {
		ref := shQuote("refs/heads/" + b)
		if sha == "" {
			sb.WriteString("git -C " + dir + " update-ref -d " + ref + "\n")
		} else {
			sb.WriteString("git -C " + dir + " update-ref " + ref + " " + shQuote(sha) + "\n")
		}
	}
	_, err := runSandbox(ctx, s, sb.String())
	return err
}

// forward pushes one branch of the stand-in, now at sha, to GitHub. old is where GitHub's branch was when the
// stand-in last matched it ("" for a new branch). When it does not push, line says why.
func (g *GitRemote) forward(ctx context.Context, s Session, b, old, sha string, allow func(string) error) (line string, forced, ok bool) {
	if b == g.defaultBranch {
		return "refused: pushing to the default branch " + b + " is not allowed; push a branch and open a pull request", false, false
	}
	local := "refs/sandbox/" + g.id + "/" + b
	var bundle []byte
	transfer := !g.reachable(ctx, sha)
	if transfer {
		var err error
		if bundle, err = g.bundleFrom(ctx, s, b); err != nil {
			if errors.Is(err, ErrTooLarge) {
				return fmt.Sprintf("new commits on %s are larger than 10 MB; not pushed", b), false, false
			}
			return fmt.Sprintf("not pushed %s: %s", b, oneLine(err.Error())), false, false
		}
	}
	defer lockMirror(g.mirror)()
	if transfer {
		defer func() { _, _ = g.mirrorGit(context.WithoutCancel(ctx), "update-ref", "-d", local) }()
		if err := g.fetchBundle(ctx, bundle, b, local, sha); err != nil {
			return fmt.Sprintf("not pushed %s: %s", b, oneLine(err.Error())), false, false
		}
	}
	if old != "" {
		_, err := g.mirrorGit(ctx, "merge-base", "--is-ancestor", old, sha)
		forced = err != nil
	}
	cmd := "git push " + g.pushTo + " " + b
	if forced {
		cmd = "git push --force-with-lease " + g.pushTo + " " + b
	}
	if err := allow(cmd); err != nil {
		return "refused: " + oneLine(err.Error()), forced, false
	}
	_, err := g.mirrorGit(ctx, "push", "--porcelain", "--force-with-lease=refs/heads/"+b+":"+old, g.repo, sha+":refs/heads/"+b)
	if err != nil {
		return "rejected " + b + ": " + pushReason(err), forced, false
	}
	return "", forced, true
}

// reachable reports whether the mirror holds sha as part of GitHub's branches or tags: only then it needs no transfer.
func (g *GitRemote) reachable(ctx context.Context, sha string) bool {
	defer lockMirror(g.mirror)()
	out, err := g.mirrorGit(ctx, "rev-list", "-n1", sha, "--not", "--branches", "--tags")
	return err == nil && strings.TrimSpace(string(out)) == ""
}

// bundleFrom reads a bundle of branch b without the commits GitHub's branches already have.
func (g *GitRemote) bundleFrom(ctx context.Context, s Session, b string) ([]byte, error) {
	seen := map[string]bool{}
	var not strings.Builder
	for _, sha := range g.known {
		if !seen[sha] {
			seen[sha] = true
			not.WriteString(" --not " + shQuote(sha))
		}
	}
	remote := g.xfer + "/out.bundle"
	abs := shQuote(path.Join(s.Workdir(), remote))
	create := "mkdir -p " + g.xfer + "\nrm -f " + abs + "\ngit -C " + g.standIn + " bundle create --quiet " + abs + " " + shQuote("refs/heads/"+b)
	defer func() { _, _ = runSandbox(context.WithoutCancel(ctx), s, "rm -rf "+g.xfer) }()
	if _, err := runSandbox(ctx, s, create+not.String()+"\n"); err != nil {
		// The stand-in may have lost a commit it was assumed to hold: send the whole history.
		if _, err2 := runSandbox(ctx, s, create+"\n"); err2 != nil {
			return nil, err
		}
	}
	f, err := s.ReadFileRaw(ctx, remote)
	if err != nil {
		return nil, err
	}
	return f.Data, nil
}

// fetchBundle fetches branch b of a bundle from the sandbox into the mirror as ref and checks that it is at sha. The
// bundle is untrusted: its objects are checked, and nothing else in it is used.
func (g *GitRemote) fetchBundle(ctx context.Context, bundle []byte, b, ref, sha string) error {
	file, drop, err := tempBundle()
	if err != nil {
		return err
	}
	defer drop()
	if err := os.WriteFile(file, bundle, 0o600); err != nil {
		return err
	}
	if _, err := g.mirrorGit(ctx, "-c", "transfer.fsckObjects=true", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", file, "+refs/heads/"+b+":"+ref); err != nil {
		return err
	}
	got, err := g.mirrorGit(ctx, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil || strings.TrimSpace(string(got)) != sha {
		return errors.New("the branch changed while it was read")
	}
	return nil
}

// pushReason is the one-line reason of a failed push, for the agent.
func pushReason(err error) string {
	var he *hostError
	if !errors.As(err, &he) {
		return oneLine(err.Error())
	}
	reason := ""
	for line := range strings.SplitSeq(he.stdout, "\n") {
		if strings.HasPrefix(line, "!") {
			if f := strings.Split(line, "\t"); len(f) >= 3 {
				reason = strings.TrimSpace(f[2])
			}
		}
	}
	if reason == "" {
		return oneLine(he.message)
	}
	if strings.Contains(reason, "stale info") || strings.Contains(reason, "fetch first") || strings.Contains(reason, "already exists") {
		reason += "; run git fetch and rebase"
	}
	return reason
}
