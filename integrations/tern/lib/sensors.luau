--!strict
-- Sensor rows and detail, with the web sensor pages' rules and wording (web/src/pages/sensors).

local state_ = require("./state")
local store = require("./store")
local times = require("./times")
local w = require("./widgets")

type State = state_.State

local ui = tern.ui

local sensors = {}

local STATE_TONE: { [string]: string } =
	{ idle = "success", running = "info", paused = "warning", failing = "error", invalid = "error" }
local KILLED = "Paused by the kill switch. Resume to poll."
local UNSCHEDULED = "No enabled flow subscribes to this sensor, so it is not polled on a schedule. Run now still works."

local function failed(run: any): boolean
	return run.status ~= "running" and run.status ~= "succeeded"
end

local function ago(at: string): string
	local s = times.ago(at)
	return if s == "now" then "just now" else s .. " ago"
end

local function nextPoll(status: any): string
	if status.manual then
		return "manual"
	elseif status.next_poll_at then
		return times.due(status.next_poll_at)
	end
	return if status.state == "paused" or status.state == "invalid" then "–" else "not scheduled"
end

local function lastRun(status: any): string
	local run = status.last_run
	if run == nil then
		return "never polled"
	end
	return `{if failed(run) then run.error or run.status else run.status} {ago(run.started_at)}`
end

local function validationErrors(s: any): { any }
	local errors: { any } = {}
	for _, d in s.diagnostics do
		if d.severity == "error" then
			table.insert(errors, d)
		end
	end
	return errors
end

function sensors.find(id: string): any
	for _, s in store.sensors or ({} :: { any }) do
		if s.id == id then
			return s
		end
	end
	return nil
end

function sensors.item(key: string, s: any): Node
	local status = s.status
	local line = `{status.state} · {lastRun(status)}`
	if #validationErrors(s) > 0 then
		line ..= " · validation errors"
	end
	local tone = STATE_TONE[status.state]
	return ui.node("item", {
		key = key,
		role = "hal.row",
		label = { ui.span(s.id, "strong") },
		detail = { ui.span(line, if tone == "error" then "error" else "muted") },
		value = { ui.span(nextPoll(status), "muted") },
		icon = if status.state == "paused" then "pause" else "activity",
		tone = tone,
	})
end

local function runRow(i: number, run: any): Node
	local about = `{ago(run.started_at)} · {run.trigger}`
	if run.item_count then
		about ..= ` · {run.item_count} {if run.item_count == 1 then "item" else "items"}, {run.new_count or 0} new`
	end
	if run.baseline then
		about ..= " · baseline"
	end
	local children: { Node } = {
		w.badge(
			"status",
			run.status,
			if failed(run) then "error" elseif run.status == "running" then "info" else "success"
		),
		w.line("about", about, "muted"),
	}
	if failed(run) then
		local why = run.error or run.status
		if run.exit_code then
			why ..= ` (exit {run.exit_code})`
		end
		table.insert(children, w.line("why", why, "error"))
	end
	return ui.node("row", { key = "r" .. i, role = "hal.run", gap = "xs", wrap = true }, children)
end

local function outcome(id: string, out: { Node })
	if store.busy["poll:" .. id] then
		table.insert(out, w.line("polling", "Polling… waiting for the poll to finish.", "strong", "hal.poll-running"))
		return
	end
	local result = store.polls[id]
	if result == nil then
		return
	end
	local children: { Node } = {}
	local run = result.run
	if run then
		local n = #run.flow_run_ids
		local runs = if n == 0 then "no flow runs" elseif n == 1 then "1 flow run" else `{n} flow runs`
		table.insert(children, w.badge("status", run.status, if failed(run) then "error" else "success"))
		table.insert(
			children,
			w.line("summary", `{run.new_events} new, {run.rerun_events} re-run → {runs}`, "strong")
		)
		if failed(run) then
			local why = run.error or run.status
			if run.exit_code then
				why ..= ` (exit {run.exit_code})`
			end
			table.insert(children, w.line("why", why, "error"))
		end
	else
		table.insert(children, w.line("why", result.error or "", "error"))
	end
	table.insert(children, w.button("Dismiss", "poll-dismiss", { size = "sm", variant = "quiet" }))
	table.insert(out, ui.node("row", { key = "outcome", role = "hal.outcome", gap = "xs", wrap = true }, children))
