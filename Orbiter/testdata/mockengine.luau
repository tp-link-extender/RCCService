-- Enough of RCC's engine to run the host script. The Go test puts this before the script, whose last line, RunService:Run(), runs the scenario below.
-- wait and delay are left out, as they never resume in an RCC job

local clock = 1000
local function tick() return clock end
local ypcall = pcall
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

local peers = {}
local NetworkServer = {
	GetChildren = function() return peers end,
	RequireMercuryAdmission = function(self) self.secure = true end,
	Start = function(self) assert(self.secure) end,
}
local function join(userId, ticket, username)
	local player = {
		userId = userId,
		UserId = userId,
		Name = username or "user" .. userId,
		ConfirmR15Test = function(self) self.approved = true end,
		CharacterAppearance = "https://site/fetch",
		Kick = leave,
		Destroy = leave,
		Remove = leave,
	}
	local peer = {
		Parent = NetworkServer, MachineAddress = "127.0.0.1", Port = #peers + 1, session = ticket,
		GetMercuryPendingPlayer = function(self) if self.Parent and not player.Parent then return player end end,
		ApproveMercuryPlayer = function(self, id, name)
			assert(player.UserId == id and player.Name == name)
			assert(ticket ~= "refused", "published denied player")
			player.Parent = Players
			table.insert(present, player)
			Players.PlayerAdded:fire(player)
			return true
		end,
		CloseConnection = function(self) self.Parent = nil end,
	}
	table.insert(peers, peer)
	player.peer = peer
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

