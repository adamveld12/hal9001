--!strict
-- One per plugin, shared by every block and the widget: the hal URL, the loaded lists and the live stream.
-- Every async result checks `epoch`, so nothing from a previous URL is applied.

local api = require("./api")
local approval = require("./approval")
local inbox = require("./inbox")
local sse = require("./sse")
local urls = require("./url")

export type Connection = "loading" | "online" | "offline" | "auth"
export type Counts = { pending: number, unread: number, running: number, queued: number, paused: boolean }
export type Subscriber = {
	changed: () -> (),
	-- The row key open in the block, whose full record is kept fresh.
	open: () -> string?,
	-- Whether the block lists sensors, which are only loaded then.
	sensors: () -> boolean,
}
export type Poll = { run: any?, error: string? }

local EVENTS = "status.changed,killswitch.changed,approval.created,approval.updated,inbox.created,inbox.updated,"
	.. "sensor.changed,sensor_run.created,sensor_run.updated,config.changed"
local MAX_PAGES = 5
local RECENT_RUNS = 10
-- A manual poll answers only when it ends, and a sensor's own timeout has no upper bound.
local POLL_PATIENCE_MS = 60 * 60 * 1000
-- The daemon writes a keepalive every 15 s.
local STALE_MS = 40000
local MAX_BACKOFF_MS = 30000

local store = {
	url = urls.DEFAULT,
	connection = "loading" :: Connection,
	error = "",
	counts = nil :: Counts?,
	approvals = {} :: { any },
	notes = {} :: { any },
	truncated = false,
	details = {} :: { [string]: any },
	missing = {} :: { [string]: string },
	-- Row keys with a write in flight.
	busy = {} :: { [string]: boolean },
	-- Notes already marked read by opening them.
	autoRead = {} :: { [string]: boolean },
	-- nil until loaded.
	sensors = nil :: { any }?,
	sensorsError = "",
	-- Recent runs by sensor row key.
	sensorRuns = {} :: { [string]: { any } },
	-- Outcome of the last Run now of each sensor id.
	polls = {} :: { [string]: Poll },
}

local subscribers: { [number]: Subscriber } = {}
local epoch = 0
local stopped = false
local streamId = 0
local streaming = false
local lastByte = 0
local backoff = 1000
local retry: TimerHandle? = nil
local refreshQueued = false
local refreshing = false
local again = false
local sensorsLoading = false
local sensorsAgain = false

local function notify()
	tern.chrome.refresh()
	for _, s in subscribers do
		s.changed()
	end
end

-- Running and queued are counted as the web header counts them.
local function countsOf(status: any): Counts
	return {
		pending = status.pending_approvals,
		unread = status.unread_inbox,
		running = status.running_flow_runs + status.running_agent_runs,
		queued = status.queue_total,
		paused = status.kill_switch.paused,
	}
end

local function reset()
	store.counts = nil
	store.approvals = {}
	store.notes = {}
	store.truncated = false
	store.details = {}
	store.missing = {}
	store.sensors, store.sensorsError, store.sensorRuns = nil, "", {}
end

local function fail(err: api.Err)
	if err.kind ~= "offline" and err.kind ~= "auth" then
		store.error = err.message
		notify()
		return
	end
	local connection: Connection = if err.kind == "auth" then "auth" else "offline"
	store.connection = connection
	store.error = err.message
	reset()
	notify()
end

-- A request whose callback is dropped when the URL changed in between.
local function request(
	method: string,
	path: string,
	body: string?,
	cb: (data: any, err: api.Err?) -> (),
	patience: number?
)
	local at = epoch
	api.request(store.url, method, path, body, function(data, err, response)
		if at == epoch and not stopped then
			-- One approval (read or decided), not the list.
			if data and response and string.find(path, "^/api/approvals/") then
				approval.attachText(data, response)
			end
			cb(data, err)
		end
	end, patience)
end

function store.fetchDetail(key: string)
	local kind, id = inbox.parseKey(key)
	if kind == "sensor" then
		request("GET", `/api/sensors/{id}/runs?limit={RECENT_RUNS}`, nil, function(data, err)
			if data then
				store.sensorRuns[key] = data.items
				store.missing[key] = nil
			elseif err then
				store.missing[key] = err.message
			end
			notify()
		end)
		return
	end
	local path = if kind == "approval" then "/api/approvals/" else "/api/inbox/"
	request("GET", path .. id, nil, function(data, err)
		if data then
			store.details[key] = data
			store.missing[key] = nil
		elseif err then
			store.missing[key] = err.message
		end
		notify()
	end)
