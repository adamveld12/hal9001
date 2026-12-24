--!strict
local sse = {}

-- A chunk can end anywhere, even mid line, so the unfinished tail is kept for the next one.
function sse.parser(dispatch: (event: string, data: string) -> ()): (chunk: string) -> ()
	local pending = ""
	local event = ""
	local data: { string } = {}

	local function line(s: string)
		if s == "" then
			if #data > 0 then
				dispatch(if event == "" then "message" else event, table.concat(data, "\n"))
			end
			event = ""
			table.clear(data)
			return
		end
		local field, value = string.match(s, "^([^:]*):? ?(.*)$")
		if field == "event" then
			event = value :: string
		elseif field == "data" then
			table.insert(data, value :: string)
		end
	end

	return function(chunk: string)
		pending ..= chunk
		local from = 1
		while true do
			local newline = string.find(pending, "\n", from, true)
			if newline == nil then
				break
			end
			line((string.gsub(string.sub(pending, from, newline - 1), "\r$", "")))
			from = newline + 1
		end
		pending = string.sub(pending, from)
	end
end

return sse