local holdGroups = false
local heldGroups = {}
local game = setmetatable({
	GetService = function(_, name)
		if name == "Players" then return Players end
		if name == "NetworkServer" then return NetworkServer end
		if name == "RunService" then return RunService end
		return stub()
	end,
	HttpPostAsync = function(_, url, body, contentType)
		assert(string.find(url, "/validatejoin/", 1, true) and contentType == "text/plain")
		local action = string.match(url, "action=(%w+)")
		if action == "batch" or action == "receipts" then
			if action == "batch" and holdGroups then
				table.insert(heldGroups, coroutine.running())
				coroutine.yield()
			end
			local result = {"OK"}
			for i, line in ipairs(string.split(body, "\n")) do
				local port, id, name, ref = string.match(line, "^(%d+) (%d+) ([%w_]+) ?([%w_]*)$")
				local peer = peers[tonumber(port)]
				if action == "batch" then
					if not peer.hold and peer.session ~= "refused" then
						table.insert(result, i .. " " .. peer.session)
					end
				else
					assert(ref == peer.session and not peer.confirmed)
					peer.confirmed = true
				end
			end
			return table.concat(result, "\n")
		end
		local peer = peers[tonumber(string.match(url, "port=(%d+)"))]
		if action == "confirm" then
			assert(body == peer.session and not peer.confirmed)
			peer.confirmed = true
			return "OK"
		end
		assert(body == "x")
		if peer.hold then
			peer.waiting = coroutine.running()
			coroutine.yield()
		end
		if peer.session == "error" then error("request failed") end
		return if peer.session == "refused" then "NO" else "OK " .. peer.session
	end,
	HttpPost = function(_, url, body, synchronous, contentType)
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

	-- A pending request yields while other players stay active and new ones join.
	local existing = join(10, "existing")
	local slow = join(11, "slow")
	slow.peer.hold = true
	local fast = join(12, "fast")
	local failed = join(13, "error")
	advance(0.01)
	expectPlayers(10, 12)
	assert(existing.peer.confirmed and fast.peer.confirmed and not failed.peer.Parent)
	assert(slow.peer.waiting and slow.peer.Parent and not slow.peer.confirmed)
	advance(0.24)
	assert(slow.peer.Parent, "closed a join before the deadline")
	advance(0.02)
	assert(not slow.peer.Parent and not slow.peer.confirmed, "missed the deadline")
	assert(coroutine.resume(slow.peer.waiting))
	assert(not slow.peer.confirmed, "confirmed a late decision")
	local retry = join(11, "retry")
	advance(0.01)
	expectPlayers(10, 12, 11)
	assert(retry.peer.confirmed)
	-- A late reply can also resume before the next heartbeat gets to expire it.
	local late = join(14, "late")
	late.peer.hold = true
	advance(0.01)
	clock += 0.25
	assert(coroutine.resume(late.peer.waiting))
	assert(not late.peer.Parent and not late.peer.confirmed)
	expectPlayers(10, 12, 11)
	-- Multiple checks can expire on one heartbeat. A later join must be independent of their replies.
	for _, count in ipairs({4, 12, 32}) do
		local group = {}
		for i = 1, count do
			local candidate = join(20 + i, "group" .. count .. "_" .. i)
			candidate.peer.hold = true
			table.insert(group, candidate.peer)
		end
		advance(0.01)
		for i, peer in ipairs(group) do
			if i <= 4 then
				assert(peer.waiting and peer.Parent and not peer.confirmed)
			else
				assert(not peer.waiting and not peer.Parent and not peer.confirmed)
			end
		end
		local admitted = join(90, "healthy" .. count)
		advance(0.1)
		expectPlayers(10, 12, 11, 90)
		advance(0.16)
		for _, peer in ipairs(group) do
			assert(not peer.Parent and not peer.confirmed, "timed-out peer stayed connected")
		end
		local nextJoin = join(91, "next" .. count)
		advance(0.01)
		for i = 4, 1, -1 do
			assert(coroutine.resume(group[i].waiting))
			assert(not group[i].confirmed, "accepted an expired reply")
		end
		expectPlayers(10, 12, 11, 90, 91)
		assert(admitted.peer.confirmed and nextJoin.peer.confirmed)
		leave(admitted)
		leave(nextJoin)
	end
	-- The 4 stalled requests still occupy their slots after expiry. Both overflow groups are bounded too.
	local blocked = {}
	for i = 1, 4 do
		local candidate = join(100 + i, "blocked" .. i)
		candidate.peer.hold = true
		table.insert(blocked, candidate.peer)
	end
	advance(0.01)
	advance(0.26)
	holdGroups = true
	local a = join(105, "a")
	advance(0.01)
	local b = join(106, "b")
	advance(0.01)
	local excess = join(107, "excess")
	advance(0.01)
	assert(#heldGroups == 2 and not excess.peer.Parent and a.peer.Parent and b.peer.Parent)
	advance(0.26)
	assert(not a.peer.Parent and not b.peer.Parent)
	for _, thread in ipairs(heldGroups) do assert(coroutine.resume(thread)) end
	for _, peer in ipairs(blocked) do assert(coroutine.resume(peer.waiting)) end
	expectPlayers(10, 12, 11)
	holdGroups = false
	advance(1.01)
	local recovered = join(108, "recovered")
	advance(0.01)
	assert(recovered.peer.confirmed)
	leave(recovered)
	leave(existing)
	leave(fast)
	leave(retry)
	advance(2)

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
	advance(1)
	assert(#checks == count, "checked again within 2 seconds")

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
		advance(2)
		expectPlayers(1, 1, 2)
	end
	assert(#checks == count + 6, "a failure stopped the checks")

	-- only the named ticket's client goes, though another shares its user id
	respond = function() return "OK\nold-1\nunknown" end
	advance(2)
	expectPlayers(1, 2)
	assert(present[1] == second, "removed the wrong client")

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
	local erin = join(5, "erin")
	erin.peer:CloseConnection()
	local quiet = #checks
	advance(30)
	assert(#checks == quiet, "asked about nobody")

	-- a request never holds more than the Site accepts
	for i = 1, 230 do join(1000 + i, "t" .. i) end
	advance(1)
	advance(15)
	assert(#sentTickets(checks[#checks - 1]) == 200 and #sentTickets(checks[#checks]) == 30, "missing second batch")
	respond = function() error "outage" end
	advance(26)
	expectPlayers()

	for _, line in ipairs(printed) do
		for _, ticket in ipairs { "old-1", "new_1", "bob", "dave", "erin" } do
			assert(not line:find(ticket, 1, true), "a ticket was logged: " .. line)
		end
	end
end

-- the host script follows
