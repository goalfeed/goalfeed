# Feed speed: how fast does a goal reach Goalfeed?

Measured on 2026-12-26/27 (UTC) from one machine, read-only, at normal request
rates, without cache busting. Recordings and analysis scripts are kept locally,
outside the repository (they contain whole upstream bodies).

## Summary

- **NHL:** the `landing` document Goalfeed polls only changes every ~20 s at the
  CDN. Polling it every second does not make goals faster. ESPN's **fastcast**
  push (already used for NFL) was ahead of `landing` on 20 of 43 goals, by up to
  ~20 s, and behind on the rest. Firing on whichever source shows the goal first
  would gain **~4 s per goal on average, up to ~20 s**. The ESPN scoreboard API
  is slower than `landing` (median ~10 s behind) and is not worth adding.
- **IIHF:** the per-game document now allows a 3 s refresh while a game is live
  (`s-maxage=3`), but the client waits 30 s. Refreshing live games every 3–5 s
  (branch `iihf-live-refresh`) should cut ~13 s from the average goal and up to
  ~26 s. TSN's schedule feed is usually ~25 s behind the IIHF, but once carried
  a goal 5 minutes earlier while the IIHF data stalled; it is worth considering
  as a stall cross-check, not as the main source. ESPN does not carry the World
  Juniors, so there is no push source for IIHF.

## Cache lifetimes seen

| Source | Cache-Control | Notes |
|---|---|---|
| NHL `gamecenter/<id>/landing`, `play-by-play`, `score/now` | `max-age=19, s-maxage=19` | New scores appeared on a fixed ~20 s step (:00, :20, :40) with `Age` near 0 |
| NHL `schedule/<date>` | `max-age=14` | |
| ESPN `site.api.espn.com/.../hockey/nhl/scoreboard` | `max-age=9` | No `Age` header |
| ESPN fastcast (websocket) | push | JSON patches; some payloads are deflate+base64 |
| IIHF `game-center/tournaments/<t>/games/<n>` and `/events`, live game | `max-age=0, s-maxage=3, stale-while-revalidate=30, stale-if-error=120` | Was `s-maxage=30` when the client was written |
| TSN / Bell Media schedule (IIHF juniors) | `max-age=5, stale-while-revalidate=5` | CloudFront |

Goalfeed's active-game ticker runs every second (`main.go`, `watchActiveGames`).

## NHL: method

Six games from 00:00Z plus one already live (7 games, 43 goals, one goal taken
back and later re-scored). Recorded at the same time:

- (a) NHL `landing` per game, every 5 s with `If-None-Match`;
- (b) the ESPN NHL scoreboard, every 5 s;
- (c) the ESPN fastcast websocket, topics `event-hockey-nhl` and
  `gp-hockey-nhl-<espnEventId>`, the same connection scheme as
  `services/leagues/nfl/fastcast.go`.

A goal is a team's score rising to n (a re-score after a goal is taken back
counts again). For each goal the first time each source showed it is compared.
For the HTTP sources the CDN object time (`Date - Age`) was also logged; for NHL
it matched the receive time to within ~2 s, i.e. the poll step did not hide
anything: `landing` itself changes on the ~20 s step.

## NHL: results (43 goals)

| Compared with NHL `landing` | Median | Mean | Range | Ahead on |
|---|---|---|---|---|
| ESPN scoreboard | −9.7 s | −11.0 s | −34.4 … +12.5 s | 8 / 43 |
| ESPN fastcast (earlier of the two topics) | −2.5 s | −1.1 s | −26.8 … +19.7 s | 20 / 43 |
| Earliest of `landing` and fastcast | | **+4.1 s** | 0 … +19.7 s | |

Other observations:

- The goal taken back (TOR at MTL) was removed by `landing` at 00:55:00Z,
  fastcast at 00:55:05Z and the ESPN scoreboard at 00:55:15Z. Fastcast did not
  show any goal that `landing` did not also show.
- Fastcast's per-game topic for one game stopped updating before its last goal;
  the league topic `event-hockey-nhl` still carried it. Subscribe to both.
- Fastcast competitor order differs between the two topics (home first on the
  per-game topic, away first on the league topic in this recording); map by
  `homeAway`/team, never by index.
- No fastcast disconnect in 4 hours. No HTTP errors from NHL or ESPN.

## IIHF: results

World Juniors game 3 (CAN v SUI, final 7-3), per-game document, `/events` and
TSN each polled every 5 s; game 1 (CZE v NOR) from an earlier 30 s recording.

- `/events` was level with the per-game document (within ~0.5 s) on every goal.
- TSN was 22–32 s behind on 9 of 10 goals in game 3, and one 30 s poll behind on
  6 of 11 in game 1.
- Goal 4 of game 3 (SUI power play at 19:43 of the first period): the IIHF
  per-game document and `/events` did not change for ~6 minutes although the
  CDN served fresh copies (`Age` 0–2 s); TSN showed the goal 5 minutes earlier.
- With the client's 30 s refresh a goal waits on average ~15 s (up to 30 s) for
  the next fetch; at ~4 s (see below) ~2 s.

### The stale-while-revalidate effect

`stale-while-revalidate=30` lets the CDN answer with an expired copy (up to 30 s
past `s-maxage`) while it fetches a fresh one in the background, so the request
that arrives just after expiry gets the old body and the next one gets the new
body. In game 3, 16% of answers from the per-game document were older than the
3 s `s-maxage` and 9% older than 10 s (max 24 s). None of the 8 new goals in that
recording arrived on a stale copy, but a goal can arrive one refresh late. The
client cannot avoid this without cache busting, which we do not do; polling
every 3–5 s bounds the cost to one extra refresh. `Age` on the answer shows when
it happened.

## Proposal

1. **IIHF (ready, branch `iihf-live-refresh`):** refresh a live game's
   per-game document following `s-maxage` (fallback `max-age`), 3 s floor, 5 s
   ceiling; 30 s for games not in play; existing error backoff kept. Because the
   ticker runs every second and the cache check is `age < ttl`, the real
   interval with `s-maxage=3` is ~4 s.
2. **NHL, fastcast as a second trigger:** add an NHL fastcast listener (reuse
   the NFL connection code), subscribed to `event-hockey-nhl` and the per-game
   topics of watched games. Map ESPN events to NHL games by date and teams. Feed
   both sources into the existing per-team high-water mark so a goal fires once,
   from whichever source shows it first; keep `landing` as the authority for
   corrections (taken-back goals) and for everything other than the score.
   Expected gain ~4 s per goal on average, up to ~20 s on about half of goals.
   Risks: fastcast is undocumented and unauthenticated-but-tokened; if it drops,
   Goalfeed falls back to `landing` with no loss.
3. **NHL polling rate:** `landing` changes every ~20 s, so the 1 s poll sends
   ~19 of 20 requests for an unchanged copy (they are cheap 304s with ETags).
   Polling every 2 s would cost at most ~1 s per goal and halve the requests;
   this is optional and independent of (2).
4. **Not recommended:** the ESPN scoreboard for NHL (slower than `landing`); TSN
   as a primary IIHF source (slower than the IIHF). **Worth a follow-up:** TSN as
   an IIHF stall cross-check, e.g. fire from TSN only when it has shown a higher
   score for a watched team for more than ~60 s and the IIHF document has not
   changed meanwhile.

Limits: one evening, one machine and network, 43 NHL goals and 21 IIHF goals.
No shootout or overtime goal was recorded for either league.
