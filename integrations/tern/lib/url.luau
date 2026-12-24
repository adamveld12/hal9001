--!strict
local url = {}

url.DEFAULT = "http://localhost:9001"

local LOOPBACK = { ["localhost"] = true, ["127.0.0.1"] = true, ["[::1]"] = true }

-- The base URL to use for `input`, or nil and why it is refused.
function url.normalize(input: string): (string?, string?)
	local s = string.match(input, "^%s*(.-)%s*$") :: string
	if string.find(s, "[%s%c\\]") ~= nil then
		return nil, "The URL has spaces or control characters"
	end
	local scheme, rest = string.match(s, "^(%a+)://(.*)$")
	if scheme == nil or rest == nil then
		return nil, "Start the URL with https:// or http://"
	end
	scheme = string.lower(scheme)
	if scheme ~= "http" and scheme ~= "https" then
		return nil, "Only https and http URLs work"
	end
	local authority = (string.gsub(rest, "/+$", ""))
	if string.find(authority, "[/?#]") ~= nil then
		return nil, "Use only scheme, host and port: no path, query or fragment"
	end
	if string.find(authority, "@", 1, true) ~= nil then
		return nil, "Credentials in the URL are not allowed"
	end
	local host, port = string.match(authority, "^(%[[%x:%.]+%])(.*)$")
	if host == nil then
		host, port = string.match(authority, "^([%w%.%-]+)(.*)$")
	end
	if host == nil or port == nil then
		return nil, "The URL has no valid host"
	end
	if port ~= "" then
		local n = tonumber(string.match(port, "^:(%d+)$"))
		if n == nil or n < 1 or n > 65535 then
			return nil, "The URL has an invalid port"
		end
	end
	host = string.lower(host)
	if scheme == "http" and not LOOPBACK[host] then
		return nil, "http is only allowed for localhost, 127.0.0.1 and [::1]. Use https for other hosts"
	end
	return `{scheme}://{host}{port}`, nil
end

return url
