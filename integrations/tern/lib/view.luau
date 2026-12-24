--!strict
-- The `main` region: top bar, banners, connection states and the list beside (or replaced by) the detail.

local detail = require("./view_detail")
local inbox = require("./inbox")
local sensors = require("./sensors")
local state_ = require("./state")
local store = require("./store")
local times = require("./times")
local w = require("./widgets")

type State = state_.State

local ui = tern.ui

local view = {}

local WIDE_COLS = 100
local FILTERS = {
	{ id = "all", label = "All" },
	{ id = "approvals", label = "Approvals" },
	{ id = "notes", label = "Notes" },
	{ id = "sensors", label = "Sensors" },
}

function view.wide(cx: BlockCx): boolean
	return cx.cols >= WIDE_COLS
end

local function bar(state: State): Node
	local children: { Node } = {}
	for _, f in FILTERS do
		local count = if f.id == "approvals" then #store.approvals elseif f.id == "notes" then #store.notes else 0
		local label = if count > 0 then `{f.label} {count}` else f.label
		table.insert(children, w.button(label, "filter=" .. f.id, { on = state.filter == f.id, size = "sm" }))
	end
	table.insert(children, ui.node("row", { key = "spacer", grow = 1 }))
	local counts = store.counts
	if counts then
		if counts.paused then
			table.insert(children, w.badge("paused", "Paused", "error"))
		end
		table.insert(
			children,
			w.line("activity", `{counts.running} running · {counts.queued} queued`, "muted", "hal.activity")
		)
		table.insert(
			children,
			w.button(if counts.paused then "Resume" else "Pause", if counts.paused then "resume" else "pause", {
				key = "killswitch",
				size = "sm",
				variant = if counts.paused then "primary" else nil,
				disabled = store.busy.killswitch,
				title = if counts.paused
					then "Start queued runs and resume sensors"
					else "Stop sensors and new nodes; let running work finish",
			})
		)
	end
	if state.filter == "all" or state.filter == "notes" then
		table.insert(
			children,
			w.button("Select", "select-mode", { on = state.selecting, size = "sm", variant = "quiet" })
		)
	end
	table.insert(children, w.button("Refresh", "refresh", { size = "sm", variant = "quiet" }))
	local address = string.gsub(store.url, "^https?://", "")
	table.insert(children, w.button(address, "url", { size = "sm", variant = "quiet", title = "Change the hal URL" }))
	return ui.node("row", { key = "bar", role = "hal.bar", gap = "xs", wrap = true }, children)
end

local function urlRow(state: State): Node
	local children: { Node } = {
		ui.node(
			"col",
			{ key = "grow", grow = 1 },
			{ w.field(state, "url", "input", { placeholder = "https://host" }) }
		),
		w.button("Save", "url-save", { size = "sm", variant = "primary" }),
		w.button("Cancel", "url-cancel", { size = "sm", variant = "quiet" }),
	}
	local col: { Node } = { ui.node("row", { key = "row", gap = "xs" }, children) }
	if state.urlError then
		table.insert(col, w.line("error", state.urlError, "error", "hal.url-error"))
	end
	return ui.node("col", { key = "url", role = "hal.url" }, col)
end

local function banners(state: State, out: { Node })
	local notice = state.notice
	if notice then
		table.insert(
			out,
			ui.node("row", { key = "notice", role = "hal.notice", tone = notice.tone, gap = "xs" }, {
				ui.node("text", { key = "text", spans = { ui.span(notice.text) }, grow = 1 }),
				w.button("Dismiss", "dismiss", { size = "sm", variant = "quiet" }),
			})
		)
	end
	local toast = state.toast
	if toast then
		local children: { Node } = { ui.node("text", { key = "text", spans = { ui.span(toast.message) }, grow = 1 }) }
		if toast.ids then
			table.insert(children, w.button("Undo", "undo", { size = "sm" }))
		end
		table.insert(out, ui.node("row", { key = "toast", role = "hal.toast", gap = "xs" }, children))
	end
	if state.selecting then
		-- Only notes still listed: one archived elsewhere is not counted.
		local n = 0
		for _, note in store.notes do
			if state.selected[note.id] then
				n += 1
			end
		end
		table.insert(
			out,
			ui.node("row", { key = "bulk", role = "hal.bulk", gap = "xs", wrap = true }, {
				ui.node("text", { key = "count", spans = { ui.span(`{n} selected`, "muted") } }),
				w.button("Select all", "select-all", { size = "sm", variant = "quiet" }),
				w.button("Archive", "bulk=archive", { size = "sm", disabled = n == 0 or store.busy.bulk }),
				w.button("Mark read", "bulk=mark_read", { size = "sm", disabled = n == 0 or store.busy.bulk }),
			})
		)
	end
	if store.error ~= "" then
		table.insert(out, w.line("failed", "Could not refresh: " .. store.error, "error", "hal.load-error"))
	end
	if state.filter == "sensors" and store.sensorsError ~= "" then
		table.insert(
			out,
			w.line("sensors-failed", "Could not load sensors: " .. store.sensorsError, "error", "hal.load-error")
		)
	end
	if store.truncated then
		table.insert(out, w.line("truncated", "Only the first 1000 of each are loaded.", "muted", "hal.truncated"))
	end
