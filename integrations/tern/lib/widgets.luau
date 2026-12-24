--!strict
-- Small node builders shared by the two views. All text from hal goes into plain spans, or into
-- Markdown only after `safeMarkdown`.

local state_ = require("./state")
local text = require("./text")

type State = state_.State

local ui = tern.ui

local w = {}

function w.button(label: string, action: string, props: { [string]: any }?): Node
	local p: { [string]: any } = if props then table.clone(props) else {}
	p.text = label
	p.key = p.key or action
	p.actions = { click = action }
	return ui.node("button", p)
end

function w.line(key: string, value: string, style: string?, role: string?): Node
	return ui.node("text", { key = key, role = role, spans = { ui.span(value, style) } })
end

function w.badge(key: string, label: string, tone: string): Node
	local node = ui.badge(label, tone)
	local p: { [string]: any } = node.p or {}
	p.key = key
	node.p = p
	return node
end

-- Untrusted Markdown: sanitised, and without the Run button on its shell blocks.
function w.md(key: string, source: string, role: string?): Node
	return ui.node("md", { key = key, role = role, text = text.safeMarkdown(source), run = false })
end

function w.code(key: string, source: string, lang: string?, role: string?): Node
	return ui.node("code", { key = key, role = role, text = source, lang = lang })
end

function w.field(state: State, name: string, kind: "input" | "editor", props: { [string]: any }, initial: string?): Node
	local field = state.fields[name] or text.new(initial)
	state.fields[name] = field
	-- Names hold dots (edit paths), which node ids use as separators.
	local key = "f" .. (string.gsub(name, "[^%w%-]", "_"))
	while state.fieldKeys[key] and state.fieldKeys[key] ~= name do
		key ..= "_"
	end
	state.fieldKeys[key] = name
	local p: { [string]: any } = table.clone(props)
	p.key = key
	p.role = "hal.field"
	p.text = field.text
	p.cursor = field.cursor
	p.anchor = field.anchor
	if kind == "editor" then
		p.maxLines = p.maxLines or 8
	end
	return ui.node(kind, p)
end

return w
