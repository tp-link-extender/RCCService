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

-- Require a rebuilt RCC. Strict filtering and the native Player gate must be active before opening the socket.
NetworkServer:RequireMercuryAdmission()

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

local approved = setmetatable({}, {__mode = "k"})
local checking = setmetatable({}, {__mode = "k"})
local admittedPlayers = {}
local nextPlayerCheck = 0

-- Parenting may happen in the approval call or later, when initial replication finishes.
Players.PlayerAdded:connect(function(player)
	local session = approved[player]
	if not session then rejectPlayer(player) return end
	approved[player] = nil
	table.insert(admittedPlayers, { player = player, ticket = session, expires = tick() + 25 })
	openProfile(player, session)
end)
Players.PlayerRemoving:connect(function(player)
	approved[player] = nil
	for i = #admittedPlayers, 1, -1 do
		if admittedPlayers[i].player == player then table.remove(admittedPlayers, i) end
	end
end)

-- Count a request until the HTTP coroutine returns, even when the peer has already timed out.
local direct, grouped = 0, 0
local failures, retryAt = 0, 0
-- Emit aggregate timings with no account or ticket data.
local pendingChecks, peakChecks, timedOut, admitted, busy = 0, 0, 0, 0, 0
local lastFrame, reportAt = tick(), tick() + 30
local maxGap, maxWait = 0, 0
local function measureHeartbeat()
	local now = tick()
	maxGap = math.max(maxGap, now - lastFrame)
	lastFrame = now
	if now < reportAt then return end
	reportAt = now + 30
	if peakChecks > 0 or direct + grouped > 0 or maxGap > 0.25 then
		print(string.format("[Orbiter][RCC] joins=%d timeouts=%d busy=%d pending=%d peak=%d http=%d maxWaitMs=%d maxGapMs=%d",
			admitted, timedOut, busy, pendingChecks, peakChecks, direct + grouped, maxWait * 1000, maxGap * 1000))
	end
	admitted, timedOut, busy, peakChecks, maxWait, maxGap = 0, 0, 0, pendingChecks, 0, 0
end
local function finishCheck(peer, entry, accepted)
	if checking[peer] ~= entry then return end
	checking[peer] = true
	pendingChecks = pendingChecks - 1
	maxWait = math.max(maxWait, tick() - entry.started)
	if accepted then
		admitted = admitted + 1
		failures = 0
		retryAt = 0
		return
	end
	if tick() >= entry.deadline then
		timedOut = timedOut + 1
		failures = failures + 1
		if failures >= 4 then
			retryAt = tick() + 1
			failures = 0
		end
	end
	approved[entry.player] = nil
	pcall(function() peer:CloseConnection() end)
end

local function publish(entry, session)
	local peer, player = entry.peer, entry.player
	if checking[peer] ~= entry or tick() >= entry.deadline then return false end
	if not session or #session > 64 or peer.Parent ~= NetworkServer or peer:GetMercuryPendingPlayer() ~= player then return false end
	local id, name = entry.id, entry.name
	if player.UserId ~= id or player.Name ~= name or peer.Port ~= entry.port then return false end
	approved[player] = session
	return peer:ApproveMercuryPlayer(id, name)
end

local function decide(entry, session)
	local ok, allowed = pcall(publish, entry, session)
	finishCheck(entry.peer, entry, ok and allowed)
	return ok and allowed
end

local function post(url, body)
	return game:HttpPostAsync(url, body, "text/plain")
end

local function directCheck(entry)
	direct = direct + 1
	coroutine.wrap(function()
		local url = "_VALIDATE_JOIN_URL?port=" .. entry.port .. "&userId=" .. entry.id .. "&username=" .. urlEncode(entry.name)
		local ok, response = ypcall(function() return post(url, "x") end)
		local session = ok and type(response) == "string" and string.match(response, "^OK ([%w_%-]+)$")
		if decide(entry, session) then
			ypcall(function() post(url .. "&action=confirm", session) end)
		end
		direct = direct - 1
	end)()
end

-- Keep 2 independent HTTP slots for additional joins. Never wait behind an earlier group.
local function checkGroup(entries)
	grouped = grouped + 1
	coroutine.wrap(function()
		local lines, sessions, receipts = {}, {}, {}
		for i, entry in ipairs(entries) do
			lines[i] = entry.port .. " " .. entry.id .. " " .. urlEncode(entry.name)
		end
		local ok, response = ypcall(function() return post("_VALIDATE_JOIN_URL?action=batch", table.concat(lines, "\n")) end)
		if ok and type(response) == "string" and response:sub(1, 3) == "OK\n" then
			for index, session in string.gmatch(response, "\n(%d+) ([%w_%-]+)") do
				sessions[tonumber(index)] = session
			end
		end
		for i, entry in ipairs(entries) do
			if decide(entry, sessions[i]) then table.insert(receipts, lines[i] .. " " .. sessions[i]) end
		end
		if #receipts > 0 then
			ypcall(function() post("_VALIDATE_JOIN_URL?action=receipts", table.concat(receipts, "\n")) end)
		end
		grouped = grouped - 1
	end)()
end

RunService.Heartbeat:connect(function()
	measureHeartbeat()
	local overflow = {}
	for _, peer in ipairs(NetworkServer:GetChildren()) do
		local entry = checking[peer]
		if not entry then
			local player = peer:GetMercuryPendingPlayer()
			if player then
				local now = tick()
				pendingChecks = pendingChecks + 1
				peakChecks = math.max(peakChecks, pendingChecks)
				entry = {peer = peer, player = player, id = player.UserId, name = player.Name, port = peer.Port, started = now, deadline = now + 0.25}
				checking[peer] = entry
				if hostServerTicket == "" or peer.MachineAddress ~= "127.0.0.1" then
					finishCheck(peer, entry, false)
				elseif direct < 4 and tick() >= retryAt then
					directCheck(entry)
				elseif grouped < 2 and #overflow < 256 then
					table.insert(overflow, entry)
				else
					busy = busy + 1
					finishCheck(peer, entry, false)
				end
			end
		elseif entry ~= true and tick() >= entry.deadline then
			finishCheck(peer, entry, false)
		end
	end
	if #overflow > 0 then checkGroup(overflow) end
end)

local function checkAdmittedPlayers()
	local now = tick()
	if #admittedPlayers == 0 or now < nextPlayerCheck then return end
	nextPlayerCheck = now + 2
	local removed = {}
	for first = 1, #admittedPlayers, 200 do
		local tickets = {}
		local last = math.min(first + 199, #admittedPlayers)
		for i = first, last do table.insert(tickets, '"' .. admittedPlayers[i].ticket .. '"') end
		local ok, response = pcall(function()
			return game:HttpPost("_CHECK_PLAYERS_URL", "[" .. table.concat(tickets, ",") .. "]", true, "application/json")
		end)
		local answer = ok and type(response) == "string" and string.match(response .. "\n", "^OK\n(.*)$")
		local denied = {}
		if answer then
			for session in string.gmatch(answer, "[^\n]+") do denied[session] = true end
		end
		for i = first, last do
			local entry = admittedPlayers[i]
			if denied[entry.ticket] or now >= entry.expires then
				table.insert(removed, entry.player)
			elseif answer then
				entry.expires = now + 25
			end
		end
	end
	for _, player in ipairs(removed) do rejectPlayer(player) end
end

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
