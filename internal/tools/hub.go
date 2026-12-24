package tools

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"hal9001/internal/sandbox"
	"hal9001/internal/spec"
)

// DefaultApprovalTimeout bounds an approval wait when the run sets none.
const DefaultApprovalTimeout = time.Hour

// TokenPrefix starts every capability token.
const TokenPrefix = "hal_mcp_"

// Session kinds (RunSpec.Kind).
const (
	KindFlow   = "flow"
	KindAssist = "assist"
)

// ApprovalRequest asks the host for a user's decision on one call.
type ApprovalRequest struct {
	RunID     string
	NodeRunID string
	Tool      string
	Args      json.RawMessage
	// Reason says why the call needs approval.
	Reason string
	// Timeout is how long to wait; the host returns Decision.Expired when it elapses.
	Timeout time.Duration
	// Title, Description, Command and Fields are hal's text for the approval, generated from the call's facts
	// (Tool.Describe); Description is never empty.
	Title, Description, Command string
	Fields                      []ApprovalField
	// Sensitive marks a call the user must always decide, even when the conversation is in auto approval mode;
	// SensitiveReason says why (see Classify).
	Sensitive       bool
	SensitiveReason string
}

// Decision is the host's answer to an ApprovalRequest.
type Decision struct {
	Allowed bool
	// Expired reports that nobody decided within the timeout (Allowed is false).
	Expired bool
	// Comment is the approver's steering text, if any.
	Comment string
	// Cancelled reports that the approver also stopped the run (the host has cancelled it).
	Cancelled bool
	// Auto reports that the host allowed the call on its own because the conversation is in auto approval mode.
	Auto bool
	// Held reports that the conversation reached its steering limit: the approval was held and offered no steering.
	Held bool
	// RecordID identifies the trace record the host made for the call; it is passed back to Host.Finish.
	RecordID string
}

// AskRequest is the hub's request_approval tool call: the agent asks the user for a decision.
type AskRequest struct {
	// RunID and NodeRunID identify the agent run (for a chat, the turn's run).
	RunID, NodeRunID string
	Title            string
	// Description is required: what the agent wants to do and why, in its own words.
	Description string
	BodyMD      string
	// Priority is low, normal, high or urgent; empty means normal.
	Priority string
	Editable []AskEditable
	// Timeout is how long the approval stays pending before it expires.
	Timeout time.Duration
	// Wait is how long the call blocks for the decision.
	Wait time.Duration
}

// AskEditable is one field the approver may edit before approving, with its current value (JSON).
type AskEditable struct {
	Key   string
	Value json.RawMessage
}

// AskResult is the outcome of an AskRequest.
type AskResult struct {
	ApprovalID string
	// Status is pending, approved, denied or expired.
	Status string
	// Comment is the approver's steering text.
	Comment string
	// Values is the final value of every editable field of an approved request; Edits the ones that were changed.
	Values map[string]json.RawMessage
	Edits  map[string]AskEdit
	// Held reports that the denial came from a held approval (steering limit reached).
	Held bool
}

// AskEdit is one edited field: its value before and after the approver's change.
type AskEdit struct{ Before, After json.RawMessage }

// CallRecord describes a call that needed no approval.
type CallRecord struct {
	RunID     string
	NodeRunID string
	Tool      string
	Args      json.RawMessage
	// Reason says why the call was allowed without approval (or, when Denied, why it was refused).
	Reason string
	// Denied marks a call a tool policy refused; the host records it as denied by policy.
	Denied bool
}

// Host is what the daemon supplies to the hub: the approval queue and the run trace.
type Host interface {
	// Approve registers a tool_call approval and blocks until it is decided, the timeout passes, or ctx ends
	// (then it returns ctx's error). It records the call in the run trace; Decision.RecordID names that record.
	Approve(ctx context.Context, req ApprovalRequest) (Decision, error)
	// Ask registers a request approval the agent asked for (the hub's request_approval tool) and blocks until it is
	// decided, its timeout passes, the wait elapses, or ctx ends. A request that is still undecided when the wait
	// elapses returns Status "pending"; it stays open.
	Ask(ctx context.Context, req AskRequest) (AskResult, error)
	// Record puts an auto-allowed call in the run trace before it runs and returns the record's id.
	Record(ctx context.Context, c CallRecord) (string, error)
	// Finish adds the outcome of the call ("ok" or an error text) to the record.
	Finish(ctx context.Context, recordID, outcome string)
}

