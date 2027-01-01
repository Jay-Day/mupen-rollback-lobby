Building on Windows:

MSYS2 UCRT64

pacman -S mingw-w64-ucrt-x86_64-go

echo 'export GOROOT=/ucrt64/lib/go' >> ~/.bash_profile
echo 'export PATH="/ucrt64/bin:$PATH"' >> ~/.bash_profile
source ~/.bash_profile

Then finally ./build.sh

## ICE configuration

The lobby WebSocket relays ICE signaling only; game traffic remains directly
peer-to-peer. By default the server advertises `216.128.157.98:3478` and no
TURN relay:

```text
lobby-server --stun-host 216.128.157.98 --stun-port 3478
```

TURN support is reserved for a future deployment and is disabled unless
`--turn-host` is set. The related options are `--turn-port`,
`--turn-username`, and `--turn-password`. Do not set them for a direct-only
deployment.

The existing UDP anchor options remain available for older clients, but
ICE-capable rollback-lobby clients do not use that anchor.

### Ping checks

Clients that say `pingCheck` in `HELLO` (the server answers `pingCheck` in
`HELLO_OK`) measure the real ping between two PCs over ICE before they
connect, instead of only the region estimate. ICE signals marked `probe`
travel outside any room, so the server relays them only between the two PCs
of a grant:

- a challenge or invite: from `CHALLENGE_SEND` until it ends, plus 5 seconds.
  An invite from someone who's playing gets none, and a player added to a match
  loses theirs: the game has their connection.
  `CHALLENGE_SENT` and `CHALLENGE_INCOMING` carry `pingPeerUserId`, the id to
  probe.
- `PING_CHECK_REQUEST` for a room the requester could join (its password
  included): the requester and the room's host, for 15 seconds.
  `PING_CHECK_REPLY` answers it, and the host gets `PING_CHECK_INCOMING`.

`PING_CHECK_END` tells both PCs when a grant is over; a disconnect ends its
grants at once. Probes are routed by the id each side already knows the other
by, which may be a local player's, so nobody learns which accounts share a
PC. A `ROOM_JOIN` from such a client is held to the room's maximum ping only
when it says `pingMeasured`: an estimate alone never turns anyone away. Older
clients are held to the `pingMs` they send, as before.

Countries the region table doesn't list (most of Africa and the Middle East)
and addresses with no country get no region (`""`), so clients show no
estimate. Central America and the Caribbean count as `us-east`.

