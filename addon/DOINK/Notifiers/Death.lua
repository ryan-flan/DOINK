local ADDON, ns = ...

-- PLAYER_DEAD doesn't say what killed you, and the combat log is protected
-- in the Forever client (see CLAUDE.md beta facts). What Forever does have is
-- retail's death recap: DeathRecap_GetEvents() returns the last hits before
-- a death, each with the attacker's name (verified 2026-10-02: ten
-- "Clattering Scorpid" entries after a real death). Environmental deaths
-- (falling, drowning, lava...) carry environmentalType instead of a source.

local RECAP_RETRY = 0.5 -- seconds; one retry if the recap is still empty at PLAYER_DEAD
-- A hunter's saved file (2026-10-03) held two deaths one second apart with
-- the same killer: PLAYER_DEAD fires for feign death too on this client,
-- and a feign followed by the real death announced twice. Feign death is
-- never a death, and nobody dies twice within ten seconds.
local DEATH_COOLDOWN = 10
local lastDeath = -math.huge
local retryPending = false

local function Location()
  local subzone = GetSubZoneText()
  return GetZoneText(), subzone ~= "" and subzone or ns.Json.null
end

local function Show(v)
  if v == nil then return "nil" end
  if ns.IsSecret(v) then return "<secret>" end
  return tostring(v)
end

-- /doink debug prints the whole recap, newest first: the evidence for
-- odd killers (issue #12: the player named as their own killer).
local function DumpRecap(entries)
  ns:Debug("death recap: %d entries, newest first", #entries)
  for i, item in ipairs(entries) do
    local e = item.e
    ns:Debug("  %d. #%d ts=%s source=%s spell=%s amount=%s env=%s", i, item.i,
      Show(e.timestamp), Show(e.sourceName), Show(e.spellName), Show(e.amount), Show(e.environmentalType))
  end
end

-- "Flano", "Flano Wren" or either with "-Realm": the recap sometimes
-- credits a hit to the player (issue #12, cause unknown).
local function IsPlayer(source)
  local p = ns.player
  if not p then return false end
  local base = source:gsub("%-.*$", "")
  return base == p.name or (p.surname ~= nil and base == p.name .. " " .. p.surname)
end

-- The recap's entries, newest first: by timestamp when the client stamps
-- them, otherwise in reverse list order. Returns killer, environment,
-- found. environment is the newest entry's environmentalType upper-cased
-- (FALLING, DROWNING, FATIGUE, FIRE, LAVA, SLIME), so chat and Discord
-- can word those deaths themselves. killer is the newest attacker that
-- isn't the player (nil if every hit was credited to the player). found
-- is false while the recap is empty.
local function Cause()
  if not (DeathRecap_HasEvents and DeathRecap_GetEvents) then return nil end
  if not DeathRecap_HasEvents() then return nil end
  local events = DeathRecap_GetEvents()
  if type(events) ~= "table" or #events == 0 then return nil end
  local entries = {}
  for i, e in ipairs(events) do entries[i] = { i = i, e = e } end
  -- Secret values (a death during a boss encounter) can't be compared or
  -- formatted: treat them as absent.
  local function Plain(v) if not ns.IsSecret(v) then return v end end
  table.sort(entries, function(a, b)
    local ta, tb = tonumber(Plain(a.e.timestamp)) or 0, tonumber(Plain(b.e.timestamp)) or 0
    if ta ~= tb then return ta > tb end
    return a.i > b.i
  end)
  if DOINKDB.debug then pcall(DumpRecap, entries) end

  local environment = Plain(entries[1].e.environmentalType)
  if environment then
    return nil, string.upper(tostring(environment)), true
  end
  for _, item in ipairs(entries) do
    local source = Plain(item.e.sourceName)
    if type(source) == "string" and source ~= "" and not IsPlayer(source) then
      return source, nil, true
    end
  end
  return nil, nil, true
end

local function EmitDeath(killer, environment)
  retryPending = false
  lastDeath = GetTime()
  local zone, subzone = Location()
  ns:Emit("death", { zone = zone, subzone = subzone, killer = killer or ns.Json.null,
                     environment = environment or ns.Json.null })
end

ns.Notifiers.Death = {
  type = "death",
  events = { "PLAYER_DEAD" },

  OnEvent = function(event)
    if UnitIsFeignDeath and UnitIsFeignDeath("player") then
      ns:Debug("death: feign death, ignored")
      return
    end
    -- skip_instances, like wins_only, means "ignored": neither recorded for
    -- Discord nor announced in chat. IsInInstance's second value is "none"
    -- in the open world, else party/raid/pvp/arena/scenario.
    if ns:GetOption("death", "skip_instances") and IsInInstance then
      local _, kind = IsInInstance()
      if kind and kind ~= "none" then
        ns:Debug("death: in an instance (%s), skip_instances on, ignored", tostring(kind))
        return
      end
    end
    if retryPending or GetTime() - lastDeath < DEATH_COOLDOWN then
      ns:Debug("death: duplicate PLAYER_DEAD within %ds, ignored", DEATH_COOLDOWN)
      return
    end
    local killer, environment, found = Cause()
    if found or not (DeathRecap_HasEvents and C_Timer) then
      return EmitDeath(killer, environment)
    end
    -- The recap may land a moment after PLAYER_DEAD; give it one chance.
    retryPending = true
    C_Timer.After(RECAP_RETRY, function() EmitDeath(Cause()) end)
  end,

  Test = function()
    local zone, subzone = Location()
    return { zone = zone, subzone = subzone, killer = "Hogger", environment = ns.Json.null }
  end,
}