// TokenStore persists token hashes. *store.Store implements it through an adapter in internal/engine.
type TokenStore interface {
	CreateToken(ctx context.Context, hash, runID, kind string) error
	RevokeToken(ctx context.Context, hash string) error
}

// RunSpec describes the run a session serves.
type RunSpec struct {
	// Kind is KindFlow or KindAssist.
	Kind string
	// RunID is the agent run the token is scoped to (for assist, the session id).
	RunID string
	// Info returns the run's current state; for an assist session it follows the current turn. Required.
	Info func() RunInfo
	// ApprovalTimeout bounds one approval wait (default DefaultApprovalTimeout).
	ApprovalTimeout time.Duration
	// ReadOnly makes every call that would need approval fail without asking: the run may not act (a read-only or
	// dry-run agent node, the planning phase of a proposal).
	ReadOnly bool
	// ShellFileAccess lets the shell tool read and edit files (spec.Runtime.ShellFileAccess).
	ShellFileAccess bool

	// Output, when set, adds the output tools of the sink to the session: submit_output (output: note) or emit_<port> (ports).
	Output *OutputSink

	// Node fields for providers (sandbox, custom tools): see internal/spec.Node.
	Sandbox string
	Image   string
	Repo    string
	Ref     string
	Tools   []string
	// ToolApprove holds the per-node approval overrides of Tools, by tool id.
	ToolApprove map[string]spec.ToolApprove

	// ExtraTools are tools the opener supplies itself (for a continued conversation: emit_<port>, which needs the
	// engine). They are registered after the built-in tools and the providers' tools.
	ExtraTools []Tool
	// Conversation, when set, says the sandbox of this session belongs to a conversation (an assist chat continued
	// from an agent run) instead of one run: see ConversationSandbox.
	Conversation *ConversationSandbox
}

// ConversationSandbox links a session's sandbox to a conversation. The sandbox is kept alive between replies
// (the sandbox's keep_alive setting); when it is gone the next BeforeTurn recreates it from the same image, repo and ref.
type ConversationSandbox struct {
	// ConversationID is the assist session id; the sandbox is held under it between replies and its log belongs to it.
	ConversationID string
	// FromAgentRunID is the agent run the conversation was forked from. Its sandbox is taken over when it is still
	// being kept alive; otherwise a new one is created (and BeforeTurn reports that the run's file changes are gone).
	FromAgentRunID string
	// NodeRunID is the original run's node run: the conversation's sandbox sessions are recorded under it (they are
	// pruned with it) but belong to the conversation. Input is the node's input payload, written to input.json of a
	// recreated sandbox like the original.
	NodeRunID string
	Input     json.RawMessage
}

// Extension is what a Provider adds to one session.
type Extension struct {
	Tools []Tool
	// Close is called once when the session closes. May be nil.
	Close func()
	// CloseWith is like Close but learns whether the run succeeded (Session.CloseWith; plain Close reports false).
	// A sandbox keeps a failed run's workspace for debugging. May be nil.
	CloseWith func(success bool)
	// Sandbox, when set, is the run's sandbox session: Call.Sandbox hands it to every tool of the session (custom
	// tools with runs_in_sandbox run in it). At most one extension sets it.
	Sandbox sandbox.Session
	// BeforeTurn, when set, runs before every turn of a long-lived session (an assist chat): it makes sure the
	// extension's resources exist (a conversation's sandbox is recreated when it was removed) and returns notices
	// for the user's conversation (for example that the run's file changes are gone). May be nil.
	BeforeTurn func(ctx context.Context) (notices []string, err error)
	// AfterTurn, when set, runs when a turn ends (a conversation's sandbox keep-alive timer restarts). May be nil.
	AfterTurn func()
}

// Provider contributes tools to a session (sandbox fs/shell, custom tools, assist draft tools).
type Provider func(ctx context.Context, spec RunSpec) (Extension, error)

