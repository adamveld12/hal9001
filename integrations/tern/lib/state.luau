--!strict
-- What one block remembers; everything loaded from hal lives in the store.

local inbox = require("./inbox")
local text = require("./text")

export type State = {
	cx: BlockCx,
	filter: string,
	-- Row keys: the keyboard cursor and the item whose detail is open.
	cursor: string?,
	cursorAt: number,
	open: string?,
	focus: string?,
	focusDirty: boolean,
	fields: { [string]: text.Field },
	-- Node key of each field drawn by the last view, to its name.
	fieldKeys: { [string]: string },
	steerOpen: boolean,
	reasonOpen: boolean,
	-- Run now with replay was clicked once and waits for its confirmation.
	replayArmed: boolean,
	picks: { [string]: inbox.Selection },
	selecting: boolean,
	selected: { [string]: boolean },
	notice: { text: string, tone: string }?,
	toast: { message: string, ids: { string }? }?,
	toastTimer: TimerHandle?,
	urlError: string?,
	status: number,
	-- Guards a/d/c against a held key: ignored until `quietUntil`, and on an approval reached by
	-- auto-advance until it has been on screen a while.
	quietUntil: number,
	advancedTo: string?,
	shownAt: number?,
}

return {}
