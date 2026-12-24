--!strict
-- The `inbox` block: keys, events and what they send to hal.

local approval = require("./approval")
local detail = require("./view_detail")
local inbox = require("./inbox")
local state_ = require("./state")
local store = require("./store")
local text = require("./text")
local times = require("./times")
local urls = require("./url")
local view = require("./view")

type State = state_.State

local TOAST_MS = 10000
local GUARD_MS = 1000

local runs: { [number]: State } = {}
-- The URL each block's cursor and drafts belong to.
local urlOf: { [State]: string } = setmetatable({}, { __mode = "k" }) :: any

local controller = {}

local function alive(state: State): boolean
	if runs[state.cx.pane] ~= state then
		return false
	end
	for _, p in tern.pane.list() do
		if p.pane == state.cx.pane then
			return true
		end
	end
	return false
end

local function rows(state: State): { inbox.Row }
	return inbox.rows(store.approvals, store.notes, store.sensors, state.filter)
end

local function rowKeys(state: State): { string }
	local keys: { string } = {}
	for _, row in rows(state) do
		table.insert(keys, row.key)
	end
	return keys
end

-- The note's full record, else its list row.
local function noteFor(key: string?): inbox.Note?
	if key == nil then
		return nil
	end
	local kind, id = inbox.parseKey(key)
	if kind ~= "note" then
		return nil
	end
	for _, n in store.notes do
		if n.id == id then
			return n
		end
	end
	return store.details[key]
end

local function setFocus(state: State, name: string?)
	if state.focus ~= name then
		state.focus = name
		state.focusDirty = true
	end
end

local function say(state: State, message: string, tone: string)
	state.notice = { text = message, tone = tone }
end

local function toast(state: State, message: string, ids: { string }?)
	if state.toastTimer then
		state.toastTimer:cancel()
	end
	local shown = { message = message, ids = ids }
	state.toast = shown
	state.toastTimer = tern.timer(TOAST_MS, function()
		if alive(state) and state.toast == shown then
			state.toast = nil
			state.cx:render()
		end
	end)
end

local function resetDrafts(state: State)
	local url = state.fields.url
	state.fields = {}
	state.fields.url = url
	state.picks = {}
	state.steerOpen = false
	state.reasonOpen = false
	state.replayArmed = false
	if state.focus ~= "url" then
		setFocus(state, nil)
	end
end

local function open(state: State, key: string)
	if state.open ~= key then
		resetDrafts(state)
	end
	state.open = key
	state.cursor = key
	store.fetchDetail(key)
end

local function close(state: State)
	resetDrafts(state)
	state.open = nil
end

local function replaceNote(data: inbox.Note)
	for i, n in store.notes do
		if n.id == data.id then
			store.notes[i] = data
		end
	end
	store.details[inbox.key("note", data.id)] = data
end

-- Sends a write for the block and reports a failure in it; `done` runs on success.
local function send(state: State, busyKey: string, method: string, path: string, body: string, done: (data: any) -> ())
	store.send(busyKey, method, path, body, function(data, err)
		if not alive(state) then
			return
		end
		if data then
			done(data)
		elseif err then
			say(state, err.message, "error")
		end
		state.cx:render()
	end)
end

local function patch(state: State, key: string, body: { [string]: boolean })
	local _, id = inbox.parseKey(key)
	local field = next(body) :: string
	send(state, `patch:{id}:{field}`, "PATCH", "/api/inbox/" .. id, tern.json.encode(body), replaceNote)
end

local function toggleArchive(state: State, key: string)
	local note = noteFor(key)
	if note == nil then
		return
	end
	local _, id = inbox.parseKey(key)
	local archive = not note.archived
	local next = if archive then inbox.neighbor(rowKeys(state), key) else nil
	send(state, "patch:" .. id, "PATCH", "/api/inbox/" .. id, tern.json.encode({ archived = archive }), function(data)
		replaceNote(data)
		toast(state, if archive then "Archived 1 item." else "Restored 1 item.", if archive then { id } else nil)
	end)
	if not archive then
		return
	end
	if state.cursor == key then
		state.cursor = next
	end
	if state.open == key then
		if next then
			open(state, next)
		else
			close(state)
		end
	end
end

