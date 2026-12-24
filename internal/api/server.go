// Package api serves the REST contract of api/openapi.yaml.
//
// Routes are registered from the contract itself: New walks the operations of
// the embedded OpenAPI document, looks each one up by operationId in a
// handler table and mounts it on a net/http ServeMux with the auth service the
// operation declares (x-hal-service) unless it is x-hal-public. A contract
// operation without a handler panics at construction, so the contract and the
// server cannot drift apart. The login, session and passkey operations under
// /api/auth/ are mounted by auth.Manager.Routes; the sign-in settings operations
// there (auth_admin.go) are in the handler table like the rest.
//
// Reads come straight from *store.Store. Sensors, flows, prompts, env and
// settings are files under the home directory, read and written through
// internal/spec. Anything that executes or changes run state goes through
// core.Engine. The daemon wraps the handler with httpsec.Middleware.
package api

import (
	"log/slog"
	"net/http"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"hal9001/internal/apispec"
	"hal9001/internal/auth"
	"hal9001/internal/core"
	"hal9001/internal/inboxact"
	"hal9001/internal/mcpclient"
	"hal9001/internal/notify"
	"hal9001/internal/runtimes"
	"hal9001/internal/spec"
	"hal9001/internal/store"
	"hal9001/internal/tailscale"
	"hal9001/internal/tools"
	"hal9001/internal/update"
)

// Options configures New.
type Options struct {
	Store *store.Store
	// Home is the hal9001 home directory the daemon serves.
	Home   string
	Engine core.Engine
	// Assist serves the AI-assisted authoring endpoints that start agent turns or
	// run drafts. Optional: without it those endpoints answer 503 unavailable.
	Assist core.Assist
	// InboxActions serves answering questions, running actions and replying on inbox notes. Optional: without it
	// those endpoints answer 503 unavailable.
	InboxActions *inboxact.Service
	Auth         *auth.Manager
	// MCP serves the /api/mcp/ operations (hal's per-run MCP server backend). Optional: without it they answer 503.
	MCP MCPHub
	// Operator is the tool set served to external MCP clients at /mcp (docs/mcp.md). Optional: without it /mcp answers 503.
	Operator *tools.Operator
	// Port is the loopback port the daemon listens on, for the URLs GET /api/mcp/info reports (default httpsec.DefaultPort).
	Port int
	// Executable is the hal9001 binary GET /api/mcp/info reports for the stdio transport; empty means this process's.
	Executable string
	// Workspace returns the currently loaded configuration.
	Workspace func() *spec.Workspace
	// Reload re-reads the home directory and applies it, synchronously. The
	// API calls it after every file write so the engine sees the change
	// before the response is sent. May be nil when nothing needs to react.
	Reload func()
	// BasePATH is the PATH custom tools start with; empty means this process's PATH.
	BasePATH string
	// Runtimes detects and installs the agents of runtimes; default: a manager over Home/data and BasePATH (the
	// daemon passes the engine's, so both see the same installs).
	Runtimes *runtimes.Manager
	Version  string
	// UI serves the web UI for "/", "/assets/*" and every other GET outside
	// /api/. Nil answers those routes with a problem saying the UI is not built.
	UI  http.Handler
	Log *slog.Logger
	// Sinks tracks connected notification sinks (stream clients that send NotifierHeader). Optional.
	Sinks *notify.Sinks
	// Tailscale serves the /api/tailscale operations. Optional: without it they answer 503 unavailable.
	Tailscale *tailscale.Manager
	// Update serves the /api/update operations and its stream events. Optional: without it GET /api/update reports
	// updates as disabled and the other operations answer 503.
	Update *update.Service
	// MCPClient serves the /api/mcp-servers operations and /oauth/callback (remote MCP servers hal connects to as a
	// client, docs/mcp-servers.md). Optional: without it they answer 503.
	MCPClient *mcpclient.Manager
}

