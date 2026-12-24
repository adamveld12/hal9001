package tools

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"hal9001/internal/sandbox"
	"hal9001/internal/spec"
)

// SandboxOptions configures SandboxProvider.
type SandboxOptions struct {
	// GitToken returns the token used to clone RunSpec.Repo and, on remote backends, to fetch and push on the host (it
	// never enters the sandbox); nil uses the user's `gh auth token`. It is asked once and its answer kept for every
	// sandbox, until GitHub rejects the token.
	GitToken func(ctx context.Context) string
	// Log returns the run log of one sandbox session (provisioning, every operation, teardown); nil keeps no log. For a
	// conversation's sandbox (rs.Conversation set) it opens a session that belongs to the conversation.
	Log func(ctx context.Context, rs RunSpec, info RunInfo) sandbox.RunLog
	// Keeper holds the sandbox of a run after the run ended, for the backend's keep_alive. Nil closes it with the run
	// (keep_alive is not applied); a conversation's sandbox then closes after every turn.
	Keeper *sandbox.Keeper
}

// maxReadBytes caps what fs_read returns in one call.
const maxReadBytes = 256 << 10

// SandboxProvider adds fs_read, fs_write, fs_list, fs_search and shell to runs whose node names a sandbox. The
// session is opened through m with the node's image, repo and ref and the node input as input.json. When the run
// ends, the sandbox stays in opt.Keeper for the backend's keep_alive and is then closed (a failed run keeps its
// workspace). A run that opens a workspace still held from an earlier phase of the same node run closes the held one
// first. For a conversation (RunSpec.Conversation) the provider returns a lease: see sandbox_lease.go.
// fs_write and shell approvals follow the sandbox's policy.
func SandboxProvider(m *sandbox.Manager, opt SandboxOptions) Provider {
	source := opt.GitToken
	if source == nil {
		source = sandbox.GitHubToken
	}
	p := &sandboxProvider{m: m, opt: opt, tokens: sandbox.NewTokenCache(source), workspaces: map[string]string{}}
	return p.provide
}

type sandboxProvider struct {
	m   *sandbox.Manager
	opt SandboxOptions
	// tokens keeps the git token (opt.GitToken) for every sandbox of the provider.
	tokens *sandbox.TokenCache

	mu sync.Mutex
	// workspaces maps the workspace key of a held run sandbox (the node run id) to its Keeper key (the agent run id).
	workspaces map[string]string
}

func (p *sandboxProvider) provide(ctx context.Context, run RunSpec) (Extension, error) {
	if run.Sandbox == "" {
		return Extension{}, nil
	}
	info := run.Info()
	var lg sandbox.RunLog
	if run.Conversation == nil && p.opt.Log != nil {
		lg = p.opt.Log(ctx, run, info)
	}
	policy, err := p.m.Policy(run.Sandbox)
	if err != nil {
		if lg != nil {
			lg.Add(sandbox.LogEntry{Kind: sandbox.KindLifecycle, Level: sandbox.LevelError, Title: "Sandbox policy is invalid: " + err.Error(), Error: err.Error()})
			lg.Update(sandbox.SessionUpdate{Status: sandbox.StatusFailed, Error: err.Error()})
		}
		return Extension{}, err
	}
	if run.Conversation != nil {
		return p.provideLease(ctx, run, policy)
	}
	// The workspace is keyed by the node run, so the propose and execute phases of an approve node share it.
	key := run.RunID
	if info.NodeRunID != "" {
		key = info.NodeRunID
	}
	p.releaseWorkspace(key)
	rs := p.runSpec(ctx, run, info, key)
	rs.Log = lg
	sess, err := p.m.Open(ctx, run.Sandbox, rs)
	if err != nil {
		return Extension{}, fmt.Errorf("sandbox %s: %w", run.Sandbox, err)
	}
	st := &sandboxTools{name: run.Sandbox, sess: sess, policy: policy, log: lg, standIn: standInRepo(run), remote: p.fetchesRepos(run.Sandbox), seeded: seededRepo(run), guardFiles: !run.ShellFileAccess}
	return Extension{
		Tools:     st.tools(),
		Sandbox:   sess,
		CloseWith: func(success bool) { p.endRun(ctx, run, key, sess, lg, success) },
	}, nil
}

// runSpec is the sandbox.RunSpec of a run: the node's image, repo and ref, the git token and the input as input.json.
// A sandbox without a repo that fetches repos on demand gets only the token cache: the host asks it at such a fetch.
func (p *sandboxProvider) runSpec(ctx context.Context, run RunSpec, info RunInfo, key string) sandbox.RunSpec {
	rs := sandbox.RunSpec{RunID: key, Image: run.Image, Repo: run.Repo, Ref: run.Ref}
	if len(info.Input) > 0 {
		rs.Input = info.Input
	}
	if run.Repo != "" {
		rs.GitToken = p.tokens.Token(ctx)
	}
	if run.Repo != "" || p.fetchesRepos(run.Sandbox) {
		rs.GitTokens = p.tokens
	}
	return rs
}

