--!strict
-- The web card's rules (web/src/pages/approvals): which actions are offered, what a decision sends,
-- how edits are parsed and how an approval reads.

local rawjson = require("./rawjson")
local times = require("./times")

export type Approval = { [string]: any }
export type Action = "approve" | "approve_auto" | "deny" | "deny_stop"
export type Decision = { verb: "approve" | "deny", body: { [string]: any } }

local approval = {}

function approval.canApproveAuto(a: Approval): boolean
	return a.status == "pending" and a.type == "tool_call" and a.conversation ~= nil
end

function approval.offered(a: Approval)
	local pending = a.status == "pending"
	return {
		approve = pending,
		approveAuto = approval.canApproveAuto(a),
		deny = pending,
		denyStop = pending and a.type == "tool_call",
		steering = pending and not a.held,
	}
end

-- Steering goes with a denial only, and never for a held approval.
function approval.decision(a: Approval, action: Action, steering: string): Decision?
	local offered = approval.offered(a)
	if action == "approve" then
		return if offered.approve then { verb = "approve", body = {} } else nil
	elseif action == "approve_auto" then
		return if offered.approveAuto then { verb = "approve", body = { auto_approve = true } } else nil
	elseif not offered.deny or (action == "deny_stop" and not offered.denyStop) then
		return nil
	end
	local body: { [string]: any } = {}
	local comment = string.match(if offered.steering then steering else "", "^%s*(.-)%s*$") :: string
	if comment ~= "" then
		body.comment = comment
	end
	if action == "deny_stop" then
		body.cancel_run = true
	end
	return { verb = "deny", body = body }
end

-- ─── Edits ──────────────────────────────────────────────────────────────────

-- A value as its box shows it: a string as itself, anything else as the JSON hal sent.
local function boxText(raw: string): string
	return if string.sub(raw, 1, 1) == '"' then tern.json.decode(raw) else rawjson.pretty(raw)
end

-- Adds the texts of `editable`, `edits` and the tool call's raw input to a decoded approval, taken from
-- the response it came in.
function approval.attachText(a: Approval, response: string)
	local top = rawjson.members(response)
	local editable: { [string]: string } = {}
	for _, element in rawjson.elements(top.editable or "") do
		local entry = rawjson.members(element)
		editable[tern.json.decode(entry.key)] = boxText(entry.value)
	end
	local edits: { [string]: { before: string, after: string } } = {}
	for path, raw in rawjson.members(top.edits or "") do
		local change = rawjson.members(raw)
		edits[path] = { before = boxText(change.before), after = boxText(change.after) }
	end
	a.editableText, a.editsText = editable, edits
	local input = rawjson.members(top.permission_request or "").raw_input
	a.rawInputText = if input ~= nil and input ~= "null" then rawjson.pretty(input) else nil
end

-- The `edits` object as raw JSON, or nil when no box differs from the text it showed. Each value is
-- the text as typed, so nulls and large integers survive. `bad` lists paths whose JSON does not parse.
function approval.edits(a: Approval, draft: (key: string) -> string?): (string?, { string })
	local members: { string } = {}
	local bad: { string } = {}
	for _, entry in a.editable do
		local key = entry.key
		local typed = draft(key)
		if typed == nil or typed == a.editableText[key] then
			continue
		end
		if type(entry.value) == "string" then
			table.insert(members, `{tern.json.encode(key)}:{tern.json.encode(typed)}`)
		elseif pcall(tern.json.decode, typed) then
			table.insert(members, `{tern.json.encode(key)}:{typed}`)
		else
			table.insert(bad, key)
		end
	end
	return if #members > 0 then "{" .. table.concat(members, ",") .. "}" else nil, bad
end

-- ─── Reading ────────────────────────────────────────────────────────────────

function approval.typeLabel(a: Approval): string
	if a.gate then
		return "Node gate"
	elseif a.type == "tool_call" then
		return "Tool call"
	elseif a.type == "proposal" then
		return "Proposal"
	end
	return "Request"
end

function approval.originText(origin: { [string]: any }): string
	local kind = if origin.kind == "flow"
		then "Flow"
		elseif origin.kind == "chat" then "Chat"
		elseif origin.kind == "continued_chat" then "Continued chat"
		elseif origin.client then `MCP: {origin.client}`
		else "MCP client"
	local label = string.match(origin.label or "", "^%s*(.-)%s*$") :: string
	if label == "" or label == kind or string.sub(label, 1, #kind + 1) == kind .. ":" then
		return if label ~= "" then label else kind
	end
	return `{kind} · {label}`
end

-- The pending call's own reason, unless it only restates the command shown beside it.
function approval.reason(a: Approval): string?
	local request = a.permission_request
	local reason = string.match(if request and request.reason then request.reason else "", "^%s*(.-)%s*$") :: string
	if a.status ~= "pending" or reason == "" then
		return nil
	end
	local command = string.match(a.details.command or "", "^%s*(.-)%s*$") :: string
	if command ~= "" and string.find(reason, command, 1, true) ~= nil then
		return nil
	end
	return reason
end

function approval.describeDecision(a: Approval): string
	local mcp = a.origin.kind == "mcp"
	if a.status == "pending" then
		return "Waiting for a decision"
	elseif a.status == "expired" then
		if mcp then
			return "Timed out; the MCP client was told"
		elseif a.gate then
			return "Timed out; the node was denied and did not run"
		elseif a.type == "request" and a.on_timeout then
			local port = if a.on_timeout == "error" then "the error port" else `port {a.on_timeout}`
			return `Timed out; the flow continued on {port}`
		end
		return "Timed out without a decision"
	elseif a.status == "approved" then
		return `Approved by {a.decided_by or "unknown"}`
	end
	return `Denied by {a.decided_by or "unknown"}`
		.. (if a.comment then " (steering sent)" else "")
		.. (if a.cancel_run then ", run stopped" else "")
		.. (if a.gate then "; the node did not run" else "")
end

function approval.notice(a: Approval): string
	if a.status == "approved" then
		return if a.gate then "Approved. The node will run." else "Approved."
	elseif a.cancel_run then
		return "Denied. The run was stopped."
	elseif a.gate then
		return if a.comment then "Denied with steering. The node did not run." else "Denied. The node did not run."
	end
	return if a.comment then "Denied. Your steering was sent." else "Denied."
end

-- Queue order: soonest deadline first, then those without one, oldest first.
function approval.sortPending(list: { Approval })
	table.sort(list, function(a, b)
		local da, db = times.parse(a.expires_at), times.parse(b.expires_at)
		if da ~= db then
			if da and db then
				return da < db
			end
			return da ~= nil
		end
		local ca, cb = times.parse(a.created_at) or 0, times.parse(b.created_at) or 0
		if ca ~= cb then
			return ca < cb
		end
		return a.id < b.id
	end)
end

return approval