// Server is the http.Handler New returns. Besides serving requests it has two
// methods for the daemon: PublishConfigChange (feed it the hot-reload watcher's
// paths so SSE clients see edits made on disk) and Close.
type Server struct {
	opts Options
	mux  *http.ServeMux
	// readMux serves the GET operations of the `api` service without auth, for the in-process calls of assist
	// sessions' read tools (see readDispatcher). It is never reachable from the network.
	readMux *http.ServeMux
	started time.Time

	bus *changeBus
	hub *hub

	prevNotifier func(store.Change)
	unsubUpdate  func()
	closeOnce    sync.Once

	// routes are the "METHOD pattern" strings registered from the contract
	// (excluding the login, session and passkey operations under /api/auth/, which auth.Manager mounts).
	routes []string

	// mcpHandler is the Streamable HTTP transport of the operator MCP server (POST /mcp).
	mcpHandler http.Handler
	// mcpClients remembers the client name of recent MCP initialize requests.
	mcpClients clientNames

	probeMu sync.Mutex
	probes  map[string]probeResultView

	// authEditLock serializes the edits of the auth section of config.yaml (/api/auth/methods and friends).
	authEditLock sync.Mutex

	// rt detects and installs runtime agents; ownRT: the server created it and closes it.
	rt            *runtimes.Manager
	ownRT         bool
	unsubRuntimes func()

	// heartbeat is the SSE keepalive interval.
	heartbeat time.Duration
}

// New builds the API. It panics if a required option is missing or if the
// contract has an operation without a handler.
func New(opts Options) http.Handler {
	if opts.Store == nil || opts.Engine == nil || opts.Auth == nil || opts.Workspace == nil {
		panic("api: Store, Engine, Auth and Workspace are required")
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	s := &Server{
		opts: opts, mux: http.NewServeMux(), readMux: http.NewServeMux(), started: time.Now().UTC(), bus: newChangeBus(),
		probes: map[string]probeResultView{}, heartbeat: heartbeatInterval,
	}
	if s.rt = opts.Runtimes; s.rt == nil {
		s.rt, s.ownRT = s.newRuntimes(), true
	}
	s.mcpHandler = mcp.NewStreamableHTTPHandler(s.operatorServer, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	s.mountContract()
	opts.Auth.Routes(s.mux)
	s.mux.HandleFunc("/mcp", s.mcpMethodNotAllowed) // POST /mcp, the more specific pattern, is a contract operation
	s.mux.HandleFunc("/", s.fallback)

	s.hub = newHub(s)
	s.prevNotifier = opts.Store.Notifier()
	prev := s.prevNotifier
	opts.Store.SetNotifier(func(c store.Change) {
		if prev != nil {
			prev(c)
		}
		if c.Resource == store.ResFlowRun {
			s.pokeUpdate() // a finished run may let a requested install start
		}
		s.bus.publish(c)
		s.hub.enqueue(c)
	})
	go s.hub.run()
	s.subscribeUpdate()
	s.subscribeRuntimes()
	return s
}

func (s *Server) log() *slog.Logger { return s.opts.Log }

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// Close stops the SSE hub, ends open streams and restores the store notifier
// that was installed before New.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		s.opts.Store.SetNotifier(s.prevNotifier)
		if s.unsubUpdate != nil {
			s.unsubUpdate()
		}
		s.unsubRuntimes()
		if s.ownRT {
			s.rt.Close()
		}
		s.hub.stop()
	})
}