// fetchesRepos reports whether hal fetches the GitHub repositories that git commands in a sandbox of backend name.
func (p *sandboxProvider) fetchesRepos(backend string) bool {
	if backend == spec.SandboxLocal {
		return false
	}
	cfg, err := p.m.Config(backend)
	return err == nil && cfg.GitHubRepos
}

// keepAlive is how long the sandbox of backend stays after its run ended. fallback is used when the config cannot be read.
func (p *sandboxProvider) keepAlive(backend string, fallback time.Duration) time.Duration {
	cfg, err := p.m.Config(backend)
	if err != nil {
		return fallback
	}
	return cfg.KeepAlive.Std()
}

// releaseWorkspace closes the held sandbox of the workspace key, if there is one.
func (p *sandboxProvider) releaseWorkspace(key string) {
	p.mu.Lock()
	holdKey, ok := p.workspaces[key]
	delete(p.workspaces, key)
	p.mu.Unlock()
	if ok && p.opt.Keeper != nil {
		p.opt.Keeper.Release(holdKey)
	}
}

// endRun is the end of a run: the sandbox is held for keep_alive, or closed at once when that is 0 (or there is no Keeper).
func (p *sandboxProvider) endRun(ctx context.Context, run RunSpec, key string, sess sandbox.Session, lg sandbox.RunLog, success bool) {
	ttl := p.keepAlive(run.Sandbox, spec.DefaultSandboxKeepAlive.Std())
	if p.opt.Keeper == nil || ttl <= 0 {
		_ = sess.Close(context.WithoutCancel(ctx), success)
		return
	}
	if lg != nil {
		lg.Add(sandbox.LogEntry{
			Kind: sandbox.KindLifecycle, Title: "Run ended; sandbox kept for " + spec.Duration(ttl).String(),
			Fields: map[string]string{"keep_alive": spec.Duration(ttl).String(), "run_succeeded": fmt.Sprint(success)},
		})
	}
	p.opt.Keeper.Hold(run.RunID, sess, ttl, success)
	p.mu.Lock()
	for ws, holdKey := range p.workspaces {
		if !p.opt.Keeper.Holding(holdKey) {
			delete(p.workspaces, ws)
		}
	}
	p.workspaces[key] = run.RunID
	p.mu.Unlock()
}

type sandboxTools struct {
	name   string
	sess   sandbox.Session
	policy *sandbox.Policy
	log    sandbox.RunLog // may be nil
	// logFn, when set, returns the log to write to (a lease changes it with its sandbox) and replaces log.
	logFn func() sandbox.RunLog
	// lease marks a conversation's sandbox, whose workdir can change when it is recreated: the tool descriptions
	// then do not name it.
	lease bool
	// guardFiles makes shell refuse commands that read or edit files by hand (shellFileAccess).
	guardFiles bool
	// standIn is the repo whose stand-in origin the clone has (a repo on a remote backend); empty otherwise.
	standIn string
	// remote marks a sandbox on a remote backend with github_repos on: hal fetches the GitHub repositories its git
	// commands name, after the user approved each one.
	remote bool
	// seeded is the node's repo (seededRepo), which needs no approval; empty without one.
	seeded string
	gmu    sync.Mutex
	// granted holds, by sandbox.RepoID, the repositories the user approved fetching. It outlives a conversation's
	// sandbox.
	granted map[string]bool
	// pushGranted holds, by sandbox.RepoID, the fetched repositories the user approved pushing to, for as long as
	// granted.
	pushGranted map[string]bool
}

// seededRepo is the sandbox.RepoID of the node's repo; empty without one.
func seededRepo(run RunSpec) string {
	return sandbox.RepoID(run.Repo)
}

// gitSet is the stand-in remotes of the sandbox the tools have now, without creating one; nil when there are none.
func (s *sandboxTools) gitSet() *sandbox.GitSet {
	if l, ok := s.sess.(*lease); ok {
		return sandbox.GitOf(l.current())
	}
	return sandbox.GitOf(s.sess)
}

// repos returns the GitHub repositories a git command has hal fetch: those it names and, in a remote sandbox, those
// with a leftover stand-in in g, whose clones work only through one. g may be nil.
func (s *sandboxTools) repos(command string, g *sandbox.GitSet) []string {
	repos := sandbox.GitHubRepos(command)
	if s.remote && g != nil {
		for _, repo := range g.Leftovers() {
			id := sandbox.RepoID(repo)
			if !slices.ContainsFunc(repos, func(r string) bool { return sandbox.RepoID(r) == id }) {
				repos = append(repos, repo)
			}
		}
	}
	return repos
}