// Options configures NewHub.
type Options struct {
	Store TokenStore
	Host  Host
	// Clock defaults to time.Now.
	Clock func() time.Time
	// GH configures the gh tools.
	GH  GHOptions
	Log *slog.Logger
}

// Hub owns the live sessions of a daemon.
type Hub struct {
	opt  Options
	base *Registry

	mu        sync.Mutex
	providers []Provider
	sessions  map[string]*Session // token hash -> session
}

// NewHub returns a hub whose sessions get the built-in tools.
func NewHub(opt Options) (*Hub, error) {
	if opt.Host == nil {
		return nil, errors.New("tools: Host is required")
	}
	if opt.Clock == nil {
		opt.Clock = time.Now
	}
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	base := NewRegistry()
	if err := base.Register(builtinTools(opt.GH, opt.Host)...); err != nil {
		return nil, err
	}
	return &Hub{opt: opt, base: base, sessions: map[string]*Session{}}, nil
}

// AddProvider registers a provider consulted on every later Open.
func (h *Hub) AddProvider(p Provider) {
	h.mu.Lock()
	h.providers = append(h.providers, p)
	h.mu.Unlock()
}

// Session is one run's tool set and its capability token.
type Session struct {
	h     *Hub
	spec  RunSpec
	reg   *Registry
	token string
	hash  string

	ready     chan struct{} // closed when the agent's MCP client has initialized against hal's server
	readyOnce sync.Once

	mu      sync.Mutex
	closers []func(success bool)
	sandbox sandbox.Session
	// beforeTurn and afterTurn are the extensions' turn hooks, in provider order.
	beforeTurn []func(ctx context.Context) ([]string, error)
	afterTurn  []func()
	closed     bool
}

// MarkReady records that the agent's MCP client finished its handshake with hal's MCP server (`hal9001 mcp` reports
// it). Some runtimes (omp) do not wait for their MCP servers before the first prompt, so the executor waits for this.
func (s *Session) MarkReady() { s.readyOnce.Do(func() { close(s.ready) }) }

// WaitReady blocks until MarkReady, the timeout or ctx; it reports whether the handshake happened. A short settle time
// follows it so the runtime can list the tools it just learned about.
func (s *Session) WaitReady(ctx context.Context, timeout time.Duration) bool {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-s.ready:
	case <-t.C:
		return false
	case <-ctx.Done():
		return false
	}
	select {
	case <-time.After(300 * time.Millisecond):
	case <-ctx.Done():
	}
	return true
}

// HashToken is the stored form of a token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Open creates a session: it builds the tool set, issues a token and records its hash. The caller must Close it
// when the run ends.
func (h *Hub) Open(ctx context.Context, spec RunSpec) (*Session, error) {
	if spec.Info == nil || spec.RunID == "" {
		return nil, errors.New("tools: RunSpec needs RunID and Info")
	}
	if spec.Kind == "" {
		spec.Kind = KindFlow
	}
	if spec.ApprovalTimeout <= 0 {
		spec.ApprovalTimeout = DefaultApprovalTimeout
	}
	s := &Session{h: h, spec: spec, reg: h.base.Clone(), ready: make(chan struct{})}
	if spec.Output != nil {
		if err := s.reg.Register(spec.Output.registered()...); err != nil {
			return nil, err
		}
	}
	h.mu.Lock()
	providers := append([]Provider(nil), h.providers...)
	h.mu.Unlock()
	for _, p := range providers {
		ext, err := p(ctx, spec)
		if ext.Close != nil {
			c := ext.Close
			s.closers = append(s.closers, func(bool) { c() })
		}
		if ext.Sandbox != nil {
			s.sandbox = ext.Sandbox
		}
		if ext.BeforeTurn != nil {
			s.beforeTurn = append(s.beforeTurn, ext.BeforeTurn)
		}
		if ext.AfterTurn != nil {
			s.afterTurn = append(s.afterTurn, ext.AfterTurn)
		}
		if ext.CloseWith != nil {
			s.closers = append(s.closers, ext.CloseWith)
		}
		if err == nil {
			err = s.reg.Register(ext.Tools...)
		}
		if err != nil {
			s.release(false)
			return nil, err
		}
	}
	if err := s.reg.Register(spec.ExtraTools...); err != nil {
		s.release(false)
		return nil, err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		s.release(false)
		return nil, err
	}
	s.token = TokenPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	s.hash = HashToken(s.token)
	if h.opt.Store != nil {
		if err := h.opt.Store.CreateToken(ctx, s.hash, spec.RunID, spec.Kind); err != nil {
			s.release(false)
			return nil, fmt.Errorf("tools: store token: %w", err)
		}
	}
	h.mu.Lock()
	h.sessions[s.hash] = s
	h.mu.Unlock()
	return s, nil
}