end

local function actions(state: State, s: any, out: { Node })
	local status = s.status
	local invalid = status.state == "invalid"
	local killed = store.counts ~= nil and store.counts.paused
	local polling = store.busy["poll:" .. s.id] == true
	local noRun = invalid or killed or polling
	table.insert(
		out,
		ui.node("row", { key = "actions", role = "hal.actions", gap = "xs", wrap = true }, {
			w.button("Run now", "run", {
				variant = "primary",
				disabled = noRun,
				title = "Run this sensor once now and send new items to its flows",
			}),
			w.button("Run now + replay seen items", "replay", { disabled = noRun, on = state.replayArmed }),
			w.button(
				if status.paused then "Resume" else "Pause",
				if status.paused then "sensor-resume" else "sensor-pause",
				{
					disabled = invalid or store.busy["sensor:" .. s.id],
					title = if status.paused
						then "Resume scheduled polls of this sensor"
						else "Stop scheduled polls of this sensor. Poll now still works.",
				}
			),
			w.button("Open in web", "web", { size = "sm", variant = "quiet", keys = { "o" } }),
		})
	)
	if killed then
		table.insert(out, w.line("killed", KILLED, "warning", "hal.killed"))
	end
	if state.replayArmed and not noRun then
		table.insert(
			out,
			ui.node("col", { key = "confirm", role = "hal.confirm", gap = "xs" }, {
				w.line(
					"warn",
					"Replaying sends every already-seen item to the enabled flows of this sensor again: it starts live flow runs.",
					"warning"
				),
				ui.node("row", { key = "buttons", gap = "xs" }, {
					w.button("Confirm replay", "replay-confirm", { variant = "danger" }),
					w.button("Cancel", "replay-cancel", { size = "sm", variant = "quiet" }),
				}),
			})
		)
	end
end

function sensors.detail(state: State, key: string, id: string, out: { Node })
	local s = sensors.find(id)
	if s == nil then
		table.insert(
			out,
			w.line("loading", if store.sensors then "This sensor no longer exists." else "Loading…", "muted")
		)
		return
	end
	local status = s.status
	table.insert(out, w.line("title", s.id, "title", "hal.title"))
	local badges: { Node } = { w.badge("state", status.state, STATE_TONE[status.state]) }
	if s.sensor and s.sensor.description then
		table.insert(badges, w.line("about", s.sensor.description, "muted"))
	end
	table.insert(out, ui.node("row", { key = "badges", role = "hal.badges", gap = "xs", wrap = true }, badges))

	local schedule = if status.manual
		then "manual"
		elseif s.sensor == nil then "–"
		elseif s.sensor.interval then `every {s.sensor.interval}`
		else `cron {s.sensor.cron}`
	local facts: { any } = {}
	local function fact(name: string, value: string)
		table.insert(facts, { k = { ui.span(name, "muted") }, v = { ui.span(value) } })
	end
	fact("Schedule", schedule)
	fact("Last run", lastRun(status))
	fact("Last success", if status.last_success_at then ago(status.last_success_at) else "–")
	fact("Next poll", nextPoll(status))
	fact("New items (24h)", tostring(status.new_items_24h))
	table.insert(out, ui.node("kv", { key = "facts", role = "hal.fields", items = facts }))

	for i, d in validationErrors(s) do
		table.insert(out, w.line("invalid" .. i, d.message, "error"))
	end
	if status.paused then
		local by = if status.paused_by then ` by {status.paused_by}` else ""
		local at = if status.paused_at then " " .. ago(status.paused_at) else ""
		table.insert(
			out,
			w.line("paused", `Paused{by}{at}. Scheduled polls are off; Run now still works.`, "warning", "hal.held")
		)
	elseif nextPoll(status) == "not scheduled" then
		table.insert(out, w.line("unscheduled", UNSCHEDULED, "muted"))
	end
	actions(state, s, out)
	outcome(s.id, out)

	table.insert(out, w.line("runs", "Recent runs", "muted strong"))
	local runs = store.sensorRuns[key]
	if runs == nil then
		table.insert(out, w.line("noruns", store.missing[key] or "Loading…", "muted"))
	elseif #runs == 0 then
		table.insert(out, w.line("noruns", "No polls yet", "muted"))
	else
		for i, run in runs do
			table.insert(out, runRow(i, run))
		end
	end
end

return sensors
