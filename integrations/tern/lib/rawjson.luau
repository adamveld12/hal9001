--!strict
-- Slices of a JSON text that already decoded. `tern.json.decode` drops null members and rounds large
-- integers, so anything sent back or shown exactly is read from the response text.

local rawjson = {}

-- The index of the quote closing the string that opens at `from`.
local function stringEnd(s: string, from: number): number
	local at = from + 1
	while true do
		local found = string.find(s, '["\\]', at) :: number
		if string.sub(s, found, found) == '"' then
			return found
		end
		at = found + 2
	end
end

local function skipSpace(s: string, from: number): number
	return string.find(s, "%S", from) or #s + 1
end

-- The last index of the value that starts at `from`.
local function valueEnd(s: string, from: number): number
	local first = string.sub(s, from, from)
	if first == '"' then
		return stringEnd(s, from)
	elseif first ~= "{" and first ~= "[" then
		return (string.find(s, "[%s,%]}]", from) or #s + 1) - 1
	end
	local depth, at = 0, from
	while true do
		local found = string.find(s, '["{}%[%]]', at) :: number
		local c = string.sub(s, found, found)
		if c == '"' then
			found = stringEnd(s, found)
		elseif c == "{" or c == "[" then
			depth += 1
		else
			depth -= 1
			if depth == 0 then
				return found
			end
		end
		at = found + 1
	end
end

-- The values of an object, keyed by the decoded member name. Empty for anything else.
function rawjson.members(s: string): { [string]: string }
	local out: { [string]: string } = {}
	local at = skipSpace(s, 1)
	if string.sub(s, at, at) ~= "{" then
		return out
	end
	at = skipSpace(s, at + 1)
	while string.sub(s, at, at) == '"' do
		local close = stringEnd(s, at)
		local name = tern.json.decode(string.sub(s, at, close))
		local from = skipSpace(s, skipSpace(s, close + 1) + 1)
		local to = valueEnd(s, from)
		out[name] = string.sub(s, from, to)
		at = skipSpace(s, skipSpace(s, to + 1) + 1)
	end
	return out
end

-- The items of an array, in order. Empty for anything else.
function rawjson.elements(s: string): { string }
	local out: { string } = {}
	local at = skipSpace(s, 1)
	if string.sub(s, at, at) ~= "[" then
		return out
	end
	at = skipSpace(s, at + 1)
	while at <= #s and string.sub(s, at, at) ~= "]" do
		local to = valueEnd(s, at)
		table.insert(out, string.sub(s, at, to))
		at = skipSpace(s, to + 1)
		if string.sub(s, at, at) == "," then
			at = skipSpace(s, at + 1)
		end
	end
	return out
end

-- Re-indents without touching a token, so numbers and nulls stay exactly as written.
function rawjson.pretty(s: string): string
	local out: { string } = {}
	local depth, at = 0, skipSpace(s, 1)
	local function line()
		table.insert(out, "\n" .. string.rep("  ", depth))
	end
	while at <= #s do
		local c = string.sub(s, at, at)
		local to = at
		if c == '"' then
			to = stringEnd(s, at)
			table.insert(out, string.sub(s, at, to))
		elseif c == "{" or c == "[" then
			local nextAt = skipSpace(s, at + 1)
			local following = string.sub(s, nextAt, nextAt)
			if following == "}" or following == "]" then
				table.insert(out, c .. following)
				to = nextAt
			else
				depth += 1
				table.insert(out, c)
				line()
			end
		elseif c == "}" or c == "]" then
			depth -= 1
			line()
			table.insert(out, c)
		elseif c == "," then
			table.insert(out, c)
			line()
		elseif c == ":" then
			table.insert(out, ": ")
		else
			table.insert(out, c)
		end
		at = skipSpace(s, to + 1)
	end
	return table.concat(out)
end

return rawjson