// ungranted returns the GitHub repositories hal would fetch for command (repos), but the user has not approved yet.
// Only a git command in a remote sandbox has any.
func (s *sandboxTools) ungranted(command string) []string {
	if !s.remote || !gitWord.MatchString(command) {
		return nil
	}
	repos := s.repos(command, s.gitSet())
	s.gmu.Lock()
	defer s.gmu.Unlock()
	var fresh []string
	for _, repo := range repos {
		if id := sandbox.RepoID(repo); id != s.seeded && !s.granted[id] {
			fresh = append(fresh, repo)
		}
	}
	return fresh
}

// provision gives the sandbox a stand-in for each GitHub repository of command (repos) that it lacks, when the user
// approved the repository earlier or approved this call, which grants them. It returns a line for the agent about
// each repository it did not fetch.
func (s *sandboxTools) provision(ctx context.Context, c Call, sess sandbox.Session, g *sandbox.GitSet, command string) []string {
	if !s.remote {
		return nil
	}
	approved := strings.HasPrefix(c.Approval, "approved")
	var lines []string
	decided := true
	for _, repo := range s.repos(command, g) {
		id := sandbox.RepoID(repo)
		s.gmu.Lock()
		granted := id == s.seeded || s.granted[id]
		if !granted && approved {
			if s.granted == nil {
				s.granted = map[string]bool{}
			}
			s.granted[id], granted = true, true
		}
		s.gmu.Unlock()
		switch {
		case granted:
			if err := g.Provision(ctx, sess, repo); err != nil {
				lines = append(lines, "fetch "+repo+" failed: "+err.Error())
			}
		case !g.Has(repo):
			decided = false
			lines = append(lines, "not fetched "+repo+": needs your approval")
		}
	}
	// Each leftover was approved and tried: a later command does not try a failed one again unless it names it.
	if decided {
		g.ForgetLeftovers()
	}
	// The command can spell a repository in more than the one way GitHubRepos returns.
	g.AddSpellings(command)
	return lines
}

// ungrantedPush returns the GitHub repositories that command visibly pushes to and the user has not approved pushing
// to yet. Only a command in a remote sandbox has any.
func (s *sandboxTools) ungrantedPush(command string) []string {
	if !s.remote {
		return nil
	}
	s.gmu.Lock()
	defer s.gmu.Unlock()
	var fresh []string
	for _, repo := range pushRepos(command) {
		if id := sandbox.RepoID(repo); id != s.seeded && !s.pushGranted[id] {
			fresh = append(fresh, repo)
		}
	}
	return fresh
}

// grantPushes records the user's approval of command, which visibly pushes to the repositories it names: from now
// on pushes to them follow the shell policy, whether or not this command had anything to push.
func (s *sandboxTools) grantPushes(command string) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	for _, repo := range pushRepos(command) {
		if s.pushGranted == nil {
			s.pushGranted = map[string]bool{}
		}
		s.pushGranted[sandbox.RepoID(repo)] = true
	}
}

// pushGrant requires the user's approval, once, for each repository that push names by URL (one added on demand):
// approving its fetch does not let the sandbox push to it.
func (s *sandboxTools) pushGrant(push string) error {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	for _, repo := range sandbox.GitHubRepos(push) {
		if !s.pushGranted[sandbox.RepoID(repo)] {
			// The command comes first: the git result line cuts off the end of a long message.
			return fmt.Errorf("run exactly `%s` so the user can approve it: pushing to %s needs the user's approval once", push, repo)
		}
	}
	return nil
}

// sensitiveShell is the Sensitive func of shell. The user chose to auto-approve every command the sandbox policy sends
// for approval, but not that hal fetches or pushes to a repository with their GitHub login.
func (s *sandboxTools) sensitiveShell(raw json.RawMessage) string {
	var a struct{ Command string }
	_ = json.Unmarshal(raw, &a)
	if pushes := s.ungrantedPush(a.Command); len(pushes) > 0 {
		return "the command pushes to repositories hal would forward to GitHub with your GitHub login: " + strings.Join(pushes, ", ")
	}
	if fresh := s.ungranted(a.Command); len(fresh) > 0 {
		return "hal would fetch repositories with your GitHub login: " + strings.Join(fresh, ", ")
	}
	return ""
}

// standInRepo names the repo the sandbox of run gets a stand-in origin for: a remote backend seeded with a repo.
func standInRepo(run RunSpec) string {
	if run.Repo == "" || run.Sandbox == spec.SandboxLocal {
		return ""
	}
	return sandbox.CleanRepo(run.Repo)
}

// annotate tells the sandbox log which tool call the session operations that follow belong to.
func annotate(ctx context.Context, c Call) context.Context {
	return sandbox.WithCall(ctx, sandbox.CallInfo{Tool: c.Name, Approval: c.Approval})
}

