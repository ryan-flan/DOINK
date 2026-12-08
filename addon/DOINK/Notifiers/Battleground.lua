local ADDON, ns = ...

-- Battleground results. GetBattlefieldWinner() returns the winning faction
-- (0 = Horde, 1 = Alliance) once a match is over, and nil before. It is
-- polled on the events that fire around the end of a match; `recorded`
-- makes it one result per visit, reset when you leave the instance.
--
-- The result carries this character's row of the end-of-match scoreboard:
-- killing blows, honorable kills, deaths, honor, damage and healing, and
-- where the damage, healing, honor and killing blows rank on their own
-- team. It
-- is read the way Blizzard's results screen reads it after
-- PVP_MATCH_COMPLETE (C_PvP.GetScoreInfoByPlayerGuid, Blizzard_PVPMatch).
-- The scores are secret while PvP match addon restrictions are in effect
-- (SecretInActivePvPMatch in the Forever 1.60.1 API docs). If they can't
-- be read when the winner is known, the result waits for
-- UPDATE_BATTLEFIELD_SCORE or SCORE_WAIT seconds, SCORE_TRIES times, and
-- then goes with `score` null, never not at all: leaving the battleground
-- sends it at once. `team` and `rank` are null when any teammate's row
-- can't be read.

local recorded = false
local pending -- the result waiting for a readable scoreboard

local SCORE_WAIT = 2
local SCORE_TRIES = 3

-- the event's name -> PVPScoreInfo's field
local FIELDS = {
  killing_blows = "killingBlows",
  honorable_kills = "honorableKills",
  deaths = "deaths",
  honor = "honorGained",
  damage = "damageDone",
  healing = "healingDone",
}
local RANKED = { "damage", "healing", "honor", "killing_blows" }

-- nil for a secret value or a non-number
local function Number(v)
  if ns.IsSecret(v) or type(v) ~= "number" then return nil end
  return v
end

local function Row(info)
  if type(info) ~= "table" then return nil end
  local row = {}
  for key, field in pairs(FIELDS) do
    row[key] = Number(info[field])
    if row[key] == nil then return nil end
  end
  return row
end

-- Rank on the team: 1 + how many teammates had more. Ties share a rank.
-- nil when any teammate's row can't be read.
local function Team(mine, myFaction)
  if not (GetNumBattlefieldScores and C_PvP.GetScoreInfo) then return nil end
  local ok, count = pcall(GetNumBattlefieldScores)
  count = ok and Number(count)
  if not count or count < 1 then return nil end
  local size, rank = 0, {}
  for _, key in ipairs(RANKED) do rank[key] = 1 end
  for i = 1, count do
    local got, info = pcall(C_PvP.GetScoreInfo, i)
    if not got or type(info) ~= "table" then return nil end
    local faction = Number(info.faction)
    if faction == nil then return nil end
    if faction == myFaction then
      local row = Row(info)
      if not row then return nil end
      size = size + 1
      for _, key in ipairs(RANKED) do
        if row[key] > mine[key] then rank[key] = rank[key] + 1 end
      end
    end
  end
  if size == 0 then return nil end
  return size, rank
end

-- This character's scoreboard row, or nil when the game won't say (yet).
local function Score(myFaction)
  local guid = UnitGUID("player")
  if ns.IsSecret(guid) or type(guid) ~= "string" then return nil end
  local ok, info = pcall(C_PvP.GetScoreInfoByPlayerGuid, guid)
  local mine = ok and Row(info)
  if not mine then return nil end
  local size, rank = Team(mine, myFaction)
  mine.team = size or ns.Json.null
  mine.rank = rank or ns.Json.null
  return mine
end

local function Send(result, score)
  ns:Emit("battleground", { name = result.name, won = result.won, score = score or ns.Json.null })
end

local function Flush()
  local result = pending
  pending = nil
  if result then Send(result, Score(result.faction)) end
end

local function Wait(result, tries)
  if RequestBattlefieldScoreData then pcall(RequestBattlefieldScoreData) end
  C_Timer.After(SCORE_WAIT, function()
    if pending ~= result then return end -- sent already
    local score = Score(result.faction)
    if score or tries >= SCORE_TRIES then
      pending = nil
      Send(result, score)
    else
      Wait(result, tries + 1)
    end
  end)
end

ns.Notifiers.Battleground = {
  type = "battleground",
  events = { "UPDATE_BATTLEFIELD_STATUS", "PVP_MATCH_COMPLETE", "PLAYER_ENTERING_WORLD",
    "UPDATE_BATTLEFIELD_SCORE" },

  OnEvent = function(event)
    local _, kind = IsInInstance()
    if kind ~= "pvp" then
      Flush() -- left before the scoreboard could be read: send it without
      recorded = false
      return
    end
    if pending then
      if event == "UPDATE_BATTLEFIELD_SCORE" and Score(pending.faction) then Flush() end
      return
    end
    if recorded or type(GetBattlefieldWinner) ~= "function" then return end
    local winner = GetBattlefieldWinner()
    if winner ~= 0 and winner ~= 1 then return end

    local mine = UnitFactionGroup("player") == "Horde" and 0 or 1
    recorded = true
    local won = winner == mine
    -- wins_only means "losses are ignored": neither recorded for Discord
    -- nor announced in chat. It is not a Discord-only filter.
    if not won and ns:GetOption("battleground", "wins_only") then return end
    local result = { name = (GetInstanceInfo()) or GetZoneText(), won = won, faction = mine }
    -- A client without the scoreboard API sends the result as before.
    if not (C_PvP and C_PvP.GetScoreInfoByPlayerGuid) then return Send(result, nil) end
    local score = Score(mine)
    if score or not C_Timer then return Send(result, score) end
    pending = result
    Wait(result, 1)
  end,

  Test = function()
    return { name = "Warsong Gulch", won = true, score = { killing_blows = 6, honorable_kills = 31,
      deaths = 2, honor = 412, damage = 48210, healing = 2104, team = 10,
      rank = { damage = 2, healing = 7, honor = 3, killing_blows = 1 } } }
  end,
}