local function bulk(state: State, action: string, ids: { string })
	if #ids == 0 then
		return
	end
	local body = tern.json.encode({ action = action, ids = tern.json.array(ids) })
	send(state, "bulk", "POST", "/api/inbox/bulk", body, function(result)
		local verb = if action == "archive"
			then "Archived"
			elseif action == "unarchive" then "Restored"
			else "Marked read:"
		local message = `{verb} {result.changed} {if result.changed == 1 then "item" else "items"}.`
		if result.skipped_starred > 0 then
			message ..= ` {result.skipped_starred} starred kept.`
		end
		if action ~= "unarchive" then
			state.selected = {}
			state.selecting = false
		end
		toast(state, message, if action == "archive" and result.changed > 0 then result.changed_ids else nil)
	end)
end

local function decide(state: State, action: approval.Action)
	local key = state.open
	-- Only the approval whose detail is in front, never a row of the list.
	if key == nil or state.cursor ~= key or store.connection ~= "online" or store.busy[key] then
		return
	end
	local kind, id = inbox.parseKey(key)
	local a = store.details[key]
	if kind ~= "approval" or a == nil then
		return
	end
	local steer = state.fields.steer
	local decision = approval.decision(a, action, if steer then steer.text else "")
	if decision == nil then
		return
	end
	local body = tern.json.encode(decision.body)
	if decision.verb == "approve" and #a.editable > 0 then
		local edits, bad = approval.edits(a, function(path)
			local field = state.fields["edit:" .. path]
			return if field then field.text else nil
		end)
		if #bad > 0 then
			say(state, `Fix the edit of {table.concat(bad, ", ")}: it is not valid JSON.`, "error")
			return
		end
		if edits then
			local rest = if body == "{}" then "" else string.sub(body, 2, -2) .. ","
			body = `\{{rest}"edits":{edits}}`
		end
	end
	local pending: { string } = {}
	for _, other in store.approvals do
		table.insert(pending, inbox.key("approval", other.id))
	end
	local next = inbox.neighbor(pending, key)
	setFocus(state, nil)
	store.send(key, "POST", `/api/approvals/{id}/{decision.verb}`, body, function(data, err)
		if not alive(state) then
			return
		end
		if data then
			store.details[key] = data
			for i, other in store.approvals do
				if other.id == id then
					table.remove(store.approvals, i)
					break
				end
			end
			say(state, approval.notice(data), "success")
			if state.open == key then
				if next then
					open(state, next)
					state.advancedTo, state.shownAt = next, nil
				else
					resetDrafts(state)
				end
			end
		elseif err and err.kind == "conflict" then
			say(state, "That approval was already decided or expired.", "warning")
			store.fetchDetail(key)
		elseif err then
			say(state, err.message, "error")
		end
		state.cx:render()
	end)
end

local function sendAnswers(state: State, note: inbox.Note)
	local answers = detail.answers(state, note)
	if #answers == 0 or inbox.active(note) then
		return
	end
	local key = inbox.key("note", note.id)
	local body = tern.json.encode({ answers = tern.json.array(answers) })
	send(state, key, "POST", `/api/inbox/{note.id}/answers`, body, function(data)
		replaceNote(data)
		state.picks = {}
		setFocus(state, nil)
	end)
end

local function sendReply(state: State, note: inbox.Note)
	local field = state.fields.reply
	if field == nil or not string.find(field.text, "%S") or not note.can_reply or inbox.active(note) then
		return
	end
	local body = tern.json.encode({ text = field.text })
	send(state, inbox.key("note", note.id), "POST", `/api/inbox/{note.id}/reply`, body, function(data)
		replaceNote(data)
		if state.fields.reply == field then
			state.fields.reply = nil :: any
			setFocus(state, nil)
		end
	end)
end

local function openDetailNote(state: State): inbox.Note?
	local key = state.open
	return if key then store.details[key] else nil
end

local function openWeb(state: State, cx: BlockCx)
	local key = state.open or state.cursor
	local path = if state.filter == "sensors" then "/sensors" else "/inbox"
	if key then
		local kind, id = inbox.parseKey(key)
		path = if kind == "sensor"
			then "/sensors/" .. id
			else "/inbox" .. (if kind == "approval" then "/approval/" else "/") .. id
	end
	cx:open(store.url .. path)
end

-- Sensors have their own rows, so moving to or from them drops the cursor and the open detail.
local function setFilter(state: State, filter: string)
	if (state.filter == "sensors") ~= (filter == "sensors") then
		close(state)
		state.cursor, state.cursorAt = nil, 1
		state.selecting, state.selected = false, {}
	end
	state.filter = filter
	if filter == "sensors" then
		store.refreshSensors()
	end
end