// blocked logs a call that was not run.
func (s *sandboxTools) blocked(b Blocked) {
	var a struct{ Command, Path string }
	_ = json.Unmarshal(b.Args, &a)
	// A user who denied a git command was asked about the leftovers too: do not ask again with every later one.
	if b.By == BlockedUser && gitWord.MatchString(a.Command) {
		if g := s.gitSet(); g != nil {
			g.ForgetLeftovers()
		}
	}
	lg := s.log
	if s.logFn != nil {
		lg = s.logFn()
	}
	if lg == nil {
		return
	}
	what := firstLine(a.Command)
	if what == "" {
		what = a.Path
	}
	e := sandbox.LogEntry{Kind: sandbox.KindDenied, Level: sandbox.LevelWarn, Tool: b.Tool, Command: a.Command, Path: a.Path}
	var prefix string
	switch b.By {
	case BlockedPolicy:
		prefix, e.Approval = "Denied by policy", "denied by policy: "+b.Reason
	case BlockedUser:
		prefix, e.Approval = "Denied by user", "denied by user"
		if b.Comment != "" {
			e.Approval += ": " + b.Comment
		}
	case BlockedExpired:
		prefix, e.Approval = "Approval expired", "expired: nobody approved it before the approval timeout"
	case BlockedReadOnly:
		prefix, e.Approval = "Not run (read-only run)", "not run: needs approval ("+b.Reason+") but this run is read-only"
	default:
		prefix, e.Level, e.Approval, e.Error = "Not run (approval failed)", sandbox.LevelError, "approval failed: "+b.Reason, b.Reason
	}
	e.Title = prefix + ": " + b.Tool + " " + what
	lg.Add(e)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	line, _, more := strings.Cut(s, "\n")
	if len(line) > 160 {
		line, more = strings.ToValidUTF8(line[:160], ""), true
	}
	if more {
		line += " …"
	}
	return line
}

func objSchema(required []string, props map[string]any) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

func (s *sandboxTools) tools() []Tool {
	ts := s.toolList()
	for i := range ts {
		ts[i].OnBlocked = s.blocked
	}
	return ts
}

func (s *sandboxTools) toolList() []Tool {
	where := fmt.Sprintf("in the %q sandbox workdir", s.name)
	if !s.lease {
		where += " " + s.sess.Workdir()
	}
	return []Tool{
		{
			Name: "fs_read",
			Description: "Read a text file " + where + " as numbered lines, each `anchor|text` (for example `12:a3f1|func main() {`), under a header with the " +
				"revision of the file (its SHA-256 hash). fs_write takes the anchors and the revision to change the file. " +
				fmt.Sprintf("Returns at most %d bytes; start_line and end_line read a part, and the result says where to continue. ", maxReadBytes) +
				"Secret values are replaced by " + sandbox.Redacted + "; a line that holds one is marked [secret: read-only] and cannot be replaced or deleted. " +
				"Paths are relative to the workdir; paths outside it are rejected.",
			InputSchema: objSchema([]string{"path"}, map[string]any{
				"path":       str("File path relative to the workdir."),
				"start_line": map[string]any{"type": "integer", "minimum": 1, "description": "First line to return (default 1)."},
				"end_line":   map[string]any{"type": "integer", "minimum": 1, "description": "Last line to return (default: the end of the file)."},
			}),
			Run: s.read,
		},
		{
			Name: "fs_write",
			Description: "Create, replace or edit a file " + where + ", creating parent directories. expected_hash is required: the revision of the file " +
				"from fs_read, or \"\" to create a file that does not exist yet (an existing file is never overwritten that way). Then send either " +
				"content, the complete new file, or edits, which change only the lines they name: each edit has an op (replace, delete, insert_before, " +
				"insert_after), a start anchor (replace and delete also take an end anchor) as fs_read shows them, and content. All anchors refer to the " +
				"file as you read it, so edits do not move each other, and they must not overlap. If the file changed since you read it, or an anchor does " +
				"not match its line, nothing is written: read the file again. Lines that fs_read marks as secret cannot be replaced or deleted. " +
				"Returns the new revision and the anchors of the changed lines, so you can go on editing without reading again. " +
				"Paths outside the workdir are rejected. May need the user's approval, which shows the diff of the real result.",
			InputSchema: writeSchema(),
			Policy:      s.writePolicy,
			Sensitive:   sensitiveWrite,
			Describe:    s.describeWrite,
			Run:         s.write,
		},
		{
			Name:        "fs_list",
			Description: "List a directory " + where + ". Directories are marked with a trailing slash.",
			InputSchema: objSchema(nil, map[string]any{
				"path": str("Directory relative to the workdir (default: the workdir)."),
			}),
			Run: s.list,
		},
		{
			Name: "fs_search",
			Description: "Search file contents " + where + " for a regular expression (extended syntax). Returns the matching lines of at most " +
				fmt.Sprintf("%d matches, grouped by file under the file's revision, each as `anchor|text` (the anchors fs_write takes); skips binary files and .git.", sandbox.MaxMatches),
			InputSchema: objSchema([]string{"pattern"}, map[string]any{
				"pattern": str("Regular expression."),
				"path":    str("File or directory to search, relative to the workdir (default: the workdir)."),
			}),
			Run: s.search,
		},
		{
			Name: "shell",
			Description: "Run a shell command (sh -c) " + where + "; the working directory is the workdir. Returns stdout, stderr and " +
				"the exit code; a non-zero exit is not a tool error. May need the user's approval." + s.guardFilesNote() + s.standInNote(),
			InputSchema: objSchema([]string{"command"}, map[string]any{
				"command":         str("The command line."),
				"stdin":           str("Optional text sent to the command's standard input."),
				"timeout_seconds": map[string]any{"type": "integer", "minimum": 1, "description": "Kill the command after this many seconds (default: the sandbox's command timeout)."},
			}),
			Policy:    s.shellPolicy,
			Sensitive: s.sensitiveShell,
			Describe:  s.describeShell,
			Run:       s.shell,
		},
	}
}

