package sandbox

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"strings"
	"time"

	"hal9001/internal/spec"
)

// cloneTimeout bounds the seeding clone.
const cloneTimeout = 10 * time.Minute

// seed writes the run's initial workspace: an optional clone of Repo at Ref and input.json. The clone goes
// into the workdir when it is empty (or already a clone, which is fetched), else into repo/ so a shared
// persistent workdir is never overwritten. With RunSpec.GitDir the host does the git work and the sandbox clones a
// stand-in origin (seedFromHost), and the session gets a GitSet so that more repos can be added later; otherwise the
// git token is passed to the clone command only, as a transient config entry, and is not stored in .git/config or the
// session environment.
func seed(ctx context.Context, s Session, rs RunSpec) error {
	if rs.GitDir != "" {
		if a, ok := s.(gitAttacher); ok {
			gs := newGitSet(rs)
			a.attachGit(gs)
			// Only a persistent workdir can hold stand-ins of an earlier session.
			if rs.Lifecycle == spec.LifecyclePersistent {
				gs.findLeftovers(ctx, s)
			}
		}
	}
	if rs.Repo != "" {
		if strings.HasPrefix(rs.Repo, "-") || strings.HasPrefix(rs.Ref, "-") {
			return fmt.Errorf("invalid repo or ref")
		}
		repo := CleanRepo(rs.Repo)
		title := "Cloning " + repo
		fields := map[string]string{"repo": repo}
		if rs.Ref != "" {
			title += " at " + rs.Ref
			fields["ref"] = rs.Ref
		}
		logStep(rs.Log, title, fields)
		start := time.Now()
		var stderr string
		var err error
		if rs.GitDir != "" {
			err = seedFromHost(ctx, s, rs)
		} else {
			stderr, err = cloneInSandbox(ctx, s, rs)
			// GitHub refused the kept token: clone once more when the user has another by now.
			if err != nil && rs.GitTokens != nil && authFailure(stderr) {
				if fresh := rs.GitTokens.Renew(ctx, rs.GitToken); fresh != rs.GitToken {
					rs.GitToken = fresh
					stderr, err = cloneInSandbox(ctx, s, rs)
				}
			}
		}
		if err != nil {
			stderr, _ = CapText(stderr, LogOutputLimit)
			logAdd(rs.Log, LogEntry{Kind: KindLifecycle, Level: LevelError, Title: "Clone failed: " + oneLine(err.Error()), Error: err.Error(), Stderr: stderr, Duration: time.Since(start), Fields: fields})
			return fmt.Errorf("clone %s: %w", rs.Repo, err)
		}
		logAdd(rs.Log, LogEntry{Kind: KindLifecycle, Title: "Cloned in " + time.Since(start).Round(time.Millisecond).String(), Duration: time.Since(start), Fields: fields})
	}
	if rs.Input != nil {
		if err := s.WriteFile(ctx, "input.json", rs.Input); err != nil {
			return fmt.Errorf("write input.json: %w", err)
		}
		logStep(rs.Log, fmt.Sprintf("Wrote input.json (%d bytes)", len(rs.Input)), nil)
	}
	return nil
}

// cloneInSandbox clones (or fetches) the repo with a git command in the sandbox. It returns the command's stderr.
func cloneInSandbox(ctx context.Context, s Session, rs RunSpec) (string, error) {
	prefix := "GIT_TERMINAL_PROMPT=0 "
	if rs.GitToken != "" && strings.HasPrefix(rs.Repo, "https://") {
		cred := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + rs.GitToken))
		prefix += "GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=http.extraHeader GIT_CONFIG_VALUE_0=" + shQuote("Authorization: Basic "+cred) + " "
	}
	script := `set -e
if [ -d .git ]; then T=.; elif [ -z "$(ls -A . 2>/dev/null)" ]; then T=.; else T=repo; fi
if [ -d "$T/.git" ]; then ` + prefix + `git -C "$T" fetch --quiet origin; else ` + prefix + `git clone --quiet -- ` + shQuote(rs.Repo) + ` "$T"; fi
`
	if rs.Ref != "" {
		script += `git -C "$T" checkout --quiet ` + shQuote(rs.Ref) + " --\n"
	}
	res, err := s.Exec(ctx, script, nil, cloneTimeout)
	if err != nil {
		return res.Stderr, err
	}
	if res.ExitCode != 0 || res.TimedOut {
		msg := strings.TrimSpace(res.Stderr)
		if res.TimedOut {
			msg = "timed out"
		}
		return res.Stderr, errors.New(msg)
	}
	return res.Stderr, nil
}

