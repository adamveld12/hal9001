--!strict
-- The detail pane: one approval, note or sensor.

local approval = require("./approval")
local diff = require("./diff")
local inbox = require("./inbox")
local sensors = require("./sensors")
local state_ = require("./state")
local store = require("./store")
local times = require("./times")
local w = require("./widgets")

type State = state_.State

local ui = tern.ui

local detail = {}

local REASON_LINES = 8
local PRIORITY_TONE: { [string]: string } = { urgent = "error", high = "warning", normal = "muted", low = "muted" }

-- Diffing is the costly part of a render, and a countdown renders every second.
local diffCache: { [any]: { Node } } = setmetatable({}, { __mode = "k" }) :: any

local function heading(key: string, label: string): Node
	return w.line(key, label, "muted strong")
end

local function diffs(a: approval.Approval): { Node }
	local nodes = diffCache[a]
	if nodes == nil then
		nodes = {}
		for i, d in a.details.diffs do
			table.insert(
				nodes,
				ui.node(
					"card",
					{ key = "diff" .. i, role = "hal.diff", head = { ui.span(d.path or "Edit", "path") } },
					{
						ui.node("diff", { key = "body", path = d.path, hunks = diff.hunks(d.old or "", d.new) }),
					}
				)
			)
		end
		diffCache[a] = nodes
	end
	return nodes
end

local function approvalHead(a: approval.Approval, out: { Node })
	table.insert(out, w.line("title", a.title, "title", "hal.title"))
	local badges: { Node } = {
		w.badge("type", approval.typeLabel(a), "accent"),
		w.badge(
			"status",
			a.status,
			if a.status == "pending" then "warning" elseif a.status == "approved" then "success" else "error"
		),
	}
	if a.priority ~= "normal" then
		table.insert(badges, w.badge("priority", a.priority, PRIORITY_TONE[a.priority]))
	end
	if a.details.dry_run then
		table.insert(badges, w.badge("dry", "dry run", "warning"))
	end
	local left = if a.status == "pending" then times.left(a.expires_at) else nil
	if left then
		table.insert(badges, w.line("left", "time left " .. times.countdown(left), "muted", "hal.time-left"))
	else
		table.insert(badges, w.line("age", times.ago(a.created_at), "muted"))
	end
	table.insert(out, ui.node("row", { key = "badges", role = "hal.badges", gap = "xs", wrap = true }, badges))
	if left == 0 then
		table.insert(
			out,
			w.line("deadline", "Past the approval timeout. Waiting for hal to mark it expired.", "warning")
		)
	end
	if a.status == "pending" and a.held then
		local note = a.held_note
			or "Held: the steering limit for this conversation was reached. The agent was told to stop and wait."
		table.insert(out, w.line("held", note, "warning", "hal.held"))
	end
end

