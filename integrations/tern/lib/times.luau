--!strict
local times = {}

-- UTC seconds of an RFC 3339 time in UTC, which is how hal writes every time.
function times.parse(s: string?): number?
	if s == nil then
		return nil
	end
	local y, mo, d, h, mi, sec = string.match(s, "^(%d+)-(%d+)-(%d+)T(%d+):(%d+):(%d+%.?%d*)")
	if y == nil then
		return nil
	end
	-- Counted by hand: Tern's `os.time` reads a table as local time.
	local month = tonumber(mo) :: number
	local year = (tonumber(y) :: number) - (if month <= 2 then 1 else 0)
	local dayOfYear = (153 * ((month + 9) % 12) + 2) // 5 + (tonumber(d) :: number) - 1
	local days = year * 365 + year // 4 - year // 100 + year // 400 + dayOfYear - 719468
	return days * 86400 + (tonumber(h) :: number) * 3600 + (tonumber(mi) :: number) * 60 + (tonumber(sec) :: number)
end

-- Seconds until `deadline`, never negative; nil without a deadline.
function times.left(deadline: string?): number?
	local t = times.parse(deadline)
	return if t then math.max(0, t - os.time()) else nil
end

function times.countdown(seconds: number): string
	if seconds <= 0 then
		return "expired"
	end
	local total = math.ceil(seconds)
	local h, m, s = total // 3600, total % 3600 // 60, total % 60
	return if h > 0 then string.format("%dh %02dm", h, m) else string.format("%d:%02d", m, s)
end

-- How long until a scheduled time.
function times.due(at: string?): string
	local left = times.left(at)
	if left == nil then
		return ""
	elseif left <= 0 then
		return "due"
	elseif left < 60 then
		return `in {math.ceil(left)}s`
	elseif left < 3600 then
		return `in {left // 60}m`
	elseif left < 86400 then
		return `in {left // 3600}h`
	end
	return `in {left // 86400}d`
end

function times.ago(at: string?): string
	local t = times.parse(at)
	if t == nil then
		return ""
	end
	local s = math.max(0, os.time() - t)
	if s < 60 then
		return "now"
	elseif s < 3600 then
		return `{s // 60}m`
	elseif s < 86400 then
		return `{s // 3600}h`
	end
	return `{s // 86400}d`
end

return times
