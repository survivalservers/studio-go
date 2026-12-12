# Nakama plugin for Survival Servers Studio

A Nakama server plugin that starts a dedicated game server on
[Survival Servers Studio](https://studio.survivalservers.com/) for every match Nakama's matchmaker makes, then sends
each player the address to join. Your game server needs no change. Apache-2.0.

It registers as Nakama's `runtime.FleetManager`, so your own Go, Lua or TypeScript code can also start, find and
stop game servers through `nk.GetFleetManager()`.

## Install

1. Build `gameservers.so` for your Nakama version (see Build below).
2. Put it in Nakama's runtime path (`runtime.path`, by default `data/modules`).
3. Add the settings to `runtime.env` in Nakama's config file:

   ```yaml
   runtime:
     env:
       - "GS_API_URL=https://studio.survivalservers.com"
       - "GS_API_KEY=gsk_live_..."
       - "GS_APP=my-game"
   ```

## How a match starts

1. Players add matchmaker tickets as usual.
2. When Nakama makes a match, the plugin starts a game server for it. The start's `Idempotency-Key` comes from the
   match's tickets, so a retried hook starts nothing new.
3. Once the game server is `running`, each player gets a Nakama notification: subject `game_server_ready`, code
   101, with `ip`, `port`, `game_server_id` and `match_id`.
4. If it can't start, each player gets `game_server_failed`, code 102, with `error`. That covers no capacity, a
   failed start, and one not running within `GS_START_TIMEOUT`, which is then stopped.

The game server gets `MATCH_ID`, `MATCH_PLAYERS` (user IDs, comma separated) and `MAX_PLAYERS` in its allocation data,
and on a fresh start also as environment variables. It also gets the labels `match_id` and `source=nakama`. It reports
its own players and ends its own match. Nakama runs no match of its own: the game server is the match.

## Calls

| Call | What it does |
|---|---|
| `Create(maxPlayers, userIds, latencies, metadata, callback)` | Starts a game server and calls back with its address. `metadata["match_id"]` becomes its external ID and idempotency key. Latencies pick the region with the best worst-player ping, and are sent as `placement.player_pings` by user ID. String values in `metadata` become labels where they fit. |
| `Get(id)` | One game server, with its address and player count |
| `List(query, limit, cursor)` | The app's game servers. `query` is space-separated `key:value` label filters, and `status:running` for states. |
| `Join(id, userIds, metadata)` | The address of a running game server. No slots are reserved: game servers report their own players. |
| `Update` | Does nothing |
| `Delete(id)` | Stops the game server, with its version's shutdown time |

## Settings

These go in `runtime.env`. They never reach the game server.

| Name | Default | What it does |
|---|---|---|
| `GS_API_URL` | (required) | The API's address |
| `GS_API_KEY` | (required) | A key with `game_servers:write` and `game_servers:read`, limited to this app |
| `GS_APP` | (required) | The app's slug or ID |
| `GS_BRANCH`, `GS_VERSION` | the live branch | Which version matches run |
| `GS_REGIONS`, `GS_CONTINENTS` | any | Where matches run, comma separated, in order of preference |
| `GS_PORT` | `game` | The named port players join |
| `GS_START_TIMEOUT` | `2m` | How long a start may take to be running |
| `GS_TTL` | none | Stops a match's game server after this long |
| `GS_MATCHMAKER` | on | `off` when your own matchmaker-matched code calls `Create` instead |

Keep the API key out of any config file others can read.

## Build

A Go plugin loads only into the Nakama it was built against: the same Go version and the same versions of every
module both use. `go.mod` follows Nakama v3.42.0 (Go 1.27.3, nakama-common v1.49.0, protobuf v1.36.12). For another
Nakama, change those to its `go.mod`'s.

Then build with Heroic Labs' plugin builder image for that version, or with `harness/build.sh`. It builds Nakama
from source and the plugin with the same toolchain, on Linux x64:

```bash
NAKAMA_TAG=v3.42.0 harness/build.sh out      # out/nakama and out/gameservers.so
```

## Test

```bash
go test ./...                     # against a fake of the API
```

To try a whole match against a running Nakama, run two scripted players:

```bash
python3 harness/client.py http://127.0.0.1:7350 defaultkey
```

They sign in, add matchmaker tickets and wait for `game_server_ready`. Then they join the address with the plain
sample's UDP protocol, and leave.

## Links

- [Start matches from your backend](https://studio.survivalservers.com/docs/guides/start-matches-from-your-backend/)
- [Regions and placement](https://studio.survivalservers.com/docs/concepts/regions-and-placement/)

## License

Apache-2.0. See [LICENSE](LICENSE).
