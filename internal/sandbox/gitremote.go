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
	"sort"
	"strings"
	"sync"
	"time"
)

// Locations inside the sandbox workdir.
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
	id            string
	defaultBranch string
	// known maps branch to commit: the branches of GitHub as the host last saw them, which is also what the stand-in's
	// branches were set to. Whatever else the stand-in holds under refs/heads was pushed by the agent since.
	known     map[string]string
	refreshed time.Time
}

// GitHolder is implemented by sessions whose workdir has a stand-in origin.
type GitHolder interface {
	Git() *GitRemote
}

// GitOf returns the stand-in remote of a session, or nil when it has none (local clone, no repo).
func GitOf(s Session) *GitRemote {
	if h, ok := s.(GitHolder); ok {
		return h.Git()
	}
	return nil
}

// gitAttacher is implemented by the sessions of the backends, which seeding gives their remote.
type gitAttacher interface {
	attachGit(*GitRemote)
}

// Repo is the cleaned repo name for messages (CleanRepo).
func (g *GitRemote) Repo() string { return CleanRepo(g.repo) }

func newGitRemote(rs RunSpec) (*GitRemote, error) {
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
	return &GitRemote{repo: rs.Repo, token: rs.GitToken, mirror: mirror, id: rs.RunID}, nil
}

// mirrorPath is the directory of the bare mirror of repo under dir.
func mirrorPath(dir, repo string) (string, error) {
	var b strings.Builder
	for _, r := range CleanRepo(repo) {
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

// hostGit runs git on the host in dir ("" for the current directory) and returns its stdout. Only here the token is
// handed to git, as a transient config entry of the process.
func (g *GitRemote) hostGit(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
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
	u, err := url.Parse(g.repo)
	return err == nil && u.Scheme == "https" && strings.EqualFold(u.Hostname(), "github.com")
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
	_, err := g.mirrorGit(ctx, "fetch", "--quiet", "--prune", "--force", g.repo, "+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*")
	return err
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

// putFile copies the host file local to the workdir-relative path remote in chunks that every backend can write
// (the depot backend cannot write more per call), then joins the chunks in the sandbox.
func putFile(ctx context.Context, s Session, log RunLog, local, remote string) error {
	f, err := os.Open(local) //nolint:gosec // local is a bundle this package created
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if st, err := f.Stat(); err == nil {
		logStep(log, fmt.Sprintf("Sending %s to the sandbox (%d bytes)", path.Base(remote), st.Size()), nil)
	}
	if _, err := runSandbox(ctx, s, "mkdir -p "+xferDir+"\nrm -f "+xferDir+"/part-*\n"); err != nil {
		return err
	}
	buf := make([]byte, maxInlineWrite)
	var parts int
	for {
		n, err := io.ReadFull(f, buf)
		if n > 0 {
			if werr := s.WriteFile(ctx, fmt.Sprintf("%s/part-%05d", xferDir, parts), buf[:n]); werr != nil {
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
	join := "cat " + xferDir + "/part-* > " + shQuote(remote)
	if parts == 0 {
		join = ": > " + shQuote(remote)
	}
	_, err = runSandbox(ctx, s, join+"\nrm -f "+xferDir+"/part-*\n")
	return err
}

// standInPath is the absolute path of the stand-in in the sandbox.
func standInPath(s Session) string { return path.Join(s.Workdir(), standInDir) }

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
	sb.WriteString("trap 'rm -rf " + xferDir + "' EXIT\n")
	if p.bundle != "" {
		remote := path.Join(s.Workdir(), xferDir, "in.bundle")
		if err := putFile(ctx, s, log, p.bundle, xferDir+"/in.bundle"); err != nil {
			return nil, err
		}
		sb.WriteString("git -C " + standInDir + " bundle unbundle " + shQuote(remote) + " >/dev/null\n")
	}
	for _, b := range p.changed {
		sb.WriteString("git -C " + standInDir + " cat-file -e " + shQuote(p.want[b]+"^{commit}") + " || exit " + fmt.Sprint(exitMissing) + "\n")
	}
	for _, b := range p.changed {
		ref := shQuote("refs/heads/" + b)
		cmd := "git -C " + standInDir + " update-ref " + ref + " " + p.want[b]
		if cas {
			cmd += " " + shQuote(current[b])
		}
		sb.WriteString(skipOnFail(cmd, b, cas))
	}
	for _, b := range p.deleted {
		ref := shQuote("refs/heads/" + b)
		cmd := "git -C " + standInDir + " update-ref -d " + ref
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
	res, err := runSandbox(ctx, s, "git -C "+standInDir+" for-each-ref --format='%(objectname) %(refname)' refs/heads\n")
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
// `git push --force-with-lease origin <branch>`): a non-nil error refuses the push and its text is reported.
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
		if err := restoreBranches(ctx, s, restore); err != nil {
			return lines, err
		}
	}
	return lines, nil
}

func short(sha string) string { return sha[:min(7, len(sha))] }

// restoreBranches sets stand-in branches back to the given commits (deleting those with an empty one).
func restoreBranches(ctx context.Context, s Session, to map[string]string) error {
	var sb strings.Builder
	for b, sha := range to {
		ref := shQuote("refs/heads/" + b)
		if sha == "" {
			sb.WriteString("git -C " + standInDir + " update-ref -d " + ref + "\n")
		} else {
			sb.WriteString("git -C " + standInDir + " update-ref " + ref + " " + shQuote(sha) + "\n")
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
	cmd := "git push origin " + b
	if forced {
		cmd = "git push --force-with-lease origin " + b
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
	const remote = xferDir + "/out.bundle"
	abs := shQuote(path.Join(s.Workdir(), remote))
	create := "mkdir -p " + xferDir + "\nrm -f " + abs + "\ngit -C " + standInDir + " bundle create --quiet " + abs + " " + shQuote("refs/heads/"+b)
	defer func() { _, _ = runSandbox(context.WithoutCancel(ctx), s, "rm -rf "+xferDir) }()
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