// mountContract registers every operation of the contract that has a handler in the table: all of them but the
// login, session and passkey operations under /api/auth/, which auth.Manager.Routes mounts.
func (s *Server) mountContract() {
	table := s.handlers()
	doc := apispec.MustLoad()
	seen := map[string]bool{}
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			h, ok := table[op.OperationID]
			if !ok && strings.HasPrefix(path, "/api/auth/") {
				continue // login, sessions, passkeys: auth.Manager.Routes
			}
			if !ok {
				panic("api: contract operation " + op.OperationID + " (" + method + " " + path + ") has no handler")
			}
			seen[op.OperationID] = true
			svc, _ := op.Extensions[apispec.ExtService].(string)
			public, _ := op.Extensions[apispec.ExtPublic].(bool)
			var handler http.Handler = h
			if !public {
				handler = s.opts.Auth.Require(auth.Service(svc))(h)
			}
			pattern := method + " " + muxPath(path)
			s.mux.Handle(pattern, handler)
			if method == http.MethodGet && svc == string(auth.ServiceAPI) && !public && op.OperationID != "streamEvents" {
				s.readMux.Handle(pattern, h)
			}
			s.routes = append(s.routes, pattern)
		}
	}
	for id := range table {
		if !seen[id] {
			panic("api: handler " + id + " is not an operation of the contract")
		}
	}
	sort.Strings(s.routes)
}

// muxPath converts a contract path to a ServeMux pattern path.
func muxPath(path string) string {
	switch {
	case path == "/":
		return "/{$}"
	case strings.HasSuffix(path, "/{path}"):
		return strings.TrimSuffix(path, "}") + "...}"
	}
	return path
}

// fallback serves everything no contract operation matched: the web UI for
// GET and HEAD outside /api/, a problem otherwise. Like getUIShell and
// getUIAsset it is public: the login page lives in the shell, so a stack that
// does not admit the request must still be able to load it.
func (s *Server) fallback(w http.ResponseWriter, r *http.Request) {
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && !strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api" {
		s.serveUI(w, r)
		return
	}
	notFound(w, "no route for %s %s", r.Method, r.URL.Path)
}

func (s *Server) serveUI(w http.ResponseWriter, r *http.Request) {
	if s.opts.UI == nil {
		notFound(w, "the web UI is not built into this binary")
		return
	}
	s.opts.UI.ServeHTTP(w, r)
}

