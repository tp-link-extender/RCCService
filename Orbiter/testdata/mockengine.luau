-- Enough of RCC's engine to run the host script. The Go test puts this before the script, whose last line, RunService:Run(), runs the scenario below.
-- wait and delay are left out, as they never resume in an RCC job

local clock = 1000
local os = { time = function() return clock end }
local printed = {}
local function print(text) table.insert(printed, tostring(text)) end

local function signal()
	local handlers = {}
	return {
		connect = function(_, handler) table.insert(handlers, handler) end,
		fire = function(_, ...)
			for _, handler in ipairs(handlers) do handler(...) end
		end,
	}
end

-- anything the scenario doesn't care about accepts every call and field
local function stub()
	return setmetatable({}, {
		__index = function(self, key)
			local value = stub()
			rawset(self, key, value)
			return value
		end,
		__call = function() return stub() end,
	})
end

local present = {}
local Players = {
	PlayerAdded = signal(),
	PlayerRemoving = signal(),
	GetPlayers = function() return present end,
	SetAbuseReportUrl = function() end,
	SetR15TestUsername = function(self, name) self.r15Tester = name end,
}

local function leave(player)
	local index = table.find(present, player)
	if not index then return end
	table.remove(present, index)
	player.Parent = nil
	Players.PlayerRemoving:fire(player)
end

local function join(userId, ticket, username)
	local player = {
		userId = userId,
		Name = username or "user" .. userId,
		ConfirmR15Test = function(self) self.approved = true end,
		CharacterAppearance = "http://site/fetch?id=1&joinTicket=" .. ticket,
		Parent = Players,
		Kick = leave,
		Destroy = leave,
		Remove = leave,
	}
	table.insert(present, player)
	Players.PlayerAdded:fire(player)
	return player
end

local checks = {}

-- the tickets in a check's body
local function sentTickets(body)
	local tickets = {}
	for ticket in string.gmatch(body, '"([^"]*)"') do table.insert(tickets, ticket) end
	assert(body == '["' .. table.concat(tickets, '","') .. '"]', "not a JSON array: " .. body)
	return tickets
end

local respond = function() return "OK" end
local RunService = { Heartbeat = signal() }

local game = setmetatable({
	GetService = function(_, name)
		if name == "Players" then return Players end
		if name == "RunService" then return RunService end
		return stub()
	end,
	HttpPost = function(_, url, body, _, contentType)
		if string.find(url, "/validatejoin/", 1, true) then
			return if string.find(url, "ticket=refused", 1, true) then "NO" else "OK"
		end
		if string.find(url, "/checkplayers/", 1, true) then
			assert(url == "http://127.0.0.1:64990/checkplayers/42/tok", url)
			assert(contentType == "application/json", contentType)
			table.insert(checks, body)
			return respond(body)
		end
		return ""
	end,
}, { __index = function() return function() end end })

local function settings() return stub() end
local Enum = stub()
local ContentProvider, InsertService = stub(), stub()

-- advance runs a heartbeat once seconds have passed
local function advance(seconds)
	clock += seconds
	RunService.Heartbeat:fire()
end

local function expectPlayers(...)
	local ids = {}
	for _, player in ipairs(present) do table.insert(ids, player.userId) end
	local got, want = table.concat(ids, ","), table.concat({ ... }, ",")
	assert(got == want, `players are {got}, want {want}`)
end

function RunService.Run()
	advance(20)
	assert(#checks == 0, "checked an empty server")

	-- 2 clients of user 1, one of which has been replaced, and a refused player
	assert(Players.r15Tester == nil, "host selected an R15 tester")
	local first = join(1, "old-1", "LegacyTester")
	local second = join(1, "new_1", "LegacyTester")
	local other = join(2, "bob", "OtherPlayer")
	local refused = join(3, "refused", "LegacyTester")
	assert(not first.approved and not second.approved, "approved before validating")
	advance(1)
	expectPlayers(1, 1, 2)
	assert(not first.approved and not second.approved, "host enabled R15 after validation")
	assert(not other.approved and not refused.approved, "unapproved player received R15")

	advance(15)
	local sent = sentTickets(checks[#checks])
	table.sort(sent)
	assert(table.concat(sent, ",") == "bob,new_1,old-1", "sent " .. table.concat(sent, ","))

	local count = #checks
	advance(14)
	assert(#checks == count, "checked again within 15 seconds")

	-- every kind of failure removes nobody, and is tried again
	for _, failure in ipairs {
		function() error "HTTP 404 (Not Found)" end,
		function() return "NO\nbob" end,
		function() return "OKAY\nbob" end,
		function() return "" end,
		function() return "<html>\nOK\nbob" end,
		function() return nil end,
	} do
		respond = failure
		advance(15)
		expectPlayers(1, 1, 2)
	end
	assert(#checks == count + 6, "a failure stopped the checks")

	-- only the named ticket's client goes, though another shares its user id
	respond = function() return "OK\nold-1\nunknown" end
	advance(15)
	expectPlayers(1, 2)
	assert(present[1].CharacterAppearance:find("new_1", 1, true), "removed the wrong client")

	-- several at once
	join(4, "dave")
	advance(1)
	respond = function() return "OK\nnew_1\nbob" end
	advance(15)
	expectPlayers(4)
	assert(not checks[#checks]:find("old-1", 1, true), "still asks about a removed player")

	-- a player who can't be removed is tried again
	respond = function() return "OK\ndave" end
	local dave = present[1]
	local function stuck() error "cannot remove" end
	dave.Kick, dave.Destroy, dave.Remove = stuck, stuck, stuck
	advance(15)
	expectPlayers(4)
	dave.Parent, dave.Kick = Players, leave
	advance(15)
	expectPlayers()

	-- a player who leaves is forgotten, and an empty server asks nothing
	respond = function() return "OK" end
	leave(join(5, "erin"))
	local quiet = #checks
	advance(30)
	assert(#checks == quiet, "asked about nobody")

	-- a request never holds more than the Site accepts
	for i = 1, 230 do join(1000 + i, "t" .. i) end
	advance(1)
	advance(15)
	assert(#sentTickets(checks[#checks]) == 200, "sent too many tickets")

	for _, line in ipairs(printed) do
		for _, ticket in ipairs { "old-1", "new_1", "bob", "dave", "erin" } do
			assert(not line:find(ticket, 1, true), "a ticket was logged: " .. line)
		end
	end
end

-- the host script follows
