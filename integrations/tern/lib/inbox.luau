--!strict
-- The web inbox's rules (web/src/pages/inbox): list order, question answers and interaction status.

export type Note = { [string]: any }
export type Kind = "approval" | "note" | "sensor"
export type Row = { key: string, kind: Kind, id: string, data: any }
export type Selection = { choices: { string }, otherOn: boolean }

local inbox = {}

function inbox.key(kind: Kind, id: string): string
	return string.sub(kind, 1, 1) .. "-" .. id
end

function inbox.parseKey(key: string): (Kind, string)
	local initial = string.sub(key, 1, 1)
	local kind: Kind = if initial == "a" then "approval" elseif initial == "s" then "sensor" else "note"
	return kind, string.sub(key, 3)
end

-- Pending approvals first (already in queue order), then notes in the server's priority order.
-- Sensors are a list of their own, never part of "all".
function inbox.rows(approvals: { any }, notes: { Note }, sensors: { any }?, filter: string): { Row }
	local rows: { Row } = {}
	if filter == "sensors" then
		for _, s in sensors or ({} :: { any }) do
			table.insert(rows, { key = inbox.key("sensor", s.id), kind = "sensor", id = s.id, data = s })
		end
		return rows
	end
	if filter ~= "notes" then
		for _, a in approvals do
			table.insert(rows, { key = inbox.key("approval", a.id), kind = "approval", id = a.id, data = a })
		end
	end
	if filter ~= "approvals" then
		for _, n in notes do
			table.insert(rows, { key = inbox.key("note", n.id), kind = "note", id = n.id, data = n })
		end
	end
	return rows
end

-- The row to move to when `key` leaves the list: the next one, else the previous.
function inbox.neighbor(keys: { string }, key: string): string?
	local i = table.find(keys, key)
	if i == nil then
		return nil
	end
	return keys[i + 1] or keys[i - 1]
end

-- ─── Questions ──────────────────────────────────────────────────────────────

-- A single-choice question takes one option or Other; a multi question toggles.
function inbox.toggleChoice(q: any, current: Selection, label: string): Selection
	if not q.multi then
		return { choices = { label }, otherOn = false }
	end
	local picked: { string } = {}
	for _, option in q.options do
		local on = table.find(current.choices, option.label) ~= nil
		if on ~= (option.label == label) then
			table.insert(picked, option.label)
		end
	end
	return { choices = picked, otherOn = current.otherOn }
end

function inbox.toggleOther(q: any, current: Selection): Selection
	if not q.multi then
		return { choices = {}, otherOn = true }
	end
	return { choices = current.choices, otherOn = not current.otherOn }
end

-- One answer per unanswered question that has a valid selection, in question order.
function inbox.answers(questions: { any }, selection: (id: string) -> (Selection?, string)): { any }
	local answers: { any } = {}
	for _, q in questions do
		local sel, typed = selection(q.id)
		if q.answer or sel == nil then
			continue
		end
		local other = if sel.otherOn then string.match(typed, "^%s*(.-)%s*$") :: string else ""
		local choices: { string } = {}
		for _, option in q.options do
			if table.find(sel.choices, option.label) then
				table.insert(choices, option.label)
			end
		end
		local count = #choices + (if other ~= "" then 1 else 0)
		if count == 0 or (not q.multi and count ~= 1) then
			continue
		end
		local answer: { [string]: any } = { question_id = q.id }
		if #choices > 0 then
			answer.choices = choices
		end
		if other ~= "" then
			answer.other = other
		end
		table.insert(answers, answer)
	end
	return answers
end

function inbox.unanswered(questions: { any }): number
	local n = 0
	for _, q in questions do
		if not q.answer then
			n += 1
		end
	end
	return n
end

function inbox.answerText(answer: any): string
	-- Decoded JSON arrays carry a protected metatable, which `table.clone` refuses.
	local parts: { string } = table.move(answer.choices, 1, #answer.choices, 1, {})
	if answer.other and answer.other ~= "" then
		table.insert(parts, `Other: {answer.other}`)
	end
	return table.concat(parts, ", ")
end

-- ─── Interactions ───────────────────────────────────────────────────────────

function inbox.active(note: Note): boolean
	for _, i in note.interactions do
		if i.status == "running" or i.status == "waiting_for_approval" then
			return true
		end
	end
	return false
end

inbox.CHIPS = {
	running = { label = "Running…", tone = "info" },
	waiting_for_approval = { label = "Waiting for approval", tone = "warning" },
	done = { label = "Done", tone = "success" },
	failed = { label = "Failed", tone = "error" },
}

-- Note links come from agent output: only web pages are opened.
function inbox.webLink(link: string): boolean
	return (string.match(string.lower(link), "^https?://[^%s%c]+$")) ~= nil
end

return inbox
