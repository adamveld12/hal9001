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
	local whole = math.floor(tonumber(sec) :: number)
	local epoch = os.time({
		year = tonumber(y) :: number,
		month = tonumber(mo) :: number,
		day = tonumber(d) :: number,
		hour = tonumber(h) :: number,
		min = tonumber(mi) :: number,
		sec = whole,
	})
	return if epoch then epoch + (tonumber(sec) :: number) - whole else nil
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