end

local function item(state: State, row: inbox.Row): Node
	local data = row.data
	local p: { [string]: any } = { key = row.key, role = "hal.row" }
	if row.kind == "sensor" then
		return sensors.item(row.key, data)
	elseif row.kind == "approval" then
		local left = times.left(data.expires_at)
		p.label = { ui.span(data.title, "strong") }
		p.detail = { ui.span(data.details.command or data.description, "muted") }
		p.value = { ui.span(if left then times.countdown(left) else times.ago(data.created_at), "warning") }
		p.icon = "shield"
		p.tone = if data.priority == "urgent" then "error" else "warning"
	else
		local title = (if data.starred then "★ " else "") .. data.title
		p.label = { ui.span(title, if data.read then "" else "strong") }
		p.detail = { ui.span(data.flow_id .. (if data.dry_run then " · dry-run" else ""), "muted") }
		p.value = { ui.span(times.ago(data.created_at), "muted") }
		p.icon = if state.selected[row.id] then "check" elseif data.read then "note" else "inbox"
		p.tone = if state.selected[row.id]
			then "accent"
			elseif data.priority == "urgent" then "error"
			elseif data.priority == "high" then "warning"
			else nil
	end
	return ui.node("item", p)
end

local function list(state: State, cx: BlockCx): Node
	local rows = inbox.rows(store.approvals, store.notes, store.sensors, state.filter)
	local items: { Node } = {}
	local selected: string? = nil
	for _, row in rows do
		table.insert(items, item(state, row))
		if row.key == state.cursor then
			selected = "main.body.list.rows." .. row.key
		end
	end
	local empty = if state.filter == "approvals"
		then "No pending approvals"
		elseif state.filter == "notes" then "No notes"
		elseif state.filter == "sensors" then if store.sensors then "No sensors" else "Loading sensors…"
		else "Nothing waiting"
	return ui.node("col", { key = "list", role = "hal.list" }, {
		ui.node("list", {
			key = "rows",
			selected = selected,
			empty = { ui.span(empty, "muted") },
			-- Its own scroller, so the cursor stays in view; a row is taller than a cell.
			max = { lines = math.max(5, math.floor((cx.rows - 6) * 0.72)) },
		}, items),
	})
end

local function screen(state: State): Node
	local children: { Node } = {}
	if store.connection == "offline" then
		table.insert(children, w.line("head", "hal is offline", "title"))
		table.insert(children, w.line("why", `Could not reach {store.url}: {store.error}`, "muted"))
		table.insert(children, w.line("next", "Retrying automatically.", "muted"))
	elseif store.connection == "auth" then
		table.insert(children, w.line("head", "hal refused access", "title"))
		table.insert(
			children,
			w.line(
				"why",
				`{store.url} answered: {store.error}. This plugin sends no credentials: hal has to trust the connection, `
					.. "either as localhost or by your Tailscale identity.",
				"muted"
			)
		)
	else
		table.insert(children, w.line("head", "Loading hal…", "muted"))
		if store.error ~= "" then
			table.insert(children, w.line("why", store.error, "error"))
		end
	end
	table.insert(children, w.button("Retry", "retry", { variant = "primary" }))
	return ui.node("col", { key = "state", role = "hal.state", gap = "sm" }, children)
end

local function body(state: State, cx: BlockCx): Node
	if store.connection ~= "online" then
		return screen(state)
	end
	local panes: { Node }
	if view.wide(cx) then
		panes = { list(state, cx), detail.render(state) }
	else
		panes = { if state.open then detail.render(state) else list(state, cx) }
	end
	return ui.node("split", {
		-- A second key per layout, so the dragged widths of the wide one survive a narrow spell.
		key = "body",
		grow = 1,
		sizes = (if #panes == 2 then { 0.36, 0.64 } else { 1 }) :: { number },
		min = (if #panes == 2 then { "24ch", "40ch" } else nil) :: { string }?,
	}, panes)
end

-- The id the worker gives the node keyed `key`, mirroring its `<parent>.<key or index>` naming.
local function findId(node: Node, id: string, key: string): string?
	for i, child in node.c or ({} :: { Node }) do
		local own = if child.p and child.p.key then child.p.key else i - 1
		local childId = `{id}.{own}`
		if own == key then
			return childId
		end
		local found = findId(child, childId, key)
		if found then
			return found
		end
	end
	return nil
end

function view.render(state: State, cx: BlockCx): BlockView
	state.fieldKeys = {}
	local children: { Node } = { bar(state) }
	if state.fields.url then
		table.insert(children, urlRow(state))
	end
	if store.connection == "online" then
		banners(state, children)
	end
	table.insert(children, body(state, cx))
	local main = ui.node("col", { role = "hal.app" }, children)

	local target: string? = nil
	for key, name in state.fieldKeys do
		if name == state.focus then
			target = findId(main, "main", key)
		end
	end
	-- A focused field that is no longer drawn must not keep swallowing keys.
	if state.focus and target == nil then
		state.focus = nil
		state.focusDirty = true
	end
	if state.focusDirty then
		state.focusDirty = false
		cx:frame({ { "focus", target or tern.json.null :: any } })
	end
	return { main = main }
end

return view