local function setPaused(state: State, id: string, verb: "pause" | "resume")
	store.send("sensor:" .. id, "POST", `/api/sensors/{id}/{verb}`, "{}", function(data, err)
		if data then
			for i, s in store.sensors or ({} :: { any }) do
				if s.id == id then
					(store.sensors :: { any })[i] = data
				end
			end
		elseif err and alive(state) then
			say(state, `Could not {verb} the sensor: {err.message}`, "error")
			state.cx:render()
		end
	end)
end

local function editUrl(state: State)
	if state.fields.url == nil then
		state.fields.url = text.new(store.url)
	end
	setFocus(state, "url")
end

local function cancelUrl(state: State)
	state.fields.url = nil :: any
	state.urlError = nil
	setFocus(state, nil)
end

local function saveUrl(state: State)
	local field = state.fields.url
	if field == nil then
		return
	end
	local value, reason = urls.normalize(field.text)
	if value == nil then
		state.urlError = reason
		setFocus(state, "url")
		return
	end
	cancelUrl(state)
	store.setUrl(value)
end

local function select(state: State, key: string?)
	if key == nil then
		return
	end
	local kind, id = inbox.parseKey(key)
	if kind == "note" then
		state.selected[id] = (if state.selected[id] then nil else true) :: any
	end
end