// guardFilesNote is the part of the shell description about shellFileAccess.
func (s *sandboxTools) guardFilesNote() string {
	if !s.guardFiles {
		return ""
	}
	return " Do not read or edit files with it: commands such as `cat FILE`, `sed -n`, `sed -i` or `echo ... > FILE` are refused; use fs_read and fs_write."
}

// standInNote is the part of the shell description about stand-in origins: the one of the node's repo, and those
// hal creates in a remote sandbox for the repositories that commands name.
func (s *sandboxTools) standInNote() string {
	const forwards = "after each command hal forwards branches pushed to it to GitHub (not the default branch, not tags, not branch deletions) " +
		"and reports the outcome under `git:`."
	var note string
	if s.standIn != "" {
		note = " `origin` in the clone is a stand-in for " + s.standIn + " with no GitHub credentials in the sandbox: " + forwards +
			" `git fetch` and `git pull` see GitHub's branches; use the GitHub tools for pull requests."
	}
	if s.remote {
		note += " The sandbox has no GitHub credentials. To use a GitHub repository, write its full https URL in the command (for example " +
			"`git clone https://github.com/OWNER/REPO DIR`, into a new directory): the user approves each new repository, then hal fetches it and " +
			"git in the sandbox reads and pushes it through a stand-in origin; "
		if s.standIn != "" {
			note += "pushes are forwarded as described above."
		} else {
			note += forwards
		}
		note += " The first push to such a repository must be run as `git push https://github.com/OWNER/REPO BRANCH` so the user can approve it."
	}
	return note
}