local function approvalBody(state: State, a: approval.Approval, out: { Node })
	local d = a.details
	local agent = a.description_by == "agent"
	local head: { Node } = { heading("label", "Description") }
	if agent then
		table.insert(head, w.badge("agent", "agent-written", "info"))
	end
	table.insert(out, ui.node("row", { key = "dhead", gap = "xs" }, head))
	table.insert(out, w.md("description", a.description, "hal.description"))

	table.insert(out, heading("details", if d.tool then `Details · {d.tool}` else "Details"))
	if d.command then
		table.insert(out, w.code("command", d.command, "sh", "hal.command"))
	end
	local reason = approval.reason(a)
	if reason then
		local lines = string.split(reason, "\n")
		local clipped = #lines > REASON_LINES
		local shown = if clipped and not state.reasonOpen then table.concat(lines, "\n", 1, REASON_LINES) else reason
		table.insert(out, heading("rlabel", "Reason"))
		table.insert(out, w.code("rtext", shown, nil, "hal.reason"))
		if clipped then
			table.insert(out, w.button(if state.reasonOpen then "Show less" else "Show all", "reason", { size = "sm" }))
		end
	end
	table.move(diffs(a), 1, #d.diffs, #out + 1, out)
	if #d.fields > 0 then
		local items: { any } = {}
		for _, f in d.fields do
			table.insert(items, { k = { ui.span(f.key, "muted") }, v = { ui.span(f.value) } })
		end
		table.insert(out, ui.node("kv", { key = "fields", role = "hal.fields", items = items }))
	end
	local body = if string.find(d.body_md, "%S") then d.body_md else a.proposal_md or ""
	if string.find(body, "%S") then
		table.insert(out, w.md("body", body, "hal.body"))
	end
	if a.rawInputText then
		table.insert(
			out,
			ui.node(
				"card",
				{ key = "raw", head = { ui.span("Raw input", "muted") }, collapsible = true, collapsed = true },
				{
					w.code("json", a.rawInputText, "json"),
				}
			)
		)
	end

	local source = "Source: " .. approval.originText(a.origin)
	if a.flow_id then
		source ..= ` · flow {a.flow_id} · node {a.node_id or "?"}`
	end
	table.insert(out, w.line("source", source, "muted", "hal.source"))
end

local function approvalActions(state: State, a: approval.Approval, out: { Node })
	if a.status ~= "pending" then
		table.insert(out, w.line("decision", approval.describeDecision(a), "strong", "hal.decision"))
		if a.comment then
			table.insert(out, w.line("comment", "Steering: " .. a.comment, nil, "hal.steering-sent"))
		end
		if next(a.editsText) then
			table.insert(out, heading("edited", "Edited before approving"))
			local paths: { string } = {}
			for path in a.editsText do
				table.insert(paths, path)
			end
			table.sort(paths)
			for i, path in paths do
				local e = a.editsText[path]
				table.insert(out, w.line("path" .. i, path, "mono muted"))
				table.insert(out, w.code("before" .. i, e.before))
				table.insert(out, w.code("after" .. i, e.after))
			end
		end
		return
	end
	local offered = approval.offered(a)
	local busy = store.busy[inbox.key("approval", a.id)] == true
	if #a.editable > 0 then
		table.insert(out, w.line("editnote", "You can edit these before approving. Denying ignores edits.", "muted"))
		for _, e in a.editable do
			table.insert(out, w.line("ek" .. e.key, e.key, "mono muted"))
			table.insert(out, w.field(state, "edit:" .. e.key, "editor", { aria = e.key }, a.editableText[e.key]))
		end
	end
	local buttons: { Node } = {
		w.button("Approve", "approve", { variant = "primary", keys = { "a" }, disabled = busy }),
	}
	if offered.approveAuto then
		table.insert(
			buttons,
			w.button("Approve + Auto Approval Mode", "approve_auto", {
				disabled = busy,
				title = "Also approve later calls of this conversation without asking, except sensitive ones.",
			})
		)
	end
	table.insert(buttons, w.button("Deny", "deny", { variant = "danger", keys = { "d" }, disabled = busy }))
	local boxShown = offered.steering
		and (state.steerOpen or (state.fields.steer ~= nil and state.fields.steer.text ~= ""))
	if offered.steering then
		table.insert(buttons, w.button("Additional steering", "steer", { variant = "quiet", on = boxShown }))
	end
	if offered.denyStop then
		table.insert(
			buttons,
			w.button("Deny + stop", "deny_stop", { variant = "danger", keys = { "c" }, disabled = busy })
		)
	end
	table.insert(out, ui.node("row", { key = "actions", role = "hal.actions", gap = "xs", wrap = true }, buttons))
	if boxShown then
		table.insert(
			out,
			w.field(state, "steer", "editor", {
				placeholder = "Tell the agent what to do instead. Sent with Deny or Deny + stop.",
				aria = "Additional steering",
			})
		)
	end
end

local function questions(state: State, note: inbox.Note, free: boolean, out: { Node })
	for qi, q in note.questions do
		local children: { Node } = { w.line("q", q.question, "strong") }
		if q.answer then
			table.insert(children, w.line("answer", inbox.answerText(q.answer), "success", "hal.answer"))
		else
			local sel = state.picks[q.id] or { choices = {}, otherOn = false }
			for oi, option in q.options do
				local label = option.label .. (if q.recommended == oi - 1 then " (recommended)" else "")
				local row: { Node } = {
					w.button(label, `choice={qi}:{oi}`, {
						size = "sm",
						on = table.find(sel.choices, option.label) ~= nil,
						disabled = not free,
					}),
				}
				if option.description ~= "" then
					table.insert(row, w.line("about", option.description, "muted"))
				end
				table.insert(children, ui.node("row", { key = "o" .. oi, gap = "sm", wrap = true }, row))
			end
			table.insert(
				children,
				w.button("Other", "other=" .. qi, { size = "sm", on = sel.otherOn, disabled = not free })
			)
			if sel.otherOn then
				table.insert(children, w.field(state, "other:" .. q.id, "input", { placeholder = "Your answer" }))
			end
		end
		local head = if q.header ~= "" then q.header else "Question"
		if q.multi then
			head ..= " · pick any"
		end
		table.insert(
			out,
			ui.node("card", { key = "q" .. qi, role = "hal.question", head = { ui.span(head) } }, children)
		)
	end
	local open = inbox.unanswered(note.questions)
	if open > 0 then
		local n = #detail.answers(state, note)
		local label = if n == 0 then "Send answers" else `Send answers ({n} of {open})`
		table.insert(out, w.button(label, "answers", { variant = "primary", disabled = not free or n == 0 }))
	end
end

function detail.answers(state: State, note: inbox.Note): { any }
	return inbox.answers(note.questions, function(id)
		local typed = state.fields["other:" .. id]
		return state.picks[id], if typed then typed.text else ""
	end)
end

local function followUp(state: State, note: inbox.Note, out: { Node })
	local free = not inbox.active(note) and not store.busy[inbox.key("note", note.id)]
	questions(state, note, free, out)
	if #note.actions > 0 then
		local buttons: { Node } = {}
		for i, action in note.actions do
			local label = action.label .. (if action.used then " (used)" else "")
			table.insert(
				buttons,
				w.button(label, "action=" .. (i - 1), { disabled = action.used or not free, title = action.prompt })
			)
		end
		table.insert(out, ui.node("row", { key = "next", role = "hal.note-actions", gap = "xs", wrap = true }, buttons))
	end
	if note.can_reply then
		table.insert(out, w.field(state, "reply", "editor", { placeholder = "Reply to the agent", aria = "Reply" }))
		local typed = state.fields.reply
		table.insert(
			out,
			w.button("Send reply", "reply", {
				keys = { "cmd", "enter" },
				disabled = not free or typed == nil or not string.find(typed.text, "%S"),
			})
		)
	end
	for i, interaction in note.interactions do
		local chip = inbox.CHIPS[interaction.status]
		local row: { Node } = {
			w.badge("chip", chip.label, chip.tone),
			w.line("summary", interaction.summary, "strong"),
		}
		local extra = if interaction.status == "done"
			then interaction.result
			elseif interaction.status == "failed" then interaction.error
			else nil
		if extra then
			table.insert(row, w.line("result", extra, "muted"))
		end
		if interaction.status == "waiting_for_approval" and interaction.approval_id then
			table.insert(row, w.button("Review approval", "approval=" .. interaction.approval_id, { size = "sm" }))
		end
		table.insert(out, ui.node("row", { key = "i" .. i, role = "hal.interaction", gap = "xs", wrap = true }, row))
	end
end

local function noteBody(state: State, note: inbox.Note, out: { Node })
	table.insert(out, w.line("title", note.title, "title", "hal.title"))
	local badges: { Node } = { w.badge("priority", note.priority, PRIORITY_TONE[note.priority]) }
	if note.dry_run then
		table.insert(badges, w.badge("dry", "dry-run", "info"))
	end
	if note.parse_error then
		table.insert(badges, w.badge("parse", "parse error", "warning"))
	end
	if note.archived then
		table.insert(badges, w.badge("archived", "archived", "muted"))
	end
	local from = if note.source == "mcp"
		then `MCP client {note.client or "?"}`
		else `flow {note.flow_id} · node {note.node_id}`
	table.insert(badges, w.line("from", `{from} · {times.ago(note.created_at)}`, "muted"))
	table.insert(out, ui.node("row", { key = "badges", role = "hal.badges", gap = "xs", wrap = true }, badges))
	table.insert(
		out,
		ui.node("row", { key = "marks", gap = "xs", wrap = true }, {
			w.button(if note.read then "Mark unread" else "Mark read", "read", { size = "sm", keys = { "u" } }),
			w.button(if note.starred then "Unstar" else "Star", "star", { size = "sm", keys = { "s" } }),
			w.button(if note.archived then "Unarchive" else "Archive", "archive", { size = "sm", keys = { "e" } }),
			w.button("Open in web", "web", { size = "sm", variant = "quiet", keys = { "o" } }),
		})
	)

	if note.parse_error then
		table.insert(out, w.line("raw", "The agent's note could not be parsed; this is its final message.", "warning"))
		table.insert(out, w.code("summary", note.summary_md, nil, "hal.summary"))
	else
		table.insert(out, w.md("summary", note.summary_md, "hal.summary"))
	end
	if note.suggested_reply then
		table.insert(
			out,
			ui.node("card", { key = "suggested", role = "hal.suggested", head = { ui.span("Suggested reply") } }, {
				w.code("text", note.suggested_reply),
				w.button("Copy reply", "copy-reply", { size = "sm" }),
			})
		)
	end
	followUp(state, note, out)
	if #note.links > 0 then
		table.insert(out, heading("links", "Links"))
		for i, link in note.links do
			local label = if link.label ~= "" then link.label else link.url
			local row: { Node } = {}
			if inbox.webLink(link.url) then
				table.insert(row, w.button(label, "link=" .. i, { size = "sm" }))
			else
				table.insert(row, w.line("label", label))
			end
			table.insert(row, w.line("url", link.url, "muted"))
			table.insert(out, ui.node("row", { key = "l" .. i, role = "hal.link", gap = "xs", wrap = true }, row))
		end
	end
end

function detail.render(state: State): Node
	local key = state.open
	local out: { Node } = {}
	if key == nil then
		table.insert(out, w.line("none", "Select an item and press Enter.", "muted"))
		return ui.node("col", { key = "none", role = "hal.detail" }, out)
	end
	local kind, id = inbox.parseKey(key)
	local data = store.details[key]
	table.insert(out, w.button("Back to list", "back", { size = "sm", variant = "quiet", keys = { "esc" } }))
	if kind == "sensor" then
		sensors.detail(state, key, id, out)
	elseif data == nil then
		table.insert(out, w.line("loading", store.missing[key] or "Loading…", "muted"))
	elseif kind == "approval" then
		if key == state.advancedTo then
			state.shownAt = state.shownAt or tern.now()
		end
		approvalHead(data, out)
		approvalBody(state, data, out)
		approvalActions(state, data, out)
		table.insert(out, w.button("Open in web", "web", { size = "sm", variant = "quiet", keys = { "o" } }))
	else
		noteBody(state, data, out)
	end
	return ui.node("col", { key = key, role = "hal.detail", gap = "sm" }, out)
end

return detail