// handlers maps operationId to its handler.
func (s *Server) handlers() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"getUIShell": s.serveUI,
		"getUIAsset": s.serveUI,

		"getHealth":    s.getHealth,
		"getVersion":   s.getVersion,
		"getStatus":    s.getStatus,
		"streamEvents": s.streamEvents,
		"getBlob":      s.getBlob,

		"listMcpTools": s.listMcpTools,
		"callMcpTool":  s.callMcpTool,
		"markMcpReady": s.markMcpReady,
		"getMcpInfo":   s.getMcpInfo,
		"serveMcp":     s.serveMcp,

		"listRemoteMcpServers":        s.listRemoteMcpServers,
		"createRemoteMcpServer":       s.createRemoteMcpServer,
		"getRemoteMcpServer":          s.getRemoteMcpServer,
		"updateRemoteMcpServer":       s.updateRemoteMcpServer,
		"deleteRemoteMcpServer":       s.deleteRemoteMcpServer,
		"connectRemoteMcpServer":      s.connectRemoteMcpServer,
		"disconnectRemoteMcpServer":   s.disconnectRemoteMcpServer,
		"testRemoteMcpServer":         s.testRemoteMcpServer,
		"refreshRemoteMcpServerTools": s.refreshRemoteMcpServerTools,
		"callRemoteMcpServerTool":     s.callRemoteMcpServerTool,
		"oauthCallback":               s.oauthCallback,

		"getUpdate":     s.getUpdate,
		"checkUpdate":   s.checkUpdate,
		"installUpdate": s.installUpdate,
		"reportUpdate":  s.reportUpdate,

		"getKillSwitch":    s.getKillSwitch,
		"pauseKillSwitch":  s.pauseKillSwitch,
		"resumeKillSwitch": s.resumeKillSwitch,

		"getQueue":        s.getQueue,
		"clearQueue":      s.clearQueue,
		"removeFromQueue": s.removeFromQueue,

		"listSensors":     s.listSensors,
		"createSensor":    s.createSensor,
		"validateSensor":  s.validateSensor,
		"getSensor":       s.getSensor,
		"updateSensor":    s.updateSensor,
		"deleteSensor":    s.deleteSensor,
		"renameSensor":    s.renameSensor,
		"renameFlow":      s.renameFlow,
		"renameTool":      s.renameTool,
		"renamePrompt":    s.renamePrompt,
		"pollSensor":      s.pollSensor,
		"resetSensor":     s.resetSensor,
		"pauseSensor":     s.pauseSensor,
		"resumeSensor":    s.resumeSensor,
		"listTools":       s.listTools,
		"createTool":      s.createTool,
		"validateTool":    s.validateTool,
		"getTool":         s.getTool,
		"updateTool":      s.updateTool,
		"deleteTool":      s.deleteTool,
		"testTool":        s.testTool,
		"listToolEnv":     s.listToolEnv,
		"setToolEnv":      s.setToolEnvValue,
		"deleteToolEnv":   s.deleteToolEnvValue,
		"listSensorEnv":   s.listSensorEnv,
		"setSensorEnv":    s.setSensorEnvValue,
		"deleteSensorEnv": s.deleteSensorEnvValue,
		"listSensorRuns":  s.listSensorRuns,
		"getSensorRun":    s.getSensorRun,

		"listEvents":  s.listEvents,
		"injectEvent": s.injectEvent,
		"getEvent":    s.getEvent,
		"replayEvent": s.replayEvent,

		"listFlows":           s.listFlows,
		"createFlow":          s.createFlow,
		"validateFlow":        s.validateFlow,
		"getFlow":             s.getFlow,
		"updateFlow":          s.updateFlow,
		"deleteFlow":          s.deleteFlow,
		"testFlowNode":        s.testFlowNode,
		"runFlow":             s.runFlow,
		"listFlowNodeSamples": s.listFlowNodeSamples,
		"previewTransform":    s.previewTransform,
		"compileTransform":    s.compileTransform,
		"listFlowVersions":    s.listFlowVersions,
		"getFlowVersion":      s.getFlowVersion,

		"listFlowRuns": s.listFlowRuns,
		"getFlowRun":   s.getFlowRun,
		"getNodeRun":   s.getNodeRun,

		"listAgentRuns":               s.listAgentRuns,
		"getAgentRun":                 s.getAgentRun,
		"listAgentEvents":             s.listAgentEvents,
		"listAgentPermissionRequests": s.listAgentPermissionRequests,
		"downloadAgentRunRaw":         s.downloadAgentRunRaw,

		"listApprovals":   s.listApprovals,
		"getApproval":     s.getApproval,
		"approveApproval": s.approveApproval,
		"denyApproval":    s.denyApproval,

		"listNotifications": s.listNotifications,
		"listInbox":         s.listInbox,
		"getInboxItem":      s.getInboxItem,
		"updateInboxItem":   s.updateInboxItem,
		"bulkInbox":         s.bulkInbox,
		"answerInboxItem":   s.answerInboxItem,
		"runInboxAction":    s.runInboxAction,
		"replyInboxItem":    s.replyInboxItem,

		"listPrompts":  s.listPrompts,
		"createPrompt": s.createPrompt,
		"renderPrompt": s.renderPrompt,
		"getPrompt":    s.getPrompt,
		"updatePrompt": s.updatePrompt,
		"deletePrompt": s.deletePrompt,

		"listAssistSessions":  s.listAssistSessions,
		"createAssistSession": s.createAssistSession,
		"getAssistSession":    s.getAssistSession,
		"deleteAssistSession": s.deleteAssistSession,
		"sendAssistMessage":   s.sendAssistMessage,
		"getAssistDraft":      s.getAssistDraft,
		"updateAssistDraft":   s.updateAssistDraft,
		"editAssistDraft":     s.editAssistDraft,
		"testAssistDraft":     s.testAssistDraft,
		"listAssistSamples":   s.listAssistSamples,
		"cancelAssistSession": s.cancelAssistSession,

		"listConversations":           s.listConversations,
		"getConversation":             s.getConversation,
		"listConversationMessages":    s.listConversationMessages,
		"forkConversation":            s.forkConversation,
		"stopConversationAutoApprove": s.stopConversationAutoApprove,

		"getTailscaleStatus":      s.getTailscaleStatus,
		"refreshTailscale":        s.refreshTailscale,
		"enableTailscaleServe":    s.enableTailscaleServe,
		"disableTailscaleServe":   s.disableTailscaleServe,
		"listRuntimes":            s.listRuntimes,
		"detectRuntimes":          s.detectRuntimes,
		"probeRuntime":            s.probeRuntime,
		"updateRuntime":           s.updateRuntime,
		"installRuntimeAdapter":   s.installRuntimeAdapter,
		"uninstallRuntimeAdapter": s.uninstallRuntimeAdapter,

		"getAuthOverview":    s.getAuthOverview,
		"updateAuthMethods":  s.updateAuthMethods,
		"setAuthPassword":    s.setAuthPassword,
		"removeAuthPassword": s.removeAuthPassword,
		"setAllowedLogins":   s.setAllowedLogins,
		"getAuthStacks":      s.getAuthStacks,
		"setAuthStacks":      s.setAuthStacks,
		"previewAuthStacks":  s.previewAuthStacks,

		"getSettings":    s.getSettings,
		"updateSettings": s.updateSettings,
		"listEnvKeys":    s.listEnvKeys,
		"setEnvValue":    s.setEnvValue,
		"deleteEnvValue": s.deleteEnvValue,

		"getAgentRunSandboxLog":          s.getAgentRunSandboxLog,
		"getNodeRunSandboxLog":           s.getNodeRunSandboxLog,
		"downloadAgentRunSandboxLog":     s.downloadAgentRunSandboxLog,
		"downloadNodeRunSandboxLog":      s.downloadNodeRunSandboxLog,
		"getConversationSandboxLog":      s.getConversationSandboxLog,
		"downloadConversationSandboxLog": s.downloadConversationSandboxLog,

		"listSandboxes":    s.listSandboxes,
		"getSandbox":       s.getSandbox,
		"updateSandbox":    s.updateSandbox,
		"checkSandbox":     s.checkSandbox,
		"listSandboxEnv":   s.listSandboxEnv,
		"setSandboxEnv":    s.setSandboxEnvValue,
		"deleteSandboxEnv": s.deleteSandboxEnvValue,
	}
}

// principal is the authenticated caller of a request that passed Require.
func principal(r *http.Request) string {
	if id, ok := auth.IdentityFrom(r.Context()); ok {
		return id.Principal.Name
	}
	return ""
}

// ---- meta handlers ----

func (s *Server) getHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": s.opts.Version})
}

func (s *Server) getVersion(w http.ResponseWriter, _ *http.Request) {
	commit, built := "unknown", "unknown"
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, kv := range bi.Settings {
			switch kv.Key {
			case "vcs.revision":
				commit = kv.Value
			case "vcs.time":
				built = kv.Value
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version": s.opts.Version, "commit": commit, "build_time": built, "go_version": runtime.Version(),
		"started_at": s.started, "home": s.opts.Home,
	})
}

func (s *Server) getStatus(w http.ResponseWriter, r *http.Request) {
	v, err := s.statusView(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// refs returns the references flows may name, from the loaded workspace.
func (s *Server) refs() *spec.Refs { return s.opts.Workspace().Refs() }

// reload asks the daemon to re-read the home directory.
func (s *Server) reload() {
	if s.opts.Reload != nil {
		s.opts.Reload()
	}
}