end

local function pages(path: string, cb: (items: { any }?, more: boolean, err: api.Err?) -> ())
	local items: { any } = {}
	local function page(cursor: string?, n: number)
		local suffix = if cursor then "&cursor=" .. cursor else ""
		request("GET", path .. suffix, nil, function(data, err)
			if data == nil then
				cb(nil, false, err)
				return
			end
			table.move(data.items, 1, #data.items, #items + 1, items)
			local next = data.next_cursor
			if type(next) == "string" and next ~= "" and n < MAX_PAGES then
				page(next, n + 1)
			else
				cb(items, type(next) == "string" and next ~= "", nil)
			end
		end)
	end
	page(nil, 1)
end

local function sensorsShown(): boolean
	for _, s in subscribers do
		if s.sensors() then
			return true
		end
	end
	return false
end

-- Apart from `load`, so frequent polls do not reload approvals and notes. One request at a time.
function store.refreshSensors()
	if stopped or not sensorsShown() then
		return
	end
	if sensorsLoading then
		sensorsAgain = true
		return
	end
	sensorsLoading = true
	request("GET", "/api/sensors", nil, function(data, err)
		sensorsLoading = false
		if data then
			store.sensors, store.sensorsError = data.items, ""
		elseif err then
			store.sensorsError = err.message
		end
		notify()
		if sensorsAgain then
			sensorsAgain = false
			store.refreshSensors()
		end
	end)
end

local function fetchOpenRuns()
	local seen: { [string]: boolean } = {}
	for _, s in subscribers do
		local key = s.open()
		if key and not seen[key] and inbox.parseKey(key) == "sensor" then
			seen[key] = true
			store.fetchDetail(key)
		end
	end
end

local function load()
	refreshing = true
	local left = 3
	local failed: api.Err? = nil
	local approvals: { any }, notes: { any } = {}, {}
	local counts: Counts? = nil
	local truncated = false
	local function done(err: api.Err?)
		failed = failed or err
		left -= 1
		if left > 0 then
			return
		end
		refreshing = false
		if failed then
			fail(failed)
		else
			approval.sortPending(approvals)
			store.approvals, store.notes, store.counts, store.truncated = approvals, notes, counts, truncated
			store.connection, store.error = "online", ""
			local seen: { [string]: boolean } = {}
			for _, s in subscribers do
				local key = s.open()
				if key and not seen[key] then
					seen[key] = true
					store.fetchDetail(key)
				end
			end
			store.refreshSensors()
			notify()
		end
		if again then
			again = false
			store.refresh()
		end
	end
	pages("/api/approvals?status=pending&limit=200", function(items, more, err)
		approvals = items or {}
		truncated = truncated or more
		done(err)
	end)
	pages("/api/inbox?limit=200", function(items, more, err)
		notes = items or {}
		truncated = truncated or more
		done(err)
	end)
	request("GET", "/api/status", nil, function(data, err)
		if data then
			counts = countsOf(data)
		end
		done(err)
	end)
end

-- Coalesces bursts of events into one reload, and never runs two at once.
function store.refresh()
	if refreshQueued or stopped then
		return
	end
	if refreshing then
		again = true
		return
	end
	refreshQueued = true
	local at = epoch
	tern.timer(50, function()
		if at == epoch and not stopped then
			refreshQueued = false
			load()
		end
	end)
end

local function onEvent(event: string, data: string)
	if event == "stream.ready" then
		backoff = 1000
		store.refresh()
	elseif event == "status.changed" then
		local ok, envelope = pcall(tern.json.decode, data)
		if ok then
			store.counts = countsOf(envelope.data)
			notify()
			store.refresh()
		end
	elseif event == "config.changed" or string.sub(event, 1, 6) == "sensor" then
		store.refreshSensors()
		fetchOpenRuns()
	else
		store.refresh()
	end
end

local connect: () -> ()

local function scheduleConnect(ms: number)
	if retry then
		retry:cancel()
	end
	local at = epoch
	retry = tern.timer(ms, function()
		retry = nil
		if at == epoch and not stopped then
			connect()
		end
	end)
end

function connect()
	streamId += 1
	local id = streamId
	local feed = sse.parser(onEvent)
	local status = 0
	streaming = false
	lastByte = tern.now()
	tern.fetch(store.url .. "/api/stream?types=" .. EVENTS, {
		headers = { Accept = "text/event-stream" },
		-- Bounds a connection that died silently; a healthy one is reopened and reloaded.
		timeout_ms = 10 * 60 * 1000,
		stream = function(chunk, head)
			if id ~= streamId or stopped then
				return false
			end
			status = head.status
			if status ~= 200 then
				return false
			end
			streaming = true
			lastByte = tern.now()
			feed(chunk)
			return true
		end,
	}, function(r)
		if id ~= streamId or stopped then
			return
		end
		if status == 0 then
			status = r.status
		end
		if status == 401 or status == 403 then
			fail({ kind = "auth", message = `HTTP {status}` })
			scheduleConnect(MAX_BACKOFF_MS)
			return
		end
		if streaming then
			streaming = false
			scheduleConnect(500)
			return
		end
		fail({ kind = "offline", message = r.error or `HTTP {status}` })
		scheduleConnect(backoff)
		backoff = math.min(backoff * 2, MAX_BACKOFF_MS)
	end)
end

local function watch()
	if stopped then
		return
	end
	if streaming and tern.now() - lastByte > STALE_MS then
		connect()
	end
	tern.timer(15000, watch)
end

local function restart()
	backoff = 1000
	if retry then
		retry:cancel()
		retry = nil
	end
	connect()
	store.refresh()
end

function store.retry()
	store.connection = "loading"
	store.error = ""
	notify()
	restart()
end

function store.setUrl(value: string)
	epoch += 1
	store.url = value
	tern.kv.set("url", value)
	refreshing, refreshQueued, again = false, false, false
	sensorsLoading, sensorsAgain = false, false
	store.polls = {}
	store.busy = {}
	store.autoRead = {}
	reset()
	store.retry()
end

-- `r`: reload what is shown, and reconnect right away when the stream is down.
function store.reload()
	if streaming and store.connection == "online" then
		store.refresh()
	else
		store.retry()
	end
end

-- A write to hal. `key` is busy until it answers, and refuses a second write meanwhile.
function store.send(
	key: string,
	method: string,
	path: string,
	body: string,
	cb: (data: any, err: api.Err?) -> (),
	patience: number?
): boolean
	if store.busy[key] then
		return false
	end
	store.busy[key] = true
	notify()
	request(method, path, body, function(data, err)
		store.busy[key] = nil
		if err and (err.kind == "offline" or err.kind == "auth") then
			fail(err)
		end
		cb(data, err)
		store.refresh()
		notify()
	end, patience)
	return true
end

-- Run now. `replay` also sends already-seen items to the flows again.
function store.poll(id: string, replay: boolean)
	local key = "poll:" .. id
	if store.busy[key] then
		return
	end
	store.polls[id] = nil
	local body = if replay then tern.json.encode({ rerun_seen = true }) else "{}"
	store.send(key, "POST", `/api/sensors/{id}/poll`, body, function(data, err)
		if data then
			store.polls[id] = { run = data }
		elseif err then
			local message = if err.kind == "conflict"
				then "A poll of this sensor is already running."
				elseif err.kind == "paused" then "Paused by the kill switch. Resume to poll."
				elseif err.kind == "timeout" then "Still polling. The recent runs show how it ends."
				else err.message
			store.polls[id] = { error = message }
		end
	end, POLL_PATIENCE_MS)
end

function store.subscribe(id: number, subscriber: Subscriber)
	subscribers[id] = subscriber
end

function store.unsubscribe(id: number)
	subscribers[id] = nil
end

function store.start()
	local saved = tern.kv.get("url")
	if type(saved) == "string" then
		store.url = urls.normalize(saved) or urls.DEFAULT
	end
	watch()
	restart()
end

function store.stop()
	stopped = true
	if retry then
		retry:cancel()
		retry = nil
	end
end

return store