func decode(raw json.RawMessage, dst any) error {
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

func (s *sandboxTools) read(ctx context.Context, c Call) (Result, error) {
	ctx = annotate(ctx, c)
	var a struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := decodeStrict(c.Args, &a); err != nil {
		return Result{}, err
	}
	f, err := s.sess.ReadFileRaw(ctx, a.Path)
	if err != nil {
		return Result{}, err
	}
	text, err := renderRead(a.Path, f, a.StartLine, a.EndLine)
	if err != nil {
		return Result{}, err
	}
	return Result{Text: text}, nil
}

// diffSnippetLimit bounds the diff shown in an approval.
const diffSnippetLimit = 16 << 10

func (s *sandboxTools) list(ctx context.Context, c Call) (Result, error) {
	ctx = annotate(ctx, c)
	var a struct{ Path string }
	if err := decode(c.Args, &a); err != nil {
		return Result{}, err
	}
	ents, err := s.sess.List(ctx, a.Path)
	if err != nil {
		return Result{}, err
	}
	var b strings.Builder
	for _, e := range ents {
		if e.IsDir {
			fmt.Fprintf(&b, "%s/\n", e.Name)
		} else {
			fmt.Fprintf(&b, "%s\t%d bytes\n", e.Name, e.Size)
		}
	}
	if b.Len() == 0 {
		return Result{Text: "(empty directory)"}, nil
	}
	return Result{Text: b.String()}, nil
}

func (s *sandboxTools) search(ctx context.Context, c Call) (Result, error) {
	ctx = annotate(ctx, c)
	var a struct{ Pattern, Path string }
	if err := decode(c.Args, &a); err != nil {
		return Result{}, err
	}
	hits, err := s.sess.Search(ctx, a.Path, a.Pattern)
	if err != nil {
		return Result{}, err
	}
	if len(hits) == 0 {
		return Result{Text: "no matches"}, nil
	}
	return Result{Text: s.renderHits(ctx, hits)}, nil
}

func (s *sandboxTools) shellPolicy(raw json.RawMessage) (Verdict, string) {
	var a struct{ Command string }
	if json.Unmarshal(raw, &a) != nil {
		return VerdictAllow, ""
	}
	if s.guardFiles {
		if why := shellFileAccess(a.Command); why != "" {
			return VerdictDeny, why
		}
	}
	d := s.policy.Decide(sandbox.OpShell, map[string]any{"command": a.Command})
	if d.Action == "deny" {
		return VerdictDeny, fmt.Sprintf("shell command is denied by the %s sandbox policy: %s", s.name, d.Reason)
	}
	var facts []string
	fresh, pushes := s.ungranted(a.Command), s.ungrantedPush(a.Command)
	if len(fresh) > 0 {
		fact := "has hal fetch " + strings.Join(fresh, ", ") + " with your GitHub login and copy it into the sandbox"
		if g := s.gitSet(); g != nil {
			left := slices.DeleteFunc(g.Leftovers(), func(repo string) bool { return !slices.Contains(fresh, repo) })
			if len(left) > 0 {
				fact += "; the workdir has clones of " + strings.Join(left, ", ") + " from an earlier session, which hal will fetch again"
			}
		}
		facts = append(facts, fact)
	}
	if len(pushes) > 0 {
		facts = append(facts, "pushes to "+strings.Join(pushes, ", ")+"; hal will forward the branches the sandbox pushes to it to GitHub "+
			"with your GitHub login, from now on under the sandbox's shell policy")
	} else if len(fresh) > 0 {
		facts = append(facts, "pushes to it need a separate approval")
	}
	if len(facts) > 0 {
		return VerdictApprove, fmt.Sprintf("sandbox %s: run a shell command that %s (%s):\n\n%s", s.name, strings.Join(facts, "; "), d.Reason, a.Command)
	}
	if d.Action != "approve" {
		return VerdictAllow, d.Reason
	}
	return VerdictApprove, fmt.Sprintf("sandbox %s: run a shell command (%s):\n\n%s", s.name, d.Reason, a.Command)
}

func (s *sandboxTools) shell(ctx context.Context, c Call) (Result, error) {
	ctx = annotate(ctx, c)
	var a struct {
		Command        string `json:"command"`
		Stdin          string `json:"stdin"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := decode(c.Args, &a); err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(a.Command) == "" {
		return Result{}, errors.New("command is empty")
	}
	var stdin []byte
	if a.Stdin != "" {
		stdin = []byte(a.Stdin)
	}
	sess, err := s.session(ctx)
	if err != nil {
		return Result{}, err
	}
	g := sandbox.GitOf(sess)
	var gitLines []string
	if g != nil && gitWord.MatchString(a.Command) {
		gitLines = s.provision(ctx, c, sess, g, a.Command)
		if err := g.Refresh(ctx, sess); err != nil {
			gitLines = append(gitLines, "refresh failed: "+err.Error())
		}
	}
	res, err := sess.Exec(sandbox.WithStandIns(ctx), a.Command, stdin, time.Duration(a.TimeoutSeconds)*time.Second)
	if err != nil {
		return Result{}, err
	}
	text := FormatExec(res)
	if g != nil {
		lines, err := g.Sync(ctx, sess, s.allowPush(c, a.Command))
		gitLines = append(gitLines, lines...)
		if err != nil {
			gitLines = append(gitLines, "sync failed: "+err.Error())
		}
	}
	if len(gitLines) > 0 {
		text += "git:\n" + strings.Join(gitLines, "\n") + "\n"
	}
	return Result{Text: text}, nil
}

var (
	gitWord = regexp.MustCompile(`\bgit\b`)
	// pushWord finds a command line that visibly pushes. The user's approval of a command that does not say so
	// cannot authorize a push it makes behind the scenes.
	pushWord = regexp.MustCompile(`(?s)\bgit\b.*\bpush\b`)
	// urlText is a URL in a command line; the word push in one (a repo name) does not make the command a push.
	urlText = regexp.MustCompile(`https?://\S+`)
)

// visiblyPushes reports whether the command line itself says that it pushes.
func visiblyPushes(command string) bool {
	return pushWord.MatchString(urlText.ReplaceAllString(command, " "))
}

// pushRepos returns the GitHub repositories that a pushing command names.
func pushRepos(command string) []string {
	if !visiblyPushes(command) {
		return nil
	}
	return sandbox.GitHubRepos(command)
}

// approvesPush reports whether the user's approval of command covers the push command line push: command itself
// pushes, and names every GitHub repository that push names.
func approvesPush(command, push string) bool {
	if !visiblyPushes(command) {
		return false
	}
	named := sandbox.GitHubRepos(command)
	for _, repo := range sandbox.GitHubRepos(push) {
		id := sandbox.RepoID(repo)
		if !slices.ContainsFunc(named, func(n string) bool { return sandbox.RepoID(n) == id }) {
			return false
		}
	}
	return true
}

// session is the sandbox session a call uses. A conversation's lease can replace its sandbox between calls, so the
// stand-in remote is resolved on the session of each call.
func (s *sandboxTools) session(ctx context.Context) (sandbox.Session, error) {
	if l, ok := s.sess.(*lease); ok {
		return l.session(ctx)
	}
	return s.sess, nil
}

// allowPush decides on a push of a stand-in that command made: the repository must be granted (pushGrant), which the
// user's approval of command does for the repositories it pushes to; then the shell policy applies. A policy that
// asks for approval is satisfied only by the user's approval of a command line that itself pushes, to the same
// repository when the push names one (approvesPush).
func (s *sandboxTools) allowPush(c Call, command string) func(string) error {
	if strings.HasPrefix(c.Approval, "approved") {
		s.grantPushes(command)
	}
	return func(push string) error {
		if err := s.pushGrant(push); err != nil {
			return err
		}
		d := s.policy.Decide(sandbox.OpShell, map[string]any{"command": push})
		switch d.Action {
		case spec.RuleDeny:
			return fmt.Errorf("denied by the %s sandbox policy: %s", s.name, d.Reason)
		case spec.RuleApprove:
			if strings.HasPrefix(c.Approval, "approved") && approvesPush(command, push) {
				return nil
			}
			return fmt.Errorf("the %s sandbox policy asks for approval of `%s`; run exactly that command so the user can approve it", s.name, push)
		}
		return nil
	}
}

// FormatExec renders a command result for the agent.
func FormatExec(res sandbox.ExecResult) string {
	var b strings.Builder
	switch {
	case res.TimedOut:
		b.WriteString("exit: timed out\n")
	default:
		fmt.Fprintf(&b, "exit: %d\n", res.ExitCode)
	}
	if res.Stdout != "" {
		b.WriteString("stdout:\n" + res.Stdout)
		if !strings.HasSuffix(res.Stdout, "\n") {
			b.WriteByte('\n')
		}
	}
	if res.Stderr != "" {
		b.WriteString("stderr:\n" + res.Stderr)
		if !strings.HasSuffix(res.Stderr, "\n") {
			b.WriteByte('\n')
		}
	}
	if res.Truncated {
		b.WriteString("[output truncated]\n")
	}
	return b.String()
}

// RunInSandbox runs a tool script inside an open sandbox session and returns the result.
//
// lang is bash, python, node or exec. For the first three, script is the source: it is written to a temporary
// file under .hal/ in the workdir, run with bash, python3 or node, and removed afterwards. For exec, script is a
// command line run directly with sh -c. stdin is sent to the process. env is exported for this one command; its
// values are treated as secrets and replaced by sandbox.Redacted in the result. A zero timeout means the
// sandbox's command timeout.
func RunInSandbox(ctx context.Context, sess sandbox.Session, lang, script string, stdin []byte, env map[string]string, timeout time.Duration) (sandbox.ExecResult, error) {
	return RunInSandboxEnv(ctx, sess, lang, script, stdin, env, nil, timeout)
}

// RunInSandboxEnv is RunInSandbox with plain as well: variables exported like env but not treated as secrets (a
// tool's ARG_ variables, whose values the result may legitimately contain).
func RunInSandboxEnv(ctx context.Context, sess sandbox.Session, lang, script string, stdin []byte, env, plain map[string]string, timeout time.Duration) (sandbox.ExecResult, error) {
	var runner, ext string
	switch lang {
	case "bash":
		runner, ext = "bash", "sh"
	case "python":
		runner, ext = "python3", "py"
	case "node":
		runner, ext = "node", "js"
	case "exec":
	default:
		return sandbox.ExecResult{}, fmt.Errorf("unknown tool language %q", lang)
	}
	var b strings.Builder
	for _, vars := range []map[string]string{plain, env} {
		for k, v := range vars {
			if !validEnvName(k) {
				return sandbox.ExecResult{}, fmt.Errorf("invalid environment variable name %q", k)
			}
			fmt.Fprintf(&b, "export %s=%s\n", k, shellQuote(v))
		}
	}
	cmd := script
	if runner != "" {
		var raw [6]byte
		_, _ = rand.Read(raw[:])
		file := ".hal/tool-" + hex.EncodeToString(raw[:]) + "." + ext
		if err := sess.WriteFile(sandbox.WithCall(ctx, sandbox.CallInfo{Hidden: true}), file, []byte(script)); err != nil {
			return sandbox.ExecResult{}, err
		}
		cmd = runner + " " + file + "; code=$?; rm -f " + file + "; exit $code"
	}
	// The log shows the script, not the exports of the tool's secret values in front of it.
	ci := sandbox.CallFrom(ctx)
	ci.Command = script
	if runner != "" {
		ci.Command = "# " + runner + " script\n" + script
	}
	res, err := sess.Exec(sandbox.WithCall(ctx, ci), b.String()+cmd, stdin, timeout)
	if err != nil {
		return res, err
	}
	for _, v := range env {
		if len(v) >= 4 {
			res.Stdout = strings.ReplaceAll(res.Stdout, v, sandbox.Redacted)
			res.Stderr = strings.ReplaceAll(res.Stderr, v, sandbox.Redacted)
		}
	}
	return res, nil
}

func validEnvName(k string) bool {
	if k == "" {
		return false
	}
	for i, r := range k {
		if r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || i > 0 && r >= '0' && r <= '9' {
			continue
		}
		return false
	}
	return true
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// UnifiedDiff renders a unified diff (3 lines of context) of old to new for path. Identical texts give "(no changes)".
func UnifiedDiff(path, old, new string) string {
	if old == new {
		return "(no changes)"
	}
	a, b := splitLines(old), splitLines(new)
	ops, ok := diffLines(a, b)
	if !ok {
		return fmt.Sprintf("--- a/%s\n+++ b/%s\n(file too large to diff: %d lines -> %d lines)", path, path, len(a), len(b))
	}
	const ctxLines = 3
	keep := make([]bool, len(ops))
	for k, o := range ops {
		if o.kind == ' ' {
			continue
		}
		for d := -ctxLines; d <= ctxLines; d++ {
			if k+d >= 0 && k+d < len(ops) {
				keep[k+d] = true
			}
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "--- a/%s\n+++ b/%s\n", path, path)
	oldLine, newLine, hunks := 1, 1, 0
	for k := 0; k < len(ops); {
		if !keep[k] {
			if ops[k].kind != '+' {
				oldLine++
			}
			if ops[k].kind != '-' {
				newLine++
			}
			k++
			continue
		}
		end := k
		for end < len(ops) && keep[end] {
			end++
		}
		oc, nc := 0, 0
		for _, o := range ops[k:end] {
			if o.kind != '+' {
				oc++
			}
			if o.kind != '-' {
				nc++
			}
		}
		fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", oldLine, oc, newLine, nc)
		hunks++
		for _, o := range ops[k:end] {
			out.WriteByte(o.kind)
			out.WriteString(o.text)
			out.WriteByte('\n')
		}
		oldLine += oc
		newLine += nc
		k = end
	}
	if hunks == 0 {
		out.WriteString("(only the line endings or the final newline differ)")
	}
	return strings.TrimRight(out.String(), "\n")
}

// diffOp is one line of a diff: kept (' '), removed ('-') or added ('+').
type diffOp struct {
	kind byte
	text string
}

// diffLines is the line diff of a to b. The lines the two share at the start and at the end are kept without being
// compared, so a change in a large file costs what its changed middle costs. The middle goes through an LCS table whose
// size is capped; false means it is too large to diff.
func diffLines(a, b []string) ([]diffOp, bool) {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	ma, mb := a[pre:len(a)-suf], b[pre:len(b)-suf]
	if len(ma)*len(mb) > 4_000_000 {
		return nil, false
	}
	lcs := make([][]int, len(ma)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(mb)+1)
	}
	for i := len(ma) - 1; i >= 0; i-- {
		for j := len(mb) - 1; j >= 0; j-- {
			if ma[i] == mb[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	ops := make([]diffOp, 0, len(a)+len(b)-pre-suf)
	for _, t := range a[:pre] {
		ops = append(ops, diffOp{' ', t})
	}
	i, j := 0, 0
	for i < len(ma) || j < len(mb) {
		switch {
		case i < len(ma) && j < len(mb) && ma[i] == mb[j]:
			ops = append(ops, diffOp{' ', ma[i]})
			i++
			j++
		case j < len(mb) && (i == len(ma) || lcs[i][j+1] >= lcs[i+1][j]):
			ops = append(ops, diffOp{'+', mb[j]})
			j++
		default:
			ops = append(ops, diffOp{'-', ma[i]})
			i++
		}
	}
	for _, t := range a[len(a)-suf:] {
		ops = append(ops, diffOp{' ', t})
	}
	return ops, true
}

// changedLines lists the numbers, in the new text, of the lines ops adds, and counts the lines it removes.
func changedLines(ops []diffOp) (added []int, removed int) {
	n := 0
	for _, o := range ops {
		switch o.kind {
		case ' ':
			n++
		case '+':
			n++
			added = append(added, n)
		case '-':
			removed++
		}
	}
	return added, removed
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}
