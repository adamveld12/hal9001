--!strict
-- hal sends a diff as the old and new text; Tern's `diff` node wants hunks.

export type Hunk = { oldStart: number, newStart: number, lines: { string } }

local diff = {}

local CONTEXT = 3
-- Past this many cells the changed region is shown as removed then added, within the call budget.
local MAX_CELLS = 1000000

local function split(s: string): { string }
	local lines = string.split(s, "\n")
	if lines[#lines] == "" then
		table.remove(lines)
	end
	return lines
end

-- Every line of both sides, prefixed with "-", "+" or " ".
local function script(a: { string }, b: { string }): { string }
	local out: { string } = {}
	local head = 0
	while head < #a and head < #b and a[head + 1] == b[head + 1] do
		head += 1
		table.insert(out, " " .. a[head])
	end
	local tail = 0
	while tail < #a - head and tail < #b - head and a[#a - tail] == b[#b - tail] do
		tail += 1
	end
	local n, m = #a - head - tail, #b - head - tail
	local i, j = 1, 1
	if n * m <= MAX_CELLS then
		-- lcs[(i - 1) * w + j]: longest common subsequence of a from i and b from j in the changed region.
		local w = m + 1
		local lcs = table.create((n + 1) * w, 0)
		for x = n, 1, -1 do
			for y = m, 1, -1 do
				local at = (x - 1) * w + y
				lcs[at] = if a[head + x] == b[head + y] then lcs[at + w + 1] + 1 else math.max(lcs[at + w], lcs[at + 1])
			end
		end
		while i <= n and j <= m do
			local at = (i - 1) * w + j
			if a[head + i] == b[head + j] then
				table.insert(out, " " .. a[head + i])
				i += 1
				j += 1
			elseif lcs[at + w] >= lcs[at + 1] then
				table.insert(out, "-" .. a[head + i])
				i += 1
			else
				table.insert(out, "+" .. b[head + j])
				j += 1
			end
		end
	end
	for x = i, n do
		table.insert(out, "-" .. a[head + x])
	end
	for y = j, m do
		table.insert(out, "+" .. b[head + y])
	end
	for x = #a - tail + 1, #a do
		table.insert(out, " " .. a[x])
	end
	return out
end

function diff.hunks(old: string, new: string): { Hunk }
	local lines = script(split(old), split(new))
	local hunks: { Hunk } = {}
	local hunk: Hunk? = nil
	local oldLine, newLine, last = 1, 1, 0
	for i, line in lines do
		local kind = string.sub(line, 1, 1)
		if kind ~= " " then
			local from = math.max(last + 1, i - CONTEXT)
			if hunk == nil or from > last + 1 then
				local before = i - from
				hunk = { oldStart = oldLine - before, newStart = newLine - before, lines = {} }
				table.insert(hunks, hunk :: Hunk)
			end
			local current = hunk :: Hunk
			for k = from, i do
				table.insert(current.lines, lines[k])
			end
			last = i
		elseif hunk ~= nil and i == last + 1 then
			-- Trailing context, or the gap to a change close enough to share the hunk.
			local nextChange = false
			for k = i + 1, math.min(i + CONTEXT * 2, #lines) do
				if string.sub(lines[k], 1, 1) ~= " " then
					nextChange = true
					break
				end
			end
			local trailing = #hunk.lines
			local context = 0
			while context < trailing and string.sub(hunk.lines[trailing - context], 1, 1) == " " do
				context += 1
			end
			if nextChange or context < CONTEXT then
				table.insert(hunk.lines, line)
				last = i
			end
		end
		if kind ~= "+" then
			oldLine += 1
		end
		if kind ~= "-" then
			newLine += 1
		end
	end
	return hunks
end

return diff