// Lookup returns the live session of a token. A revoked, unknown or malformed token yields false.
func (h *Hub) Lookup(token string) (*Session, bool) {
	if !strings.HasPrefix(token, TokenPrefix) {
		return nil, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.sessions[HashToken(token)]
	return s, ok
}

// Token is the capability token to hand to `hal9001 mcp --token`.
func (s *Session) Token() string { return s.token }

// Kind is the session's kind: KindFlow or KindAssist.
func (s *Session) Kind() string { return s.spec.Kind }

// BeforeTurn runs the extensions' before-turn hooks (a conversation's sandbox is recreated when it was removed) and
// returns the notices they produced for the user's conversation. The first error stops the turn.
func (s *Session) BeforeTurn(ctx context.Context) ([]string, error) {
	var notices []string
	for _, f := range s.beforeTurn {
		n, err := f(ctx)
		notices = append(notices, n...)
		if err != nil {
			return notices, err
		}
	}
	return notices, nil
}

// AfterTurn tells the extensions that a turn ended.
func (s *Session) AfterTurn() {
	for _, f := range s.afterTurn {
		f()
	}
}

// Tools lists the session's tools.
func (s *Session) Tools() []ToolInfo { return s.reg.List() }

// Close revokes the token and releases the tool set as a failed run. It is safe to call more than once.
func (s *Session) Close() { s.CloseWith(false) }

// CloseWith is Close that tells the tool set whether the run succeeded.
func (s *Session) CloseWith(success bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	s.h.mu.Lock()
	delete(s.h.sessions, s.hash)
	s.h.mu.Unlock()
	if s.h.opt.Store != nil {
		// Revocation must complete even when the run's context is already cancelled.
		if err := s.h.opt.Store.RevokeToken(context.Background(), s.hash); err != nil {
			s.h.opt.Log.Warn("tools: revoke token", "run", s.spec.RunID, "err", err)
		}
	}
	s.release(success)
}

func (s *Session) release(success bool) {
	for i := len(s.closers) - 1; i >= 0; i-- {
		s.closers[i](success)
	}
	s.closers = nil
}

// DeniedError is the error of a call a user denied or let expire.
type DeniedError struct {
	Tool      string
	Expired   bool
	Cancelled bool
	// Held reports that the approval was held because the conversation reached its steering limit.
	Held bool
	// Comment is the approver's steering text.
	Comment string
}

func (e *DeniedError) Error() string {
	switch {
	case e.Cancelled:
		return fmt.Sprintf("tool %s was denied by the user and the run was stopped", e.Tool)
	case e.Expired:
		return fmt.Sprintf("tool %s was not run: nobody approved it before the approval timeout", e.Tool)
	}
	if text := DeniedText(e.Comment, e.Held); text != "" {
		return text
	}
	return fmt.Sprintf("tool %s was denied by the user", e.Tool)
}

// Call runs a tool: approval first when the tool asks for it, then Run. Every call is recorded through the host.
// The returned error is a tool error for the agent (ErrUnknownTool, *DeniedError or the tool's own error).
func (s *Session) Call(ctx context.Context, name string, args json.RawMessage) (Result, error) {
	t, ok := s.reg.Get(name)
	if !ok {
		return Result{}, fmt.Errorf("%w: %s", ErrUnknownTool, name)
	}
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	info := s.spec.Info()
	var recordID string
	verdict, why := approval(t, args)
	if verdict == VerdictDeny {
		if info.AgentRunID != "" {
			id, err := s.h.opt.Host.Record(ctx, CallRecord{RunID: info.AgentRunID, NodeRunID: info.NodeRunID, Tool: name, Args: args, Reason: why, Denied: true})
			if err != nil {
				s.h.opt.Log.Warn("tools: record denied call", "tool", name, "err", err)
			}
			s.finish(id, "not run: denied by policy")
		}
		blocked(t, Blocked{Tool: name, Args: args, By: BlockedPolicy, Reason: why})
		return Result{}, fmt.Errorf("tool %s was denied by policy: %s", name, why)
	}
	approvedBy := "auto"
	if why != "" {
		approvedBy += ": " + why
	}
	if verdict == VerdictApprove {
		if s.spec.ReadOnly || info.DryRun {
			blocked(t, Blocked{Tool: name, Args: args, By: BlockedReadOnly, Reason: why})
			return Result{}, fmt.Errorf("tool %s was not run: %s; this run is read-only", name, why)
		}
		if info.AgentRunID == "" {
			return Result{}, fmt.Errorf("tool %s needs approval but no agent run is active", name)
		}
		text := DescribeCall(t, args, why)
		sensitive, sensitiveWhy := Classify(t, args)
		d, err := s.h.opt.Host.Approve(ctx, ApprovalRequest{
			RunID: info.AgentRunID, NodeRunID: info.NodeRunID, Tool: name, Args: args, Reason: why, Timeout: s.spec.ApprovalTimeout,
			Title: text.Title, Description: text.Description, Command: text.Command, Fields: text.Fields,
			Sensitive: sensitive, SensitiveReason: sensitiveWhy,
		})
		if err != nil {
			blocked(t, Blocked{Tool: name, Args: args, By: BlockedError, Reason: err.Error()})
			return Result{}, fmt.Errorf("tool %s: approval failed: %w", name, err)
		}
		recordID = d.RecordID
		if !d.Allowed {
			s.finish(recordID, "not run: denied")
			by := BlockedUser
			if d.Expired {
				by = BlockedExpired
			}
			blocked(t, Blocked{Tool: name, Args: args, By: by, Reason: why, Comment: d.Comment})
			return Result{}, &DeniedError{Tool: name, Expired: d.Expired, Cancelled: d.Cancelled, Held: d.Held, Comment: d.Comment}
		}
		approvedBy = "approved by user"
		if d.Auto {
			approvedBy = "auto-approved (auto mode)"
		}
		if d.Comment != "" {
			approvedBy += ": " + d.Comment
		}
	} else if info.AgentRunID != "" {
		id, err := s.h.opt.Host.Record(ctx, CallRecord{RunID: info.AgentRunID, NodeRunID: info.NodeRunID, Tool: name, Args: args, Reason: "hal tool allowed without approval"})
		if err != nil {
			s.h.opt.Log.Warn("tools: record call", "tool", name, "err", err)
		}
		recordID = id
	}
	res, err := t.Run(ctx, Call{Name: name, Args: args, Info: info, Now: s.h.opt.Clock(), Sandbox: s.sandbox, Approval: approvedBy, RecordID: recordID})
	switch {
	case err != nil:
		s.finish(recordID, "error: "+err.Error())
	default:
		s.finish(recordID, "ok")
	}
	return res, err
}

func blocked(t Tool, b Blocked) {
	if t.OnBlocked != nil {
		t.OnBlocked(b)
	}
}

func (s *Session) finish(recordID, outcome string) {
	if recordID != "" {
		s.h.opt.Host.Finish(context.WithoutCancel(context.Background()), recordID, outcome)
	}
}

func approval(t Tool, args json.RawMessage) (Verdict, string) {
	switch {
	case t.Policy != nil:
		return t.Policy(args)
	case t.Approval != nil:
		if needs, why := t.Approval(args); needs {
			return VerdictApprove, why
		}
	}
	return VerdictAllow, ""
}

// ServerName is the name of hal's MCP server in the agent's session.
const ServerName = "hal"

// ServerArgs are the arguments of the command that runs hal's stdio MCP server for token against the daemon at url.
func ServerArgs(url, token string) []string {
	return []string{"mcp", "--url", url, "--token", token}
}
