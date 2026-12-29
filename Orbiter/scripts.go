package main

const (
	// Lua that runs inside the RCC and Studio processes. The placeholders are filled in by the Orbiter

	// hostEpilogue is prepended to every host script sent to RCC. IMPORTANT: OpenJobEx script environments on this RCC build don't pump a scheduler - wait() and delay() never resume - so all reporting here is synchronous at script start, or fires off of engine events once RunService:Run() pumps the heartbeat in the rest of the script
	hostEpilogue = `print "[Orbiter][RCC]: Reporting to the Orbiter..."
local Players = game:GetService "Players"

pcall(function()
	game:HttpPost("_PING_URL", "Loaded", true, "text/json")
end)

Players.PlayerAdded:connect(function(player)
	pcall(function()
		game:HttpPost("_PING_URL", "PlayerAdded\n" .. tostring(player.userId), true, "text/json")
		print(("[Orbiter][RCC]: Player %d added and reported"):format(player.userId))
	end)
end)

Players.PlayerRemoving:connect(function(player)
	pcall(function()
		game:HttpPost("_PING_URL", "PlayersLeft\n" .. tostring(player.userId), true, "text/json")
		print(("[Orbiter][RCC]: Player %d left and reported"):format(player.userId))
	end)
end)`

	// rccHostScript is the RCC-safe host script. IMPORTANT: OpenJobEx script environments don't pump a scheduler on this RCC build - wait() and delay() never resume - so this is entirely inline (see gameserver.txt) and ends with RunService:Run(), which takes over the script forever while pumping everything else (including the reporting code the epilogue prepends)
	rccHostScript = `print "[Orbiter][RCC]: Starting hosted gameserver..."

local ScriptContext = game:GetService("ScriptContext")
local NetworkServer = game:GetService("NetworkServer")
local Players = game:GetService("Players")
local Visit = game:GetService("Visit")
local RunService = game:GetService("RunService")

pcall(function() settings().Network.UseInstancePacketCache = true end)
pcall(function() settings().Network.UsePhysicsPacketCache = true end)
settings()["Task Scheduler"].PriorityMethod = Enum.PriorityMethod.AccumulatedError
settings().Network.PhysicsSend = Enum.PhysicsSendMethod.TopNErrors
settings().Network.ExperimentalPhysicsEnabled = true
pcall(function() settings().Diagnostics:LegacyScriptMode() end)
pcall(function() settings().Diagnostics.LuaRamLimit = 0 end)

ScriptContext.ScriptsDisabled = true

local url = "https://_BASE_URL"

-- LogService uses this URL to check console permissions on the Site.
game:GetService("ContentProvider"):SetBaseUrl(url)
pcall(function() game:SetPlaceID(_PLACE_ID, false) end)
if _PLACE_ID > 0 then
	game:SetUniverseId(_PLACE_ID)
	game:GetService("DataStoreService"):SetPersistenceToken(_PERSISTENCE_TOKEN)
end
pcall(function() game:GetService("ChangeHistoryService"):SetEnabled(false) end)

pcall(function() Players:SetAbuseReportUrl(url .. "/AbuseReport/InGameChatHandler.ashx") end)
pcall(function() ScriptInformationProvider = game:GetService("ScriptInformationProvider"); ScriptInformationProvider:SetAssetUrl(url .. "/asset/") end)
pcall(function() game:GetService("BadgeService"):SetPlaceId(_PLACE_ID) end)
pcall(function() game:GetService("BadgeService"):SetIsBadgeLegalUrl("") end)
pcall(function() InsertService:SetBaseSetsUrl(url .. "/Game/Tools/InsertAsset.ashx?nsets=10&type=base") end)
pcall(function() InsertService:SetUserSetsUrl(url .. "/Game/Tools/InsertAsset.ashx?nsets=20&type=user&userid=%d") end)
pcall(function() InsertService:SetCollectionUrl(url .. "/Game/Tools/InsertAsset.ashx?sid=%d") end)
pcall(function() InsertService:SetAssetUrl(url .. "/asset?id=%d") end)
pcall(function() InsertService:SetAssetVersionUrl(url .. "/asset?assetversionid=%d") end)

if _MAP_LOCATION ~= "" then
	print "[Orbiter][RCC]: loading map..."
	game:Load(_MAP_LOCATION)
	print "[Orbiter][RCC]: map loaded"
end

local hostServerTicket = _SERVER_TICKET
local function urlEncode(value)
	return (tostring(value):gsub("[^%w_%.%-~]", function(char)
		return string.format("%%%02X", string.byte(char))
	end))
end

local function rejectPlayer(player)
	pcall(function() player:Kick("Invalid join ticket") end)
	pcall(function() player:Destroy() end)
	pcall(function() player:Remove() end)
	pcall(function() player.Parent = nil end)
end

local function validateJoin(player, ticket, username)
	if _PLACE_ID == 0 then
		return true
	end

	if hostServerTicket == "" then
		return false
	end

	local validateUrl = "_VALIDATE_JOIN_URL?ticket=" .. urlEncode(ticket) .. "&userId=" .. tostring(player.userId) .. "&username=" .. urlEncode(username)
	local ok, response = pcall(function()
		return game:HttpPost(validateUrl, "x", true, "text/plain")
	end)

	return ok and response == "OK"
end

-- RCC's OpenJobEx script uses Heartbeat for scheduling. Only validated
-- players get a profile. The native URL is a printf format string, so the
-- only percent directive must be the engine's numeric user ID.
local profileRoot = "_PROFILE_ROOT"
local profileMarker = "_PROFILE_MARKER"
local profiles = {}
local function openProfile(player, ticket)
	if _PLACE_ID <= 0 or player.UserId <= 0 or player.Parent ~= Players then return end
	local path = profileRoot .. "persistence/profile?placeId=_PLACE_ID&userId=%d&ticket=" .. ticket .. "&sequence="
	local ok = pcall(function()
		Players:SetLoadDataUrl(path .. "0")
		player:LoadData()
	end)
	if ok then
		profiles[player] = {path = path, sequence = 0, deadline = tick() + 30, nextSave = tick() + 60}
	else
		print("[Orbiter][RCC]: Could not start player data load")
	end
end

local function saveProfile(player, entry, final)
	if not player.DataReady or not player:LoadBoolean(profileMarker) then return end
	entry.sequence = entry.sequence + 1
	local ok = pcall(function()
		Players:SetSaveDataUrl(entry.path .. entry.sequence .. (final and "&final=1" or ""))
		player:SaveData()
	end)
	if not ok then print("[Orbiter][RCC]: Could not queue player data save") end
end

local function finishProfile(player)
	local entry = profiles[player]
	profiles[player] = nil
	if entry then saveProfile(player, entry, true) end
end
Players.PlayerRemoving:connect(finishProfile)

local nextProfileCheck = 0
local polling = false
RunService.Heartbeat:connect(function()
	local now = tick()
	if not next(profiles) or now < nextProfileCheck then return end
	nextProfileCheck = now + 1
	for player, entry in pairs(profiles) do
		if entry.flushAt and now >= entry.flushAt then
			finishProfile(player)
		elseif (player.DataReady and not player:LoadBoolean(profileMarker))
			or (not player.DataReady and now >= entry.deadline) then
			profiles[player] = nil
			print("[Orbiter][RCC]: Player data unavailable, saving disabled")
		elseif now >= entry.nextSave then
			entry.nextSave = now + 60
			saveProfile(player, entry, false)
		end
	end
	if polling or not next(profiles) then return end
	polling = true
	local ok, status = ypcall(function()
		return game:HttpGetAsync(profileRoot .. "profiles/status?placeId=_PLACE_ID", true)
	end)
	polling = false
	if ok and status == "flush" then
		for player, entry in pairs(profiles) do
			entry.flushAt = tick() + 0.25
			pcall(function() player:Kick() end)
		end
	end
end)

local pendingJoins = {}

-- the players let in with a join ticket, matched by ticket as 2 clients of one user share its id
local admittedPlayers = {}
local nextPlayerCheck = 0

local function forgetPlayer(list, player)
	for i = #list, 1, -1 do
		if list[i].player == player then
			table.remove(list, i)
		end
	end
end

local function queueJoinCheck(player)
	print("Player " .. player.userId .. " added")
	table.insert(pendingJoins, { player = player, deadline = os.time() + 10 })
end

local function processJoinChecks()
	for i = #pendingJoins, 1, -1 do
		local entry = pendingJoins[i]
		local player = entry.player

		if not player or player.Parent == nil then
			table.remove(pendingJoins, i)
		else
			local appearance = player.CharacterAppearance
			local ticket = type(appearance) == "string" and string.match(appearance, "[?&]joinTicket=([^&#]+)")

			if ticket and ticket ~= "" then
				table.remove(pendingJoins, i)
				local username = player.Name
				if validateJoin(player, ticket, username) then
					-- a malformed ticket would have every check refused, and would need escaping in JSON
					if #ticket <= 64 and not string.find(ticket, "[^%w_%-]") then
						table.insert(admittedPlayers, { player = player, ticket = ticket })
						openProfile(player, ticket)
					end
				else
					print("[Orbiter][RCC]: rejected join for user " .. tostring(player.userId))
					rejectPlayer(player)
				end
			elseif os.time() > entry.deadline then
				table.remove(pendingJoins, i)
				print("[Orbiter][RCC]: rejected join without a ticket for user " .. tostring(player.userId))
				rejectPlayer(player)
			end
		end
	end
end

-- removes the admitted players who may no longer be here, such as those banned since they joined. If anything fails then nobody is removed, and the next check tries again
local function checkAdmittedPlayers()
	local now = os.time()
	if #admittedPlayers == 0 or now < nextPlayerCheck then
		return
	end
	nextPlayerCheck = now + 15

	local tickets = {}
	for i = 1, math.min(#admittedPlayers, 200) do
		tickets[i] = '"' .. admittedPlayers[i].ticket .. '"'
	end

	local ok, response = pcall(function()
		return game:HttpPost("_CHECK_PLAYERS_URL", "[" .. table.concat(tickets, ",") .. "]", true, "application/json")
	end)
	if not ok or type(response) ~= "string" then
		return
	end

	local answer = string.match(response .. "\n", "^OK\n(.*)$")
	if not answer then
		return
	end

	local toRemove = {}
	for ticket in string.gmatch(answer, "[^\n]+") do
		toRemove[ticket] = true
	end

	-- listed first, as removing a player changes admittedPlayers
	local removed = {}
	for _, entry in ipairs(admittedPlayers) do
		if toRemove[entry.ticket] then
			table.insert(removed, entry.player)
		end
	end

	for _, player in ipairs(removed) do
		print("[Orbiter][RCC]: removed user " .. tostring(player.userId) .. ", who may no longer play here")
		rejectPlayer(player)
	end
end

Players.PlayerAdded:connect(queueJoinCheck)
Players.PlayerRemoving:connect(function(player)
	forgetPlayer(pendingJoins, player)
	forgetPlayer(admittedPlayers, player)
	print("Player " .. player.userId .. " leaving")
end)

RunService.Heartbeat:connect(processJoinChecks)
RunService.Heartbeat:connect(checkAdmittedPlayers)

local function admittedTicket(player)
	if player.Parent ~= Players then return nil end
	for _, entry in ipairs(admittedPlayers) do
		if entry.player == player then return entry.ticket end
	end
end

local function startFriends()
	local players = game:GetService("Players")
	local http = game:GetService("HttpService")
	local remote = Instance.new("RemoteFunction")
	remote.Name = "MercuryFriends"
	remote.RobloxLocked = true
	local busy, nextRead, nextWrite = {}, {}, {}
	local actions = { sync=true, send=true, accept=true, decline=true, cancel=true, unfriend=true }
	players.PlayerRemoving:connect(function(player)
		busy[player], nextRead[player], nextWrite[player] = nil, nil, nil
	end)

	-- The engine supplies the caller. Never accept an actor id or a ticket from the client.
	remote.OnServerInvoke = function(player, proof, action, target, version)
		if type(action) ~= "string" or not actions[action] or type(proof) ~= "string" or #proof ~= 43
			or type(version) ~= "string" or #version > 64 or type(target) ~= "string" or #target > 21 then
			return "denied"
		end
		local ticket = admittedTicket(player)
		if not ticket then return "waiting" end
		local other = "-"
		if action ~= "sync" then
			local peer = players:FindFirstChild(target)
			if not peer or peer == player then return "stale" end
			other = admittedTicket(peer)
			if not other then return "stale" end
		end
		local cooldown = action == "sync" and nextRead or nextWrite
		local now = tick()
		if busy[player] or now < (cooldown[player] or 0) then return "busy" end
		cooldown[player] = now + (action == "sync" and 1 or 0.75)
		busy[player] = true
		local ok, response = ypcall(function()
			local body = http:JSONEncode({
				placeId = _PLACE_ID, serverTicket = hostServerTicket, ticket = ticket, proof = proof,
				target = other, action = action, version = version
			})
			return game:HttpPostAsync(url .. "/api/game/friends", body, "application/json")
		end)
		busy[player] = nil
		-- HTTP errors and request data must never be relayed to a player.
		if not ok or type(response) ~= "string" or admittedTicket(player) ~= ticket then return "offline" end
		if response == "ok" or response == "full" or response == "stale" or response == "busy"
			or (action == "sync" and string.sub(response, 1, 3) == "ok\n") then
			return response
		end
		return "offline"
	end
	remote.Parent = game:GetService("RobloxReplicatedStorage")
end

if _PLACE_ID > 0 and hostServerTicket ~= "" and not pcall(startFriends) then
	print("[Orbiter][RCC]: Friend service unavailable")
end

NetworkServer:Start(_SERVER_PORT)
print "[Orbiter][RCC]: network server started"
_PRESENCE_PING

-- report to the Orbiter right away; anything below this line runs forever once RunService:Run() takes over, and nothing past the end of the script ever executes
pcall(function() game:HttpPost("_HOSTPING_URL", "Ready", true, "text/json") end)

-- periodic engine liveness reports, once every ~600 heartbeats into an integer
local heartbeat_count = 0
RunService.Heartbeat:connect(function()
	heartbeat_count = heartbeat_count + 1
	if heartbeat_count % 600 == 0 then
		pcall(function() game:HttpPost("_HOSTPING_URL", "Heartbeat", true, "text/json") end)
	end
end)

-- inactivity report (like Studio's host.lua: 5 minutes after the last player leaves, including the initial grace period before anyone joins). game:Shutdown() doesn't exist in RCC jobs, so the Orbiter closes the job on receiving this
local lastActive = os.time()
local hasReportedUnused = false
local RCCPlayers = game:GetService("Players")

RCCPlayers.PlayerAdded:connect(function()
	lastActive = os.time()
end)

RCCPlayers.PlayerRemoving:connect(function()
	lastActive = os.time()
end)

RunService.Heartbeat:connect(function()
	if not hasReportedUnused and #RCCPlayers:GetPlayers() == 0 and os.time() - lastActive > 300 then
		hasReportedUnused = true
		print "[Orbiter][RCC]: server empty for 5 minutes, requesting shutdown"
		pcall(function() game:HttpPost("_HOSTPING_URL", "Unoccupied", true, "text/json") end)
	end
end)

ScriptContext:SetTimeout(10)
ScriptContext.ScriptsDisabled = false

game:GetService("RunService"):Run()`
)