local function move(state: State, delta: number)
	local keys = rowKeys(state)
	if #keys == 0 then
		return
	end
	local at = if state.cursor then table.find(keys, state.cursor) else nil
	local to = if at then math.clamp(at + delta, 1, #keys) else 1
	state.cursor, state.cursorAt = keys[to], to
end

-- A terminal key carries no repeat flag and a decision moves on to the next approval, so a held a/d/c
-- would decide the whole queue. Clicks are not guarded.
local function decideByKey(state: State, action: approval.Action): boolean
	local now = tern.now()
	local shownAt = state.shownAt
	local held = now < state.quietUntil
		or (state.open == state.advancedTo and (shownAt == nil or now - shownAt < GUARD_MS))
	state.quietUntil = now + GUARD_MS
	if not held then
		decide(state, action)
	end
	return not held
end

local function fieldKey(state: State, name: string, key: Key, cx: BlockCx): boolean
	local field = state.fields[name]
	local command = key.ctrl or key.meta
	local multiline = name == "steer" or name == "reply" or string.sub(name, 1, 5) == "edit:"
	if key.name == "escape" then
		if name == "url" then
			cancelUrl(state)
		else
			setFocus(state, nil)
		end
		return true
	elseif key.name == "tab" then
		setFocus(state, nil)
		return true
	elseif key.name == "enter" and command and name == "reply" then
		local note = openDetailNote(state)
		if note then
			sendReply(state, note)
		end
		return true
	elseif key.name == "enter" and not multiline then
		if name == "url" then
			saveUrl(state)
		else
			setFocus(state, nil)
		end
		return true
	end
	return field ~= nil and text.key(field, key, multiline)
end

local function handleKey(state: State, key: Key, cx: BlockCx): boolean
	local focus = state.focus
	if focus then
		return fieldKey(state, focus, key, cx)
	end
	if key.ctrl or key.alt or key.meta then
		return false
	end
	local name = key.name
	if name == "r" then
		store.reload()
	elseif name == "o" then
		openWeb(state, cx)
	elseif store.connection ~= "online" then
		return false
	elseif name == "j" or name == "down" or name == "k" or name == "up" then
		if state.open and not view.wide(cx) then
			return false
		end
		move(state, if name == "j" or name == "down" then 1 else -1)
	elseif name == "enter" then
		if state.cursor == nil then
			return false
		end
		state.notice = nil
		open(state, state.cursor)
	elseif name == "escape" then
		if state.replayArmed then
			state.replayArmed = false
		elseif state.open then
			close(state)
		elseif state.selecting then
			state.selecting, state.selected = false, {}
		elseif state.notice or state.toast then
			state.notice, state.toast = nil, nil
		else
			return false
		end
	elseif key.shift or state.filter == "sensors" then
		-- No key runs or changes a sensor.
		return false
	elseif name == "a" then
		return decideByKey(state, "approve")
	elseif name == "d" then
		return decideByKey(state, "deny")
	elseif name == "c" then
		return decideByKey(state, "deny_stop")
	elseif name == "x" then
		state.selecting = true
		select(state, state.cursor)
	else
		local note = noteFor(state.cursor)
		local row = state.cursor
		if note == nil or row == nil then
			return false
		end
		if name == "e" then
			toggleArchive(state, row)
		elseif name == "s" then
			patch(state, row, { starred = not note.starred })
		elseif name == "u" then
			-- An explicit unread must survive reopening the note.
			store.autoRead[note.id] = true
			patch(state, row, { read = not note.read })
		else
			return false
		end
	end
	return true
end

local function action(state: State, act: string, value: string, cx: BlockCx)
	local note = openDetailNote(state)
	local key = state.open
	if act == "url" then
		editUrl(state)
		return
	elseif act == "url-save" then
		saveUrl(state)
		return
	elseif act == "url-cancel" then
		cancelUrl(state)
		return
	end
	if act == "approve" or act == "approve_auto" or act == "deny" or act == "deny_stop" then
		-- A click on the detail's button decides that detail wherever the cursor is.
		state.cursor = key
		decide(state, act :: approval.Action)
		return
	elseif act == "steer" then
		state.steerOpen = not state.steerOpen
		if not state.steerOpen then
			state.fields.steer = nil :: any
		end
		setFocus(state, if state.steerOpen then "steer" else nil)
		return
	end
	setFocus(state, nil)
	local kind, id = inbox.parseKey(key or "")
	if act == "filter" then
		setFilter(state, value)
	elseif act == "refresh" or act == "retry" then
		store.reload()
	elseif act == "pause" or act == "resume" then
		send(state, "killswitch", "POST", "/api/killswitch/" .. act, "{}", function(data)
			if store.counts then
				store.counts.paused = data.paused
			end
		end)
	elseif act == "dismiss" then
		state.notice = nil
	elseif act == "back" then
		close(state)
	elseif act == "web" then
		openWeb(state, cx)
	elseif kind == "sensor" and act == "run" then
		state.replayArmed = false
		store.poll(id, false)
	elseif kind == "sensor" and act == "replay" then
		state.replayArmed = true
	elseif act == "replay-cancel" then
		state.replayArmed = false
	elseif kind == "sensor" and act == "replay-confirm" then
		-- Only an armed confirmation starts live runs.
		if state.replayArmed then
			state.replayArmed = false
			store.poll(id, true)
		end
	elseif kind == "sensor" and (act == "sensor-pause" or act == "sensor-resume") then
		setPaused(state, id, if act == "sensor-pause" then "pause" else "resume")
	elseif kind == "sensor" and act == "poll-dismiss" then
		store.polls[id] = nil
	elseif act == "reason" then
		state.reasonOpen = not state.reasonOpen
	elseif act == "approval" then
		state.notice = nil
		open(state, inbox.key("approval", value))
	elseif act == "select-mode" then
		state.selecting = not state.selecting
		state.selected = {}
	elseif act == "select-all" then
		for _, n in store.notes do
			state.selected[n.id] = true
		end
	elseif act == "bulk" then
		local ids: { string } = {}
		for _, n in store.notes do
			if state.selected[n.id] then
				table.insert(ids, n.id)
			end
		end
		bulk(state, value, ids)
	elseif act == "undo" then
		local shown = state.toast
		state.toast = nil
		if shown and shown.ids then
			bulk(state, "unarchive", shown.ids)
		end
	elseif note == nil or key == nil then
		return
	elseif act == "read" then
		store.autoRead[note.id] = true
		patch(state, key, { read = not note.read })
	elseif act == "star" then
		patch(state, key, { starred = not note.starred })
	elseif act == "archive" then
		toggleArchive(state, key)
	elseif act == "copy-reply" then
		cx:copy(note.suggested_reply)
		toast(state, "Reply copied.")
	elseif act == "link" then
		local link = note.links[tonumber(value) or 0]
		if link and inbox.webLink(link.url) then
			cx:open(link.url)
		end
	elseif act == "choice" or act == "other" then
		local qi, oi = string.match(value, "^(%d+):?(%d*)$")
		local q = note.questions[tonumber(qi) or 0]
		if q == nil then
			return
		end
		local current = state.picks[q.id] or { choices = {}, otherOn = false }
		if act == "choice" then
			state.picks[q.id] = inbox.toggleChoice(q, current, q.options[tonumber(oi) :: number].label)
		else
			local pick = inbox.toggleOther(q, current)
			state.picks[q.id] = pick
			setFocus(state, if pick.otherOn then "other:" .. q.id else nil)
		end
	elseif act == "answers" then
		sendAnswers(state, note)
	elseif act == "action" then
		local index = tonumber(value) :: number
		local offered = note.actions[index + 1]
		if offered and not offered.used and not inbox.active(note) then
			send(state, key, "POST", `/api/inbox/{note.id}/actions/{index}`, "{}", replaceNote)
		end
	elseif act == "reply" then
		sendReply(state, note)
	end
end

local function lastSegment(id: string): string
	return string.match(id, "[^%.]*$") :: string
end

local function handleEvent(state: State, event: UiEvent, cx: BlockCx)
	local ev = event :: { [string]: any }
	if ev.ev == "focus" then
		local name = state.fieldKeys[lastSegment(ev.id)]
		if name then
			-- Tern waits for the focus op even when this block already routes keys there.
			state.focus = name
			state.focusDirty = true
		end
	elseif ev.ev == "edit" then
		local name = state.fieldKeys[lastSegment(ev.id)]
		local field = if name then state.fields[name] else nil
		if field then
			text.applyEdit(field, ev)
		end
	elseif ev.ev == "action" then
		action(state, ev.act, ev.value or "", cx)
	elseif ev.ev == "select" or ev.ev == "activate" then
		local key = lastSegment(ev.item)
		setFocus(state, nil)
		if state.selecting and string.sub(key, 1, 2) == "n-" then
			if ev.ev == "select" then
				state.cursor = key
				select(state, key)
			end
		else
			state.notice = nil
			open(state, key)
		end
	end
end

local function showStatus(state: State)
	local pending = if store.counts then store.counts.pending else 0
	if pending == state.status then
		return
	end
	state.status = pending
	if pending > 0 then
		local msg = `{pending} {if pending == 1 then "approval" else "approvals"} waiting`
		state.cx:status("blocked", { kind = "permission", msg = msg })
	else
		state.cx:status(nil)
	end
end

-- Opening a note marks it read once, so un-reading it sticks.
local function autoRead(state: State)
	local key = state.open
	local data = if key then store.details[key] else nil
	if key and data and inbox.parseKey(key) == "note" and not data.read and not store.autoRead[data.id] then
		store.autoRead[data.id] = true
		patch(state, key, { read = true })
	end
end

local function changed(state: State)
	if not alive(state) then
		return
	end
	if urlOf[state] ~= store.url then
		urlOf[state] = store.url
		close(state)
		state.cursor, state.cursorAt = nil, 1
		state.selecting, state.selected = false, {}
		state.toast, state.notice = nil, nil
	end
	-- A row that left the list hands the cursor to whatever took its place.
	if state.cursor and state.cursor ~= state.open and store.connection == "online" then
		local keys = rowKeys(state)
		local at = table.find(keys, state.cursor)
		if at then
			state.cursorAt = at
		else
			state.cursor = keys[math.min(state.cursorAt, #keys)]
		end
	end
	autoRead(state)
	showStatus(state)
	state.cx:render()
end

-- Countdowns redraw every second; a passed deadline is polled until hal marks it expired.
local function tick(state: State, n: number)
	if not alive(state) then
		return
	end
	local counting = false
	for _, a in store.approvals do
		local left = times.left(a.expires_at)
		if left then
			counting = true
			if left == 0 and n % 3 == 0 then
				store.refresh()
			end
		end
	end
	-- Sensor rows show times relative to now.
	if counting or state.filter == "sensors" then
		state.cx:render()
	end
	tern.timer(1000, function()
		tick(state, n + 1)
	end)
end

local features: { "edit" } = { "edit" }

local def: BlockDef<State> = {
	font = "sans",
	features = features,
	init = function(cx, _args, saved)
		local filter = if type(saved) == "table" and type(saved.filter) == "string" then saved.filter else "all"
		local state: State = {
			cx = cx,
			filter = filter,
			cursorAt = 1,
			focusDirty = false,
			fields = {},
			fieldKeys = {},
			steerOpen = false,
			reasonOpen = false,
			replayArmed = false,
			picks = {},
			selecting = false,
			selected = {},
			status = 0,
			quietUntil = 0,
		}
		runs[cx.pane] = state
		urlOf[state] = store.url
		store.subscribe(cx.pane, {
			changed = function()
				changed(state)
			end,
			open = function()
				return state.open
			end,
			sensors = function()
				return state.filter == "sensors"
			end,
		})
		showStatus(state)
		store.refresh()
		tick(state, 1)
		return state
	end,
	view = view.render,
	title = function(_state)
		local counts = store.counts
		return if counts and counts.pending > 0 then `hal · {counts.pending}` else "hal"
	end,
	key = handleKey,
	event = handleEvent,
	unmount = function(state, cx)
		if runs[cx.pane] == state then
			runs[cx.pane] = nil
			store.unsubscribe(cx.pane)
		end
	end,
	save = function(state)
		return { filter = state.filter }
	end,
}

controller.def = def

return controller
