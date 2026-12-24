--!strict
-- One REST call to hal. No credentials are sent: hal trusts localhost and Tailscale identity.

export type ErrorKind = "offline" | "auth" | "conflict" | "paused" | "timeout" | "error"
export type Err = { kind: ErrorKind, message: string }

local api = {}

local function failure(r: FetchResult): Err
	if r.error ~= nil then
		return { kind = "offline", message = r.error }
	end
	local message = `HTTP {r.status}`
	local ok, problem = pcall(tern.json.decode, r.body)
	if ok and type(problem) == "table" then
		local detail = problem.detail or problem.title
		if type(detail) == "string" then
			message = detail
		end
	end
	local kind: ErrorKind = if r.status == 401 or r.status == 403
		then "auth"
		elseif r.status == 409 then "conflict"
		elseif r.status == 423 then "paused"
		else "error"
	return { kind = kind, message = message }
end

-- `body` is raw JSON; hal wants a JSON content type on every request that is not a GET. On success
-- `cb` also gets the response text. With a `patience`, running out of it is a "timeout", not an unreachable hal.
function api.request(
	base: string,
	method: string,
	path: string,
	body: string?,
	cb: (data: any, err: Err?, response: string?) -> (),
	patience: number?
)
	local headers: { [string]: string } = { Accept = "application/json" }
	local payload = body
	if method ~= "GET" then
		headers["Content-Type"] = "application/json"
		payload = payload or "{}"
	end
	local options = { method = method, headers = headers, body = payload, timeout_ms = patience or 20000 }
	tern.fetch(base .. path, options, function(r)
		if patience and r.timed_out then
			cb(nil, { kind = "timeout", message = r.error or "timed out" })
			return
		end
		if r.error ~= nil or r.status >= 300 then
			cb(nil, failure(r))
			return
		end
		local ok, data = pcall(tern.json.decode, r.body)
		if ok then
			cb(data, nil, r.body)
		else
			cb(nil, { kind = "error", message = "hal sent a response that is not JSON. Is this URL hal?" })
		end
	end)
end

return api
