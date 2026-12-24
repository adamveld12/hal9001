--!strict
local controller = require("./lib/controller")
local store = require("./lib/store")

tern.block.define("inbox", controller.def)

tern.chrome.widget("counts", {
	name = "hal inbox",
	description = "Approvals waiting and unread notes in hal9001",
	icon = "inbox",
	render = function()
		local counts = store.counts
		if counts == nil then
			return nil
		end
		return {
			text = `{counts.pending} pending · {counts.unread} unread`,
			tone = if counts.pending > 0 then "warn" else "muted",
		}
	end,
})

tern.on("unload", function()
	store.stop()
end)

store.start()