// seedFromHost makes the workdir a clone of the repo whose origin is a stand-in repository in the sandbox, kept in step
// with the host's mirror of the repo (see GitRemote). The GitHub token stays on the host.
func seedFromHost(ctx context.Context, s Session, rs RunSpec) error {
	g, err := newGitRemote(rs, true)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	// A clone, or a workdir with nothing but the hal helper directory, is the clone target; anything else gets repo/.
	res, err := runSandbox(ctx, s, `if [ -d .git ]; then T=.; elif [ -z "$(ls -A . 2>/dev/null | grep -vx '\.hal')" ]; then T=.; else T=repo; fi
echo "$T"
if [ -d `+g.standIn+` ]; then echo present; else echo missing; fi
`)
	if err != nil {
		return err
	}
	fields := strings.Fields(res.Stdout)
	if len(fields) != 2 || (fields[0] != "." && fields[0] != "repo") {
		return fmt.Errorf("unexpected workspace probe %q", oneLine(res.Stdout))
	}
	target := fields[0]
	if err := g.syncStandIn(ctx, s, rs.Log, fields[1] == "present"); err != nil {
		return err
	}
	remote := shQuote(g.standInPath(s))
	script := "T=" + shQuote(target) + "\n"
	if target == "repo" {
		script += "mkdir -p \"$T\"\n"
	}
	script += `if [ -d "$T/.git" ]; then
  git -C "$T" remote set-url origin ` + remote + ` 2>/dev/null || git -C "$T" remote add origin ` + remote + `
  git -C "$T" fetch -q origin
else
  git -C "$T" init -q
  git -C "$T" remote add origin ` + remote + `
  git -C "$T" fetch -q origin
  git -C "$T" remote set-head origin -a >/dev/null
  git -C "$T" checkout -q ` + shQuote(g.defaultBranch) + `
fi
`
	if target == "." {
		script += `mkdir -p .git/info
grep -qxF '.hal/' .git/info/exclude 2>/dev/null || echo '.hal/' >> .git/info/exclude
`
	}
	if rs.Ref != "" {
		script += `git -C "$T" checkout --quiet ` + shQuote(rs.Ref) + " --\n"
	}
	if _, err := runSandbox(ctx, s, script); err != nil {
		return err
	}
	g.refreshed = time.Now()
	if gs := GitOf(s); gs != nil {
		gs.add(g)
	}
	return nil
}

// prepareStandIn creates the stand-in of g in the sandbox, or brings an existing one up to date. The caller holds g.mu.
func (g *GitRemote) prepareStandIn(ctx context.Context, s Session) error {
	res, err := runSandbox(ctx, s, "if [ -d "+g.standIn+" ]; then echo present; else echo missing; fi\n")
	if err != nil {
		return err
	}
	return g.syncStandIn(ctx, s, nil, strings.TrimSpace(res.Stdout) == "present")
}

// syncStandIn sets the branches of an existing stand-in (present) to GitHub's, dropping what an earlier session left
// there, or creates the stand-in. The caller holds g.mu.
func (g *GitRemote) syncStandIn(ctx context.Context, s Session, log RunLog, present bool) error {
	if present {
		current, _, err := g.standInHeads(ctx, s)
		if err != nil {
			return err
		}
		want, _, err := g.converge(ctx, s, log, current, true, false)
		if err != nil {
			return err
		}
		g.known = want
	} else if err := g.seedStandIn(ctx, s, log); err != nil {
		return err
	}
	if g.defaultBranch == "" {
		return errors.New("the repo has no default branch")
	}
	return nil
}

// seedStandIn creates the stand-in from a bundle of the whole mirror, after bringing the mirror up to date.
func (g *GitRemote) seedStandIn(ctx context.Context, s Session, log RunLog) error {
	file, drop, err := tempBundle()
	if err != nil {
		return err
	}
	defer drop()
	err = func() error {
		defer lockMirror(g.mirror)()
		if err := g.updateMirror(ctx); err != nil {
			return err
		}
		want, err := g.mirrorHeads(ctx)
		if err != nil {
			return err
		}
		if len(want) == 0 {
			return errors.New("the repo has no branches")
		}
		g.known = want
		_, err = g.mirrorGit(ctx, "bundle", "create", "--quiet", file, "HEAD", "--branches", "--tags")
		return err
	}()
	if err != nil {
		return err
	}
	if err := putFile(ctx, s, log, file, g.xfer+"/seed.bundle", g.xfer); err != nil {
		return err
	}
	bundle := shQuote(path.Join(s.Workdir(), g.xfer, "seed.bundle"))
	_, err = runSandbox(ctx, s, `trap 'rm -rf `+g.xfer+`' EXIT
rm -rf `+g.standIn+` `+g.standIn+`.tmp
git clone --bare --quiet `+bundle+` `+g.standIn+`.tmp
git -C `+g.standIn+`.tmp remote remove origin
mv `+g.standIn+`.tmp `+g.standIn+`
`)
	return err
}

// GitHubToken returns the token of the user's `gh` login, or "" when gh is missing or not logged in. Pass it
// as RunSpec.GitToken to clone private GitHub repos. A gh that does not answer (a keychain prompt) is given up on.
func GitHubToken(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", "auth", "token")
	cmd.WaitDelay = time.Second // a process gh started may hold the output open after gh was killed
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
