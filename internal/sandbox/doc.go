// Package sandbox runs agent work in an isolated workspace: commands and file operations confined to a
// workdir, on one of five backends (local, docker, depot, kubernetes, ssh). The configuration of each backend
// is a spec.Sandbox (sandboxes/<backend>.yaml) and its environment lives in env.d/sandboxes/<backend>.env.
//
// # Using it (the tool layer)
//
//	env, _ := sandbox.LoadEnv(home, "docker")          // global env overlaid by the sandbox env
//	b, err := sandbox.New("docker", cfg, env, home)    // cfg is a spec.Sandbox
//	sess, err := b.Prepare(ctx, sandbox.RunSpec{
//		RunID: runID, Lifecycle: cfg.Lifecycle, Image: "ubuntu:24.04",
//		Repo: "https://github.com/o/r", Ref: "main", GitToken: sandbox.GitHubToken(ctx),
//		Input: inputJSON, Env: extra,
//	})
//	res, err := sess.Exec(ctx, "go test ./...", nil, 0)  // res.Stdout, res.Stderr, res.ExitCode, res.TimedOut
//	data, err := sess.ReadFile(ctx, "main.go")
//	err = sess.WriteFile(ctx, "out/report.md", data)
//	err = sess.EditFile(ctx, "out/report.md", func(old sandbox.RawFile) ([]byte, error) { ... }) // see EditFunc
//	ents, err := sess.List(ctx, ".")
//	hits, err := sess.Search(ctx, ".", `TODO\(`)
//	err = sess.Close(ctx, success)                       // per_run + success removes the workspace
//
// Backends that hold a connection (ssh) implement io.Closer; call it when the backend is discarded (for
// example after the config changed). A Backend is safe for concurrent use; so is a Session.
//
// # Contract
//
//   - Prepare creates the workdir (per_run: one per run; persistent: reused, with a per-run directory on
//     docker, kubernetes and depot), seeds it (optional git clone of Repo at Ref, then input.json) and returns
//     a Session. On the local backend the clone token reaches only the clone command; on the others the host does the
//     git work (see Git) and the token never enters the sandbox.
//   - File paths are relative to Session.Workdir (absolute paths inside it are accepted). A path that leaves
//     the workdir lexically (..) or through a symlink fails with ErrEscape; missing files wrap
//     fs.ErrNotExist (ErrNotFound); files above MaxFileSize fail with ErrTooLarge. Exec output is cut at
//     MaxOutput bytes per stream (ExecResult.Truncated).
//   - Env: commands see hal's global env overlaid by the sandbox env, plus RunSpec.Env. The backend's own
//     credentials (DEPOT_TOKEN, SSH_PASSWORD, SSH_PRIVATE_KEY, ...) are not passed to commands.
//   - Everything returned by a Session (output, file contents, search hits, errors) has secret values
//     replaced by Redacted. Values shorter than 4 bytes are not redacted. Encoded exfiltration is not caught.
//     The exception is the trusted pair ReadFileRaw and EditFile: their callers get the bytes as stored, because
//     what an edit returns is written back (a redacted copy would overwrite the secret values in the file with
//     Redacted). RawFile.Redact hides the secret values again, line for line, in whatever the caller shows to an agent;
//     the errors EditFile returns are redacted.
//   - EditFile replaces a file with what an EditFunc makes of its current content: the content is read, the function
//     runs on it and the result replaces the file through a temporary file in the same directory and a rename, with
//     the same path confinement, symlink refusal and size limit as the other file operations. The calls of hal on one
//     path are serialized. It is no transaction against other processes in the sandbox: a command started with Exec can
//     change the file after it was read. The remote backends check a checksum before the rename and read again when the
//     file changed; the local backend does not.
//   - Close(ctx, false) keeps a failed per_run workspace for debugging; backends implement Sweeper to remove
//     it after the retention period (call Sweep(ctx, maxAge) on the Backend returned by New).
//
// # Keeping a sandbox after its run
//
// Keeper holds a Session after the run that used it ended, for the sandbox's keep_alive (spec.Sandbox.KeepAlive,
// default 1m): Hold(key, sess, ttl, success) closes it with Close(ctx, success) when ttl has passed (at once for
// ttl <= 0, or when a new Hold uses the same key), Take(key) hands it to a new owner and CloseAll closes everything
// on shutdown. NewKeeper takes an agent.Clock so tests advance time by hand. Adopt moves a held session's log to a
// new RunLog when a conversation takes the sandbox over.
//
// # Git
//
// With RunSpec.GitDir (Manager.Open sets <home>/data/git for every backend but local) the host keeps a bare mirror of
// Repo under GitDir and the sandbox's `origin` is a bare stand-in repository at <workdir>/.hal/origin.git; the
// agent uses ordinary git against it without credentials. The host moves commits both ways as bundles through
// Exec, WriteFile and ReadFileRaw and runs the real fetch and push on the host with the token (GitRemote). Everything
// read from the sandbox (ref names, commit ids, bundles) is validated or checked by git, and the host runs git
// without hooks, system or user config.
//
// GitOf returns the session's GitSet: the remote of Repo, if any, plus one for every repo added with
// GitSet.Provision, whose stand-in is at <workdir>/.hal/origins/<repo>.git. A command whose context is marked with
// WithStandIns runs with url.<stand-in>.insteadOf entries in GIT_CONFIG_*, so git reaches the stand-in wherever the
// repo's URL is used; the caller marks only the commands it follows with Sync, and any other command reaches the URL
// itself. GitHubRepos finds the https://github.com URLs of a command, for the caller to provision after the user agreed.
//
// The invariant: after every seed, Refresh and Sync the stand-in's refs/heads/* equal GitHub's branches as the host
// last saw them, and GitRemote holds exactly that map. Anything else under refs/heads in the stand-in was pushed by
// the agent since. Sync forwards it with a lease on the old value (never the default branch, tags or deletions) after
// the caller's allow function agrees.
//
// # Approval
//
// NewPolicy(cfg) compiles a sandbox's approval settings. Policy.Decide(OpShell, {"command": ...}) and
// Decide(OpFSWrite, {"path": ...}) return auto, approve (queue an Inbox approval) or deny. Every other
// operation needs no approval.
//
// # Checking
//
// Check(ctx, backend, cfg, env, home) tests connectivity without leaving state behind. For ssh it returns the
// host key fingerprint when none is pinned (or it changed); the user confirms it and the caller stores it as
// host_key. Prepare on an unpinned host fails with *HostKeyError.
//
// # Backends
//
//   - local: <root>/runs/<run-id> (per_run, removed on success) or <root>; commands run with /bin/sh on this
//     machine. Always enabled (no `enabled` switch, no config file needed): the default root
//     <home>/data/sandboxes/local is created on demand, and the default policy lets fs_write inside the workdir
//     run while shell commands ask.
//   - docker: Engine API on the socket (config, DOCKER_HOST, or a standard socket). One container per run, or
//     one per image kept running; the workdir is /tmp/hal/<run-id>. network:false uses the none network.
//   - depot: depot.sandbox.v1 over Connect+JSON: CreateSandbox per run (StopSandbox at the end) or one kept
//     alive sandbox. DEPOT_TOKEN (required while depot is enabled; the Depot tab writes it to
//     env.d/sandboxes/depot.env, never to depot.yaml) and optionally DEPOT_ORG_ID come from the sandbox env.
//   - kubernetes: kubectl with KUBECONFIG, --context and -n; one pod per run (deleted at the end) or one pod
//     per image; the workdir is /tmp/hal/<run-id>.
//   - ssh: golang.org/x/crypto/ssh; auth by key_file / SSH_PRIVATE_KEY / SSH_PASSWORD; the host key must be
//     pinned. Root with runs/<run-id>.
//
// docker, kubernetes, depot and ssh run files operations as POSIX shell scripts, so the image needs sh,
// grep, base64 (depot), wc, dirname, and for EditFile cksum, mktemp, cp and mv.
package sandbox