The country comes from the embedded country-level database
(`phuslu/iploc`); `geoOverrides` in lobby.json pins networks it places
wrongly (see [Runtime settings](#runtime-settings-lobbyjson)).

### Learned ping table

Besides the region table, clients can estimate a ping from what players
actually measured. Every field and message below is optional: a client that
sends none of it works as before.

- `HELLO_OK` carries `pingReports: true`. A client that holds a real measured
  ping to another PC (a ping check sample, or ICE up in a room or match) may
  then send `PING_REPORT` `{ "peerUserId": <id>, "rttMs": <1-2000> }`, at
  most once per peer every 10 minutes.
- The server files a report only when the two PCs (a local player counts as
  its owner's PC) are different PCs behind different public addresses, share
  a room or hold a ping check grant, and neither has asked to keep its
  country to itself (`anonymous`: a cell's count changing after a match
  would say where the opponent is). Anything else, and a report over the
  `pingReport` budget, is dropped without a reply. Two addresses give at
  most one sample every 6 hours (the first report wins; both ends report the
  same link). An IPv6 address counts as its /64 for both rules: PCs in one
  home have addresses of their own in the same /64, and privacy addresses
  change within it.
- A `ROOM_JOIN` that says `pingMeasured` (from a client with ping checks)
  files its `pingMs` to the room's host the same way, once the join
  succeeds, so clients from before `PING_REPORT` contribute too.
- Each sample is filed under the two PCs' places as the server sees them:
  the country code, or for `US`, `CA` and `MX` the country and region
  (`US:us-east`; just `US` without a region). Clients compute the same from
  presence's `country` and `region`. A PC with no country gives no sample.
- A pair of places (a cell) is published once it has at least 5 samples from
  at least 3 different PC pairs. It counts its newest 200 samples no older
  than 90 days; `n` is how many those are. Its `ms` is the median of the PC
  pairs' own medians, so a pair that plays often weighs no more than any
  other. When both PCs' last miles (below) were known, a sample also records
  its backbone, the round trip less both last miles (each counted as at most
  80 ms; never below 0). `backboneMs` is worked out from those samples the
  same way, once there are 5 of them from 3 different PC pairs, and left out
  before.
- A client whose `HELLO` says `pingTable: true` gets the table once, at
  login, after `HELLO_OK` and `GAME_RULESETS` and before `PRESENCE_FULL`:
  `PING_TABLE` `{ "cells": [ { "a": "BR", "b": "US:us-east", "ms": 142, "backboneMs": 118, "n": 37 }, ... ] }`.
  `a` <= `b`; a cell for two PCs in the same place has `a` == `b`. The
  server builds the table when someone asks for it and reuses it for up to a
  minute while new samples come in (up to an hour without any), so a new
  sample shows up within a minute.

Samples are kept in `pingstats.json` beside `bans.json` (`--ping-stats-path`
picks another file; an empty path keeps them in memory only), written every 5
minutes when they changed and at shutdown, through a temporary file so a
crash never leaves half of one. The file holds no addresses and no names: per
sample the two places, the round trip, the backbone, the time, and a short
tag (6 hex digits) made from the two addresses (IPv6 as its /64) with a
random salt, so that different PC pairs can be counted across restarts (the
salt is in the file too). The 6-hour limit per pair of addresses is kept in memory only. An
unreadable file is logged and left alone, and the server runs with an empty
table it doesn't save.

### Last mile

`HELLO_OK` `lastMileProbes` lists STUN endpoints (`host:port`, from
lobby.json, default `["stun.cloudflare.com:3478"]`; left out when the list is
empty). They are anycast, so the round trip to the nearest one approximates
the player's own access latency (fiber, DSL, Wi-Fi) wherever the opponent is.
Clients time them and send the result as `lastMile` (ms, 1-65535) in
`HEARTBEAT`, next to `pingToServer`. The server keeps it per user, copies it
to the PC's local players, and includes `lastMile` in presence wherever
`pingToServer` is (left out while 0). A `HEARTBEAT` without it keeps the last
value. Like `pingToServer`, later changes reach other players with the
player's next presence update; the first value a connection reports is sent
to everyone at once.


## Runtime settings (lobby.json)

Settings that may need changing between releases live in `lobby.json` in the
server's working directory (set `RMGK_CONFIG_PATH` to use another path). The
server checks the file every 2 seconds and applies edits without a restart. A
missing file or key uses the default:

```json
{
  "minClientVersion": "0.9.13b",
  "outdatedClientMessage": "",
  "liveReplayKeyframeSeconds": 30,
  "liveReplayKeyframeOnDemand": false,
  "quickMatchWarmupSeconds": 5,
  "allowRoomWiredOnly": true,
  "allowRoomMaxPing": true,
  "spectatorChatForPlayers": true,
  "rulesets": [],
  "hiddenRulesets": [],
  "matchIdleMinutes": 0,
  "roomIdleMinutes": 0,
  "matchMaxMinutes": 0,
  "idleWarningSeconds": 120,
  "connectAttempts": 5,
  "connectWindowSeconds": 60,
  "connectBanSeconds": 300,
  "maxConnectionsPerIP": 4,
  "roomCreateLimit": 5,
  "roomCreateWindowSeconds": 60,
  "roomJoinLimit": 15,
  "roomJoinWindowSeconds": 60,
  "matchStartLimit": 10,
  "matchStartWindowSeconds": 60,
  "spectateLimit": 10,
  "spectateWindowSeconds": 60,
  "roomUpdateLimit": 40,
  "roomUpdateWindowSeconds": 10,
  "lobbyUpdateLimit": 30,
  "lobbyUpdateWindowSeconds": 60,
  "pingReportLimit": 30,
  "pingReportWindowSeconds": 60,
  "abuseBanStrikes": 40,
  "abuseBanWindowSeconds": 600,
  "abuseBanSeconds": 3600,
  "abuseReportDays": 7,
  "roomListMinIntervalMs": 250,
  "adminLoginMaxFailures": 5,
  "adminLoginBanSeconds": 0,
  "blockAWS": true,
  "lastMileProbes": ["stun.cloudflare.com:3478"],
  "geoOverrides": []
}
```

| Key | Effect |
| --- | --- |
| `minClientVersion` | Oldest RMG-K release that may log in. `vdev-` builds are always allowed. Checked at login, so raising it doesn't disconnect anyone already online. |
| `outdatedClientMessage` | What rejected clients are told. Empty names the required version. |
| `liveReplayKeyframeSeconds` | 10-600. How often a live replay broadcaster uploads a savestate keyframe; late viewers start from the latest one. Shorter means less catch-up for them and more upload for the broadcaster. Sent in `MATCH_BEGIN`, so it applies from the next match. RMG-K builds that don't read it use 30. |
| `liveReplayKeyframeOnDemand` | `true` takes keyframes when viewers join instead of every `liveReplayKeyframeSeconds`. A viewer who joins when the cached keyframe is older than `liveReplayKeyframeSeconds` waits (up to 10 s) while the broadcaster takes a new one; everyone joining within the next `liveReplayKeyframeSeconds` gets that same keyframe. During a match's first `liveReplayKeyframeSeconds`, viewers replay from the start instead, which is no longer. Sent in `MATCH_BEGIN`, so turning it on or off applies from the next match; the age limit is read at each join. Broadcasters on RMG-K builds without it keep uploading on the timer. |
| `quickMatchWarmupSeconds` | 2-60. Pause between a quick match pairing and its start, for both clients to measure ping. |
| `allowRoomWiredOnly` | `false` takes away the "wired only" join limit, which turns away PCs on Wi-Fi or cellular: rooms let those players in, room lists and rooms show the limit unset, and a host who sets it gets a room without it. A room keeps the setting it had and applies it again when this is `true` again, unless its host changed the room's limits in between. A change applies at once, to open rooms too; nobody needs to rejoin. |
| `allowRoomMaxPing` | The same for the "max ping" join limit, which turns away players whose ping to the host is too high. Independent of `allowRoomWiredOnly`. |
| `spectatorChatForPlayers` | Whether a match's players share its live replay's spectator chat, reading the viewers' lines and answering them. `false` keeps them out whatever their clients say: the viewers chat among themselves, and a player's line to them goes nowhere. Players still see how many watch and who (`ROOM_LIST`, `BROADCAST_VIEWER_COUNT`). Someone watching a replay of another match is one of its viewers either way. Read for each line, so a change applies mid-match, except that turning it on leaves out some older clients (see below). |
| `rulesets` | Game settings presets ("rulesets" in the Game settings list) the lobby offers on top of the ones in the clients' game options packs, each for as long as you say. See [Rulesets](#rulesets). |
| `hiddenRulesets` | Pack presets to take out of the clients' lists, by `game` and `id`. See [Rulesets](#rulesets). |
| `matchIdleMinutes` | 5-1440, or 0 for off. A room closes when nobody playing its match has pressed anything for this long. Only for matches where every PC reports its input. See [Idle rooms and matches](#idle-rooms-and-matches). |
| `roomIdleMinutes` | 10-10080, or 0 for off. A room closes when nobody has done anything in it for this long while it isn't playing. |
| `matchMaxMinutes` | 30-10080, or 0 for off. A room closes when its match has run this long, input or not. |
| `idleWarningSeconds` | 30-600. How long before one of those closes the room's members are warned; at most half the shortest of the three that's on. |
| `connectAttempts`, `connectWindowSeconds`, `connectBanSeconds` | One IP connecting more than `connectAttempts` times within `connectWindowSeconds` is refused for `connectBanSeconds`. Loopback is exempt. |
| `maxConnectionsPerIP` | Connections one IP may hold at once (4 lets a full room share a home NAT). |
| `roomCreateLimit` ... `pingReportWindowSeconds` | 0-1000 requests per 1-3600 seconds. Per-IP limits on the requests that reach every player, and on ping reports; 0 lifts one. See [Rate limits](#rate-limits). |
| `abuseBanStrikes`, `abuseBanWindowSeconds`, `abuseBanSeconds` | 0-1000 refused requests within 1-86400 seconds time the IP out for 1 second to 30 days; 0 strikes turns that off. See [Rate limits](#rate-limits). |
| `abuseReportDays` | 1-365. Days the moderators' Rate limits report keeps an IP after its last refused request. |
| `roomListMinIntervalMs` | 0-5000. The full room list goes to every player at most once per this many milliseconds; 0 sends one for every change. |
| `adminLoginMaxFailures` | 1-1000. Wrong moderator passwords in a row from one IP (the lobby's `/login`) before it is banned. |
| `adminLoginBanSeconds` | 0-315360000. How long that ban lasts; 0 is for good. Loopback is never banned: it is locked out of moderator logins for 15 minutes instead. |
| `blockAWS` | Refuse connections from AWS address space. The server downloads Amazon's `ip-ranges.json` at startup and every 12 hours; nothing is blocked until the first download succeeds. |
| `lastMileProbes` | Up to 8 STUN endpoints, `host:port` (a name, an IPv4 address, or `[IPv6]`), that clients time for their [last mile](#last-mile); sent in `HELLO_OK`, so a change reaches players at their next login. `[]` turns the feature off. |
| `geoOverrides` | Up to 1000 `{ "cidr": "203.0.113.0/24", "country": "DO" }` entries (IPv4 or IPv6 networks, two-letter country codes) for networks the IP database places in the wrong country. Checked before the database when a player logs in (players already online keep theirs); the most specific network wins. They apply to private addresses too, which helps a local test rig. An entry that doesn't parse is logged as a warning and skipped; the rest apply. |

Clients learn which join limits hosts may set from `HELLO_OK`, which always
has `"joinLimits": {"wiredOnly": true, "maxPing": true}` (the two settings
above). When a reload changes either, everyone logged in gets
`JOIN_LIMITS_ALLOWED` with the same object, and the rooms that have that
limit are sent again (room list, and room state to their players). Older
clients ignore the message and simply see the limit unset.

`HELLO_OK`'s `spectatorChat` is `true` while `spectatorChatForPlayers` is on
and left out while it's off, as lobbies from before spectator chat did, so
every client keeps its players out of the chat by itself. When a reload
changes it, everyone logged in gets `SPECTATOR_CHAT_FOR_PLAYERS` with
`{"on": true}` or `{"on": false}`. Clients that act on it say so with
`"spectatorChatLive": true` in `HELLO`. Others, RMG-K builds from before the
message, keep what `HELLO_OK` told them until they reconnect, so the server
holds them to it: turning the setting off applies to everyone at once, but
turning it on leaves out connections without `spectatorChatLive` that logged
in while it was off. Watching, their lines reach the other viewers and not
the players; playing, they get no viewers' lines and their own go nowhere.
Their local players go with them. One that logged in while the setting was
on is out only while it's off, since its client says the players read along.

If an edit doesn't parse or a value is out of range, the server logs an error
and keeps the previous settings; at startup an invalid file stops the server.
Each applied change is logged as `lobby config reloaded` with the old and new
values. Unknown keys, usually typos, are logged as a warning and ignored.

`admins.json` (`RMGK_ADMINS_PATH`) and the blocklist override
(`RMGK_BLOCKLIST_PATH`) are re-read the same way, so moderators and blocked
terms can be added without a restart.

### Rulesets

A ruleset is a preset in the Game settings list of Create Room and the room:
a name for a set of game options that the host picks in one go. The clients'
game options packs ship some (RMG-K's `Data/GameOptions`); `rulesets` adds
more without a client update, for a tournament say, and `hiddenRulesets`
takes shipped ones out. A ruleset can only combine options the clients
already have: it names option ids and can't add a patch. A client offers it
only when its pack for `game` has every option, so a ruleset with an option
from a newer pack shows up for players who updated.

An entry has a pack preset's fields (see the packs' README), plus `game`, the
pack's `id`, and an optional `from` and `until` ([RFC 3339]: a date, `T`, a
time and a zone, like `2026-12-28T00:00:00Z` or `2026-12-27T19:00:00-05:00`).
It's offered from `from` until just before `until`; either can be left out.

- `id`: 1-32 of `a-z`, `0-9` and `-`, not starting with `custom-` or `user-`
  (custom packs' and hosts' own sets). Once per `game`. A ruleset with a
  pack preset's `id` replaces that preset, which comes back when the entry
  goes.
- `label`: 1-48 characters on one line, without spaces around them.
  `description`: up to 300 characters on one line.
- `translations`: optional, `{"ja": {"label": ..., "description": ...}}`, up
  to 16 languages.
- `options`: 1-16 option ids, together with `withPlayers`'.
- `stageLists`: optional, `{"<option id>": ...}` for each stage list option
  in `options`: one of the option's preset lists (`"competitive"`), or a
  stage list's share code (`"STG-4083-3FMJ-TVW"`, as the stage list
  editor copies it, up to 256 characters).
- `withPlayers`: optional, as in a pack: `[{"minPlayers": 4, "options":
  [...], "description": ..., "translations": ...}]`, `minPlayers` 2, 3 or 4,
  each once, descriptions up to 256 bytes.

Up to 32 rulesets and 64 hidden presets, at most 64 KB together as sent.
Keys a ruleset doesn't have are refused, unlike unknown top-level keys, so a
misspelled `until` can't keep a ruleset up for good. The server checks only
these rules: whether the options exist and go together is up to each
client's pack, and a client leaves out a ruleset it can't use.

A tournament week: the Maafia Monthly ruleset is offered from Dec 28 until
Jan 4, Remix Tournament plays on Dream Land only for those days, and Vanilla
Tournament is out of the list meanwhile:

```json
{
  "rulesets": [
    {
      "id": "maafia-monthly",
      "game": "smash-remix-2.0.1",
      "label": "Maafia Monthly",
      "description": "The bracket's stage list and Remix tournament settings.",
      "options": ["stage-list", "skip-to-css", "tournament-profile"],
      "stageLists": { "stage-list": "STG-4083-3FMJ-TVW" },
      "withPlayers": [ { "minPlayers": 4, "options": ["teams-default"], "description": "starts on Team Battle" } ],
      "from": "2026-12-28T00:00:00Z",
      "until": "2027-01-04T00:00:00Z"
    },
    {
      "id": "remix-tournament",
      "game": "smash-remix-2.0.1",
      "label": "Remix Tournament",
      "options": ["stage-list", "skip-to-css", "tournament-profile"],
      "stageLists": { "stage-list": "dream-land" },
      "from": "2026-12-28T00:00:00Z",
      "until": "2027-01-04T00:00:00Z"
    }
  ],
  "hiddenRulesets": [ { "game": "smash-remix-2.0.1", "id": "vanilla-tournament" } ]
}
```

On Jan 4 the first two leave the list on their own and the shipped Remix
Tournament comes back; delete them, and the `hiddenRulesets` entry, after the
event. A `hiddenRulesets` entry has no dates, and can't name a ruleset that's
in `rulesets` (that one replaces the preset already).

Nothing is enforced: a host still picks any set of options, and a room that
picked a ruleset keeps its options and name when the ruleset changes or goes.
Its name is checked against the chat filter when a host picks it, like any
preset name, so one the filter blocks can't be picked; the server logs
`ruleset name is blocked by the chat filter` when `lobby.json` has one.
Quick matches have no game options.

On the wire, `HELLO_OK` has `"gameRulesets": true`, and `GAME_RULESETS`
follows it, also when there's nothing to offer:
`{"rulesets": [...], "hidden": [{"game": ..., "id": ...}]}`. `rulesets` has
the entries offered right now, as in `lobby.json` without `from` and
`until`. Everyone logged in gets it again whenever that changes: on a reload
that changes what's offered, and when the time passes a `from` or an `until`
(the server keeps a timer for the next one). Older clients ignore it.

[RFC 3339]: https://www.rfc-editor.org/rfc/rfc3339

### Idle rooms and matches

The lobby can close rooms left open with nobody using them, for everyone in
them, the way a room closes when its host leaves. Three rules do it, all off
(0) unless `lobby.json` sets them. `"matchIdleMinutes": 20` and
`"roomIdleMinutes": 120` are a reasonable start:

- `matchIdleMinutes`: nobody playing the room's match has
  pressed anything for this long. Matches run between the players' PCs, so
  the lobby only knows about input that the clients report. This rule
  applies only while every PC in the match reports it. A PC on an older
  build, joining the match or already in it, exempts the match until that PC
  leaves.
- `roomIdleMinutes`: nobody has done anything in the room for
  this long while it isn't playing.
- `matchMaxMinutes`: the match has run this long, input or
  not. It's the only rule that reaches matches with PCs on older builds.

The room's members are warned `idleWarningSeconds` (default 120) before a
close. The warning is cut to half the shortest rule that's on, so a match
isn't warned as it starts. A room never closes sooner than its warning said,
even when a check came late. Someone who joins the room, or its match, after
the warning is sent it too, with the time that's left. The server checks the rooms when a warning or
close is due, at least every 15 seconds, and at once after a reload.

What keeps a room open:

- Match rules: a PC playing the match reporting input (`MATCH_ACTIVITY`,
  about once a minute while someone plays), the match starting, and someone
  joining it late. Spectators never count, and neither does anything else
  done in the room during the match. A warning about `matchMaxMinutes` stays
  until the match ends.
- `roomIdleMinutes`: creating, joining or leaving the room; swapping seats;
  room chat; a room setting changed by hand (game settings, a delay picked by
  hand or Auto turned on, prediction, live replay, late join, join limits,
  max players, name, save data, game options); starting a match; a match
  ending; and `ROOM_STILL_HERE`, a member's answer to the warning. Auto
  delay's own updates, which follow the measured ping, don't count, and
  neither do watching, lobby chat or private messages.

A reload applies at the check that follows it: a rule turned off or made
longer takes its warning back, and one made shorter can warn right then.
Quick match rooms follow the same rules. Their warmup is seconds long, so
only `roomIdleMinutes` reaches one, after its match.

On the wire, clients that report input say `"inputActivity": true` in
`HELLO`, and `HELLO_OK` always has `"idleClose": true`. Such a client sends
`MATCH_ACTIVITY` `{"matchId": 7}` when the match begins on it, at most
about once a minute while someone at it plays, and right away on the first
input after a warning. The server counts at most one a second per
connection and ignores one for a match the sender isn't playing. These
clients get the warnings:

```
IDLE_WARNING          {"scope":"match","roomId":3,"matchId":7,"secondsLeft":120,"rule":"matchIdle","limitMinutes":20}
IDLE_WARNING          {"scope":"match","roomId":3,"matchId":7,"secondsLeft":120,"rule":"matchMax","limitMinutes":240}
IDLE_WARNING          {"scope":"room","roomId":3,"secondsLeft":120,"rule":"roomIdle","limitMinutes":120}
IDLE_WARNING_CLEARED  {"scope":"match","roomId":3,"matchId":7}
IDLE_WARNING_CLEARED  {"scope":"room","roomId":3}
ROOM_STILL_HERE       {"roomId":3}          (client to server)
```

`secondsLeft` counts from when the message is sent. Closing sends every
member `ROOM_LEFT` `{"reason":"idle"}`; the players still in the match also
get `MATCH_PEER_LEFT` with reason `idle` for the host's PC first, and the
match's live replay viewers get `SPECTATE_END` `match_over`.

Older clients show none of these. Instead, the warning reaches them as a
room chat line from "Lobby", which also shows over the game, for example
"Nothing has happened in this room for 2 hours. It closes in 2 minutes
unless someone chats or changes a setting." Just before the close they get
a `MOD_NOTICE` that shows in their lobby chat, like "Your room was closed:
nothing happened in it for 2 hours.", since they show nothing for
`ROOM_LEFT`'s reason. Nothing tells them that a warning was taken back.
Every release the lobby admits stops its game when it leaves the room.

The server logs `idle warning`, `idle warning cleared` and `idle room closed`
(with the room, its match, the rule, how long it was idle and the members),
and the moderators' log shows the room's game and the room as ended `idle`.


## Rate limits

Some lobby requests reach every connected player. A new room, a join or a
leave, a started or dropped game, and a live replay starting or ending each
send everyone the full room list (about 300 bytes per room) and usually a
presence update: with 150 players and 30 rooms, one client creating and
leaving a room costs the server about 3 MB of sending. So the server limits
these requests per IP address (an IP's connections share one budget, and
reconnecting doesn't reset it), and sends the room list at most four times a
second however many players cause changes.

### What is limited

| Budget | Requests | Default per IP |
| --- | --- | --- |
| `roomCreate` | Create Room | 5 per minute |
| `roomJoin` | Joining a room (every attempt, wrong passwords too), a ping check for a room with a password, starting a Quick Match search | 15 per minute |
| `matchStart` | Start, and adding a player to a running game | 10 per minute |
| `spectate` | Opening a live replay (each sends the viewer megabytes) | 10 per minute |
| `roomUpdate` | Delay, prediction, live replay, late join and save data settings, seat swaps (seen only by the room, unless one changes whether the room list offers its running match to late joiners) | 40 per 10 seconds |
| `lobbyUpdate` | Going away and coming back, removing a player from a room, renaming a room, asking for the chat history | 30 per minute |
| `pingReport` | `PING_REPORT`s that would be filed in the [learned ping table](#learned-ping-table) (dropped ones don't count) | 30 per minute |

A match's live replay can start once (clients only ever ask once, when the
match begins).

Never limited, so nobody can get stuck: leaving a room, dropping out of a
game, cancelling a Quick Match search, closing a live replay, ending a
broadcast, disconnecting, the late-join hand-off and ICE messages, live
replay uploads, chat (it has its own flood limit) and ping probes. Signed-in
moderators aren't limited, and neither are loopback addresses, so local
multi-client testing works. A build made with `go build -tags
ratelimit_loopback` limits loopback addresses too (and bans them): use it
only on a local test rig.

[Ping checks](#ping-checks) have limits of their own, for everyone: 8
`PING_CHECK_REQUEST`s per connection every 30 seconds, and 200 probe
signals from each side of a grant.

### What a player sees

Every reply is one that RMG-K releases since 0.9.13 already show, with the
wait in seconds:

| Request | What they see |
| --- | --- |
| Create Room | "Couldn't create room": "You're creating rooms too fast. Try again in 42 seconds." On 0.9.13-0.9.16 the Create Room window then stays on "Creating room..." until they press Cancel, as it does for any refused room. |
| Joining a room | "Couldn't join room": "You're joining rooms too fast. Try again in 20 seconds." |
| Start, a Quick Match search, a room setting, renaming a room, removing a player | A line in the room and lobby chat. A refused setting or name snaps back to the room's. |
| Watching a live replay | "Couldn't watch: You're opening live replays too fast. Try again in 40 seconds." |
| Adding a player to a running game | "Couldn't add *name*: something went wrong (you're adding players too fast; try again in 30 seconds)." |
| Going away or coming back | Nothing; the change shows up a heartbeat later. |
| A ping report | Nothing; the report is dropped. |

### The automatic timeout

Every refused request is a strike. `abuseBanStrikes` (40) strikes within
`abuseBanWindowSeconds` (10 minutes) time the IP out for `abuseBanSeconds`
(1 hour): a ban by **automatic** with a reason starting "Rate limit:", saved
in `bans.json`. Every connection from the
IP is closed with a message saying until when it's blocked (a signed-in
moderator's excepted), and a `moderator action` line goes to the server log.
Like any ban, it keeps out everyone behind that address. Lift it early with
`/unban <ip>` in the lobby; the next run of strikes can time it out again. `abuseBanStrikes: 0` turns the automatic
timeout off (the limits still apply).

### The Rate limits report

Every IP that had a request refused in the last `abuseReportDays` (7) days
has a record: when it was first and last refused, how many requests of each
kind, the names it used and its automatic timeouts. The records are kept in
`ratelimits.json` beside `bans.json` (changes at most every 30 seconds, and
at shutdown) and loaded at startup, so `cat` it on the server to see who
has been hitting the limits. At most 5,000 IPs are tracked; the least
recently refused go first. The server log gets the first refusal for an IP
and kind, then at most one summary line a minute.

### Room list coalescing

`roomListMinIntervalMs` (250): the first change sends the room list at once;
changes in the next 250 ms go out together, once, when the interval ends.
Clients replace their whole room list with each one, so skipping the ones in
between loses nothing. At most four lists a second go out however many IPs
take part. 0 sends a list for every change, as before.

### Tuning

- The defaults are well above what a player does. If players do hit one (say,
  several people on one home connection creating and joining a lot), raise
  that kind's `*Limit` or shorten its `*WindowSeconds`. 0 lifts one kind's
  limit.
- Under an attack from many addresses, lower `roomCreateLimit` and
  `roomJoinLimit` and raise `roomListMinIntervalMs` (500-1000 still feels
  live in the room list).
- Edits apply within 2 seconds, without a restart; requests already counted
  keep counting under the new limits.

### Not covered yet

- IPv6: each address has its own budget, so one host with a /64 can rotate
  addresses. Keying IPv6 by /64 (here, in the connect limits and in bans)
  is still to do.
- Live replays have per-broadcast caps (64 MiB spool on disk, 32 MiB keyframe
  in memory) but no cap across all broadcasts, and each viewer joining
  re-reads the whole spool to find the keyframe's place.


## Moderation

Moderators sign in from the desktop client with `/login`, against an entry
in `admins.json` made with `cmd/modhash`. Use a long random password:
`go run ./cmd/modhash <name>` makes one up (24 characters, printed once to
the terminal; give it to the moderator privately) and prints the entry to
paste into the `admins.json` array. `go run ./cmd/modhash <name> <password>`
uses one you chose.

**`/login` crosses the network in the clear**: the lobby runs on `ws://`, so
anyone who can watch a moderator's traffic (a shared Wi-Fi, a LAN party, an
ISP) can read the password. Give every moderator a long random password used
nowhere else, change it if it may have been seen, and move the lobby to
`wss://` once the server has a domain name.

**Nothing may proxy `/ws` from loopback.** The lobby takes every player's
address from the TCP connection; behind a reverse proxy on the same machine
every player would arrive from 127.0.0.1, which the connect limits, request
limits and login bans all leave alone.

### How logins are protected

- **5 wrong passwords in a row from one IP ban that IP for good** (a correct
  password resets the count). `adminLoginMaxFailures` and
  `adminLoginBanSeconds` in lobby.json change the count and make the ban a
  timeout, without a restart. The ban closes the IP's lobby connections.
  Loopback addresses are never banned; after the same number of failures
  from loopback, logins from that address are refused for 15 minutes
  instead. Password checks run one at a time, so parallel requests can't
  sneak in extra guesses.
- A web page can open a WebSocket to the lobby from any visitor's browser.
  The browser marks such a connection with an `Origin` header (RMG-K's desktop
  client never sends one), and on such a connection `/login` is refused with
  the usual wrong-password answer, unchecked and uncounted: a page can neither
  guess passwords through its visitors nor get their addresses banned.
- A moderator whose `admins.json` entry is removed, or whose password
  changes, loses the moderator powers at their next action.

Open items, known and not yet addressed:

- Login failures (and the request limits) are counted per address. Someone
  with many addresses, such as an IPv6 /64 or a large proxy pool, gets
  `adminLoginMaxFailures` guesses from each. Long random passwords are what
  keep that from mattering.
- `admins.json` stores sha256(salt + password), a fast hash: a stolen copy
  of the file can be guessed at quickly offline, so keep it readable by the
  server's user only, and passwords long and random.

### Unbanning an address that locked itself out

A moderator who mistyped the password 5 times has banned their own IP. To
lift it:

- have another moderator type `/unban <ip>` in the lobby, or
- stop the server, delete the entry from `bans.json`, and start it again
  (bans are read only at startup, and the next ban or unban rewrites the
  file, so an edit made while it runs can be lost).

To make these bans lift by themselves, set `adminLoginBanSeconds` (say 3600).

The ban list is written in the background, off the lock every connection
takes, and a burst of bans is folded into a few writes; it is written once
more at shutdown. A write that fails is logged as an error (the bans stay in
force until the server restarts).

### The moderator log

What moderators need to look back on goes to the server's own log (journald
on the servers) as one structured line each, so it is read with `journalctl`
and `grep`; how far back it goes is journald's retention.

| Line (`msg`) | What it records |
| --- | --- |
| `hello accepted`, `connection opened` | A connection: name, user id, IP, then client version and country |
| `chat` | Every lobby, room and spectator chat line, with the sender's name, id and IP; a line the filter, a mute or the flood limit stopped also has `blocked` |
| `lobby event` | Rooms created, renamed, joined, left, kicked from and closed, with names and IPs |
| `game event` | Games started (every player with their IP), late joins, players leaving, failed connections and how each game ended |
| `moderator action` | Every moderator action from the lobby, and the server's automatic bans |

For example, on a server running with `--log-json`:

```text
journalctl -u rmgk-lobby --since today | grep '"msg":"chat"' | grep '"ip":"203.0.113.5"'
journalctl -u rmgk-lobby --since today | grep '"msg":"moderator action"'
```

Chat the lobby stopped (the filter, a mute, the flood limit) is sampled per
address: the first 3 such lines a minute are logged, the rest counted; the
next line logged from that address (or, when the minute ends, the last one
held back) carries the count as `suppressed`. A muted spammer costs a few
lines a minute, not every line.

### Files

| File | Variable | What it is |
| --- | --- | --- |
| `admins.json` | `RMGK_ADMINS_PATH` | Moderator names and salted password hashes (`cmd/modhash`). Re-read when it changes. |
| `bans.json` | `RMGK_BANLIST_PATH` | Bans and timeouts, including the automatic ones. Read at startup, written on every change. |
| `ratelimits.json` | `RMGK_RATELIMITS_PATH` | The Rate limits report. Defaults to the folder `bans.json` is in; `off` keeps it in memory only. |
| `lobby.json` | `RMGK_CONFIG_PATH` | Runtime settings, including the request limits and the login ban. |
| `pingstats.json` | `--ping-stats-path` (a flag) | The [learned ping table](#learned-ping-table)'s samples: no addresses, no names. Defaults to the folder `bans.json` is in; an empty path keeps them in memory only. |

A systemd unit with `ProtectSystem=strict` must list the folder these are
written to in `ReadWritePaths=`, or every write fails.

### Trying it locally

```text
go run ./cmd/modhash Wren rig-mod-password        # a test password; paste into admins.json as [ {...} ]
go run ./cmd/lobby-server --ws-addr 127.0.0.1:18480 --udp-addr 127.0.0.1:18482
go run ./cmd/lobby-sim --url ws://127.0.0.1:18480/ws --flood
```

`lobby-sim` keeps fake players online, each from its own loopback address
(127.0.0.10 and up), with two rooms, a broadcast match with a spectator, and
chat.
