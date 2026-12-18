# views/shadowwall — the glance wall

**Plane:** system
**Owner invariant:** The wall shows what the host, the gateway and the LAN are doing on the wall display, read-only: it never converses, decides or takes input.
**Status:** live
**Depends on:** the gateway read routes (`docs/contracts/gateway.md`), mg3-system's sentinel door (`shared/spec/system-sentinel.json`), host probe sources (below), `installer/` (renders both units)
**Process shape:** long-running service (one Go binary, `mg3-shadowwall`, drawing frames straight onto the console display on VT `tty1`) plus one user-unit publisher (`mg3-shadowwall-roster`); no lease, no queue row, no listener

## Charter

A wall-mounted display, read at a glance from about 3 m: presence, host incidents, the GPU rail,
the queue, the incident tile, events, orders, the web sites, coder sessions, Desk and Field. It is
display-only: the operator reads it across the room and never touches it. It is a from-scratch Go
wall (2026-10-28 recode; every section rewired to a real source and the look redesigned
2026-11-03, on `main`). It renders on the GPU (EGL/GBM/GLES2 with KMS page flips on the card-a) with a
software fbdev fallback behind one backend seam. The look contract is `docs/DESIGN.md`.

## Sources

| Source | Role |
|---|---|
| `docs/contracts/gateway.md` | the wire the wall reads for the queue, leases and profiles |
| `shared/spec/system-sentinel.json` | the incident feed (`IncidentsResponse`) |
| `the preserved tree's old Python wall` | read-only oracle of the old Python wall's content; never imported |

Live inputs, one probe package each under `internal/probe/` (own interval; a failing source goes
stale and dims its pane, it never blanks the wall):

| Probe (interval) | Reads | Feeds |
|---|---|---|
| `sysinfo` (1 s), `gpumon` (2 s) | `/proc`, hwmon; `nvidia-smi -q -x` and a `/proc` PID classifier | the rail (SYS, card-a, card-b) |
| `gwmon` (1 s) | gateway `127.0.0.1:9090`: `GET /v1/queue/rows`, `/api/gpu/status`, `/v1/queue`, `/v1/queue/metrics`, `/v1/queue/drain` (one sample: a route missing goes stale whole) | the lead pane (queue, `n RUNNING · n WAITING` on the queue's title row with the queue's own earliest advisory start counting down — `NEXT 3m` — INV-queue-16, read from the overview's `jobs`, never computed on the wall, and the standing deploy drain's deadline counting down — `DRAIN 10m` — INV-queue-24, read from `/v1/queue/drain`, with the standing card lock's word beside it — `ENGINE-LOCK` — the overview's `queue_lock` field (docs/contracts/queue.md, D24 below; the wall's own `QueueTable.LockWord`, internal state, no cross-plane contract), calm when null; DRAIN outranks NEXT when both cannot fit, the freeze holding the whole queue, operator 2026-12-10; a running row names the card's loaded model — the header's string — or the card alone, operator 2026-12-08; a render row's model and step of steps; a waiting row whose queued job has a named start window counts down to it in the queue's own estimator's words — `3m` — INV-queue-16, operator 2026-12-10), the rail's rates and loaded runtimes (a card's rate is its TOTAL tok/s across the concurrent slots it is serving now — the wall reads the gateway's live `live_decode_tps` per entry and falls back to rates reconstructed from overlapping finished generations, operator 2026-12-10; a card a render job runs: the tag is the executor's name `WORKER` and the measure's place carries the model it runs — `RENDER-MODEL-2`, `RENDER-MODEL-3`, `RENDER-MODEL` — in the rate's face with the job's own unit IT/S or S/IT, operator 2026-12-10; core/control/queue/PLAN.md C.6), EVENTS (a standing `<ENTRY> IDLE WITH WORK` row per entry past the queue's idle-with-work alarm; a finished render generation `card-b · WORKER · RENDER-MODEL · 30 STEPS · 1.8 IT/S`) |
| `gwmon` (1 s), cont. | the overview's `cards[].frees_in` advisory free window (INV-queue-16) | the RUNNING rows' grace (operator 2026-12-14, D25): a running row wears its grace as light that slowly fades away on the wall-clock (`noteGrace`/`graceBrightness`) — the bound when the gateway named one sets the drain span, the wall's default otherwise — the row dimming toward the glass as the light runs out, NOT a number in the age column (which stays the run age); running rows never batch, only identical WAITING rows do |
| `sentinelmon` (30 s) | `GET http://127.0.0.1:9102/v1/sentinel/incidents?state=open` (strict decode; a closed incident is refused by name) | the alert pane (`WATCH <CLASS>` rows) |
| `journalmon` (30 s) | `journalctl -k` (panic, oops, lockup, OOM, Xid, storage I/O), `systemctl show` of failed units | the alert pane |
| `fulfillmon`, `inquiriesmon`, `siteinboxmon`, `webmon` (60 s each) | the shop feed `/var/lib/mg3/feeds/shop/wall_status.json`; the inquiry feed `/var/lib/mg3/feeds/site-b/orders.json` (`brand_inquiries_v1`, counts and freshness only); the mail-watcher unit state; the CMS analytics summaries over the pinned LAN route | ORDERS (orders, inquiries, payments), WEB, alerts |
| `deskmon` (60 s), `marketmon` (5 s) | `deskmon`: the desk's health answer `GET http://127.0.0.1:8000/healthz` (the desk on host-c forwards to host-a; a 3 s bounded GET) and the files of host-c's hourly mirror of host-a, `/var/lib/mg3/desk/mirror/` (the newest mtime is the mirror's age; `development/live_regime.json`, `development/paper/scoreboard.json`, `development/research/queue`, `evidence/live-deepreads`); `marketmon`: the desk `http://127.0.0.1:8000` for the BTC price and Desk's read (bounded GETs, never POST) | Desk (prices and read; the title row names Desk's state: `DOWN`, `DEGRADED`, `MIRROR STALE`, or `STALE` when its own probe fails), EVENTS (a standing `Desk DOWN`, news for the other two) |
| `fieldmon` (5 s) | `pgrep` of the Field components, `http://127.0.0.1:7070/` | Field |
| `rostermon` (1 s) | `/dev/shm/mg3-shadowwall-roster/status.json` (tmpfs: the publisher rewrites it every beat, so it never touches the btrfs SSD), written by the operator's `mg3-shadowwall-roster` user unit (ROSTER's socket is its full control API; the service-account wall never holds it) | SESSIONS |
| `events` (1 s) | the other domains' snapshots and freshness (`adapt.EventTracker`) | EVENTS (news, the standing Desk failures, a standing `<ENTRY> IDLE WITH WORK` row per idle entry, a standing `<NAME> FEED STALE` row per stale source) |

## Decisions

| # | Decision | Rationale |
|---|---|---|
| D2 | Display-only: glanceable from ~3 m, zero interaction surface | operator 2026-10-28 |
| D3 | GPU render is primary, the software fbdev backend is the fallback behind the same seam (one flag); incremental VRAM stays under 500 MB | measured +74 MiB with full decor; falls back if the wall exceeds the cap or causes a Q6 OOM |
| D4 | Modular: one package per probe and per pane; theme and layout are runtime config | a change must not mean touching a monolith |
| D6 | No outbound reporting (no Matrix, no wire writes) | display-only charter; a change needs a new decision against `converse/matrix` |
| D8 | Vsync-locked, dt-based loop; a failing probe is isolated (recover), marks its source stale, dims its pane; the wall never blanks | robustness |
| D9 | Nothing renders below 28 px; no footer; an alert has a permanent pane, never an overlay | operator 2026-11-03: the feed row size is the smallest he can read from his seat |
| D10 | One composition, one page; `layout.json` with more than one page is refused | rotation was retired by the operator (2026-11-13) |
| D11 | ROSTER crosses as a sanitized status file published by a user unit, never the socket | the socket would let the service account type into his panes |
| D12 | Customer and mailbox content never crosses a probe decode: counts, timestamps and status only | privacy by construction (`cmd/mg3-shadowwall/privacy_test.go`) |
| D13 | A stale source is named, never counted: on its own pane's title row and as one standing feed row (`<NAME> FEED STALE`); the rail carries no freshness word or count | operator 2026-11-25: `1 STALE` in the SYS card named nothing and sat in the wrong card |
| D14 | Desk's "down" (the health page unanswered for 10 minutes) and "stale mirror" (newest mirrored file older than 3 hours) are Desk's own contract (`the desk's own watcher script`: `DOWN_ALERT_SEC`, `MIRROR_STALE_SEC`; the script was `deadman.py` until the 2026-12-08 rename, unrelated to the sentinel's `dead_man` class), named constants in `internal/probe/adapt/desk.go`, not wall tuning. Where Desk's facts come from is known by one package, `internal/probe/deskmon` | operator-side Desk session 2026-11-25 (Desk moved from `/opt/desk-old` on the phone to host-a; packet 1) |
| D15 | The festive pass (operator 2026-12-11: "keep the structure and layout but … a little xmas spirit … a little drift flame … some hackery gimmicks") is three additive palette-tight pieces, never a reshuffle: a garland of small lights along the rail's bottom edge (identity tints + warm accent mixed back toward the room's cool light, out-of-phase breath, dimming with stale thirds, standing through an alarm), a sparse snowfall behind the glass (the ember pattern turned over, `render.Snow`), and a cool flame burn at the drifting message's leading edge on the message's own envelope (`drawEchoBurn`, beside the glyphs — the shared flame clock's licks stay the room's steady flame). Hues stay in the palette (census `OtherHuePx` floor 0); no new config keys | operator 2026-12-11; DESIGN §0 (the room, the rail, the lead pane) |
| D16 | The turned-up pass (operator 2026-12-11: "Not changed all that much… Turn it up"): the garland doubles (41 lights, 8 px, stronger halo), the snowfall thickens (90 flakes, faster fall, brighter), the echo burn grows (five glows, taller), and every band line — MOTD or drift — arrives by decode (`pane.DrawDecode`: glyphs resolve left to right from a scramble over the arrival's first fifth). No new hues, no new structure, same gates | operator 2026-12-11; DESIGN §0 (the rail, the lead pane) |
| D17 | Root's MOTD (operator 2026-12-11: "where Drift's messages are, let root put MOTD every day as she chooses"): Root writes one line per day to the handoff file (`/dev/shm/mg3-shadowwall-motd/motd.json`, the ROSTER pattern — one writer, one reader, nothing else crosses); the wall reads it once a minute (`probe/motdmon`, domain `motd`). The band shows Root's line while it stands and falls back to the Drift drift when she has written nothing. A day without a line is Root's choice, not a stale source: MOTD is exempt from the feed-staleness naming (events.go), and its absence is never an error | operator 2026-12-11; DESIGN §0 (the lead pane) |
| D18 | Root's gimmick (2026-12-11, her answer to "what gimmick might you implement"): the garland's lights ARE the board's closure log — each light one real closure (a finished generation), palette-hued by the project it closed on (card-a cool, card-b cool-silver, the room's own otherwise), and the dark ones stay dark (no closures, no lights). Computed once per refresh by the events tracker (`observeClosures`, domain `closures`, bounded to the light budget), never per frame; the frame only reads it. A closure's light burns for `closureLightDur` (600 s) after it closed, dimming as it ages, so the string reads as the board's recent weather — and behaves as a log | Root 2026-12-11; DESIGN §0 (the rail) |
| D19 | The second turn-up pass (operator 2026-12-11: "Turn it up ok…") and the band's wrap step: the garland hangs on a faint wire that sags in a shallow parabola, lights rise to 10 px, a shimmer travels the wire on its own slow clock, and a fresh closure's light flares once as it joins; the snowfall thickens to 140 flakes, brighter and bigger. The band's fit ladder gains a wrap step: a line that cannot fit one micro line wraps to at most two micro lines (breaking at the last space that fits, allocation-free), the band grows by the extra line, the queue below adapts to what the band took, and nothing renders below the 28 px floor or beyond two lines (fitment discipline). No new hues, no new structure, same gates | operator 2026-12-11; DESIGN §0 (the rail, the lead pane) |
| D20 | The season up front (operator 2026-12-11: "you could put the snow up front, you could decorate cards themselves, animate Root's message … think stickers"): a NEAR snow layer (big fast additive flakes, `render.SnowFront`) crosses the room in front of the panes; every card's title row pins a four-point sticker (`Base.drawSticker`, the card's accent, breathing on the card's clock, floor 0.75 of peak so it never vanishes); the band's settled line breathes hard and a wide sheen sweeps it every ~4 s (`drawBandSheen`). All palette-tight (census OTHER 0), allocation-free, never on a stale card. The garland's halo is bounded (0.6) so it reads at distance without flooding a third's tint (the round-4 three-way rule) | operator 2026-12-11; DESIGN §0 (the room, the rail, the lead pane) |
| D21 | The amplitude ruling (operator 2026-12-11, "still looks the same" ×3): the operator judges the wall from ~3 m, and a 1920×1200 wall's existing content is already dense and animated — so a seasonal element that is small or faint (14 px sticker, thin 48-flake sprinkle, a sheen once every 11 s) reads as NO CHANGE even though the frame is measurably different. The rule: seasonal amplitude is set by the operator's seat, not by taste — an element that does not read in a downscaled full-frame shot has not been shipped. The near snow is therefore a storm (140 flakes, 22–54 px, bright cores, ≈56% of the frame differs from a season-less wall, ≈35% strongly) and the text it crosses must keep its contrast (lead-pane contrast 1.08× the plain wall, <1% glare). Measuring the render pipeline's own shots is not verifying the display: the operator's monitor is `card1-DP-2` (the only connected output), the wall owns it, the front console is tty0 | operator 2026-12-11; DESIGN §0 (the season up front) |
| D22 | The white-Christmas ruling (operator 2026-12-11, round five: "where are my stickers … not like flakes tho … it still doesnt awaken xmas season feelings"): amplitude alone does not make a season — a big soft disc of light is a BLOB, not a flake, and a 14 px teal sparkle in a card corner is a smudge, not a sticker. The rules: (1) a seasonal element must READ as its name from the seat — the near snow is a crisp six-armed crystal (`render.D().Flake`, thin arms and branches, bright with dark neighbors: local 5×5 variance ≈3–5k versus ≈0.3–0.6k for the blob discs that failed), not a radial glow; (2) a sticker is a star — the gold five-point topper (`render.D().Star5`, 26–44 px in the warm amber, breathing with a floor, corner top-left) is the sticker, and it is warm; (3) the season is warm — white Christmas, the wall's own palette: gold and warm-white light strings on every card's top edge (`Base.drawCardSeason`, 9 px bulbs with halos and a bright floor, a glint every ~9 s) and the rail garland idling in the same family; the cool tint stays the room's air, the season is the wall's light. Census stays OTHER 0 (the amber counter IS the season's pixels), allocation-free, nothing on a stale card | operator 2026-12-11; DESIGN §0 (the season up front) |
| D23 | The ornament-set ruling (operator 2026-12-12, round six: "it is all true but implemented poorly. The sticker is the same everywhere, it covers parts — make a nice christmas atmosphere"): a season is not one decoration stamped on every surface, and decoration that covers a reading is vandalism, not atmosphere. The rules: (1) every card of the page wears ONE ornament and no two cards wear the same one — six kinds (gold five-point star, crystal flake, gold bauble, six-point crystal star, fir tree, warm white bauble) assigned by the card's PLACE IN THE PAGE (`Base.SetOrnamentSlot`, set by the scene from the page order). A coordinate hash of the rect is rejected: on this layout recent and field share Y and nearly share X, and no divisor set (2-, 3- or 4-coordinate, searched exhaustively) gives six distinct kinds with any collision margin — the wall's own bookkeeping of who sits on it is the only collision-free source; (2) an ornament is SOLID (normal blend, `BlitSpriteTint`) — an additive one blends into the string's light and reads as not there — 18×18 px with a breathing halo (the body never fades, the twinkle does); (3) it sits in the card's TOP-RIGHT under the string's last bulb, 2 px from the card's edge (x r.W−20..r.W−2, y r.Y+13..r.Y+31): the title is left-aligned and every right-aligned reading (fact/stale tag/state pill) ends at r.W−pad = r.W−24, so the corner is provably clear — verified offline, the rightmost title-row text ink on each of the six cards ends 4–8 px left of the ornament's left edge, and the body never leaves the card (the first pass's top sat 7 px above r.Y and was clipped off the card's edge: amputated ornaments read as vandalism). The first pass's "the same everywhere" was the divisor hash colliding on the true RectPx rects (recent and field both Star6) — its one-per-kind proof had been run against stale mock rects. Chrome (Content off: the feed, like the alert band) wears the string alone. Census OTHER 0, allocation-free, nothing on a stale card | operator 2026-12-12; DESIGN §0 (the season up front) |
| D24 | The standing card lock's word is a field of the wall's OWN state (`QueueTable.LockWord`, json `lock_word`): the wall carries the queue overview's reserved `queue_lock` field (docs/contracts/queue.md; the arbiter owns the word, the `/v1/card/lock` route sets and clears it) into its snapshot and renders it beside the DRAIN countdown on the `cmdcore` stats line as a standing banner (`" · ENGINE-LOCK"`), calm when the overview's `queue_lock` is null. Internal wall state, NO cross-plane contract: the wall displays the word, it never owns it or acts on it (docs/plans/CARD_LOCK.md; the render tests pin the banner word and the null case) | operator 2026-12-13 (docs/plans/CARD_LOCK.md R1): a visible "ENGINE-LOCK" in the queue, read from the wall beside the DRAIN countdown even when nothing is queued |
| D25 | The grace shows on the running rows, and running rows never group (operator 2026-12-14/15: "make it actually show the grace running down ... let it slowly fade away" + "Count from when it is finished, while it is running do the colored vibrating, after you do the fade away" + "dont group the running ones, only same things queued should get grouped"). A RUNNING row reads COLORED AND VIBRATING (a tremor at `graceVibHz`) while the gateway reports it running. The moment the gateway STOPS reporting it running, the wall records the finish it OBSERVED and carries the row forward as a GHOST (`noteFinished`): the grace counts from that finish, and the ghost's own ink fades toward the glass over `graceSpan` (20 s) with a per-second breath (`gracePulseHz`, floored at `graceFloor` 0.35 so a finished row stays readable), then LEAVES the queue when the grace runs out. The wall does NOT read `frees_in` for the fade: the gateway's free window is a rolling estimate that does not drain on a per-second cadence a row can read (operator 2026-12-15: "you are counting grace from time of admission but it starts after inference finishes"), so the grace is counted by the wall from the finish it observed and faded over a legible wall-chosen span — the one place the wall names its own rate, because no gateway number drains. NOT a glow bar ("this is like just a glow"); both rates ride the pane's own clock at the photosensitivity cap (render.MaxPulseHz 0.5 Hz); the age column stays the run age, never the countdown. Only identical WAITING rows batch into a counted row: every running job is its own line, and every finished ghost is its own line. No core change; no cross-plane contract | operator 2026-12-15; the wall's discipline: the finish is the gateway's own fact (the row it stopped reporting), the fade span the wall's own legible rate |
| D26 | The visual overhaul (operator 2026-12-15: "PRESERVE THE ORGANIZATION / STRUCTURE but do a SERIOUS overhaul of design in terms of colors, effects, transitions etc. It looks boring, I want it polished and WOW") changes the visual language, never the structure: panes, layout and information hierarchy are untouched. Three pieces, all within the DESIGN contract (ops-room not casino, census hue palette, photosensitivity caps, ground-below-glass budget, zero-alloc draw paths): (1) a richer, more vivid but census-safe palette (`config/theme.json` — deeper indigo ground, a brighter aqua-mint running accent, a warmer gold, a cooler periwinkle room light, brighter ivory text; every color verified gray / cool-blue 150-300° / warm-amber 15-60° / crit-red only); (2) deeper glass (`internal/render/pane/glass.go` — a deeper vertical gradient, a brighter rim that catches the room's light, a stronger top highlight and bottom edge, a stronger sheen) so the panes read as slabs of lit glass with real depth; (3) a more luminous room (`internal/render/atmosphere.go` — brighter, larger aurora lights that show through the glass, stronger light shafts, a brighter passing sweep). A census constraint shaped it: an accent under-glow/wash on the lit pane's glass pushed the composite off-palette (12 px outside the palette, caught by `TestDensityFloors`), so the lit accent stays on the glass's own top-edge rule — never a bloom off the glass (also DESIGN §0's no-halo rule). No core change; no cross-plane contract | operator 2026-12-15; DESIGN §0 (the room, the glass), §3 (the color system) |

## Target interface

- **`mg3-shadowwall`** (unit `mg3-shadowwall.service`, rendered by `installer/`, `User=mg3`,
  groups `video render systemd-journal`, `--config /var/lib/mg3/shadowwall --backend gpu`,
  `Restart=always`). Flags: `--config <dir>`, `--backend gpu|software|memory`, `--vt tty1`,
  `--mock` with `--mock-variant healthy|stale|alert|offline` (demo feeder, never in the unit),
  `--probe-once` (run every collector once, print what each read, exit non-zero on any failure),
  `--frames N`, `--png <path>`, `--shot-seconds a,b --shot-prefix p`, `--analyze` (composition
  census), `--night 0..1`, `--drm-card`, `--fb-dev`. No network surface.
- **`mg3-shadowwall-roster`** (user unit, the operator's account): writes the sanitized ROSTER roster
  to `/dev/shm/mg3-shadowwall-roster/status.json` (tmpfs — the publisher rewrites it every beat, so
  it never wears the btrfs SSD) every 1 s; on a failed read it writes nothing, so the file ages and
  SESSIONS goes stale. It provisions the handoff dir setgid 2750, group `mg3` (the wall's read
  group), so the operator's account writes and the `mg3` wall reads.
- **Config:** `theme.json` and `layout.json` in `--config` (source copy `views/shadowwall/config/`,
  the running copy `/var/lib/mg3/shadowwall/`). Reloaded on SIGHUP; a parse error keeps the running
  config and logs. Production panes: `chrome.header`, `chrome.alerts`, `chrome.feed`, `command.hero`,
  `recent.list`, `web.sites`, `roster.roster`, `desk.console`, `field.console` (`backends.list` is
  registered and not placed).
- **Signals:** SIGHUP reloads config. SIGUSR1 dumps the current frame as
  `<config>/shots/HHMMSS.mmm.png` (the review evidence). SIGTERM exits cleanly (DRM master released,
  console restored).
- **VT follow:** the wall owns `tty1` (`--vt`). `cmd/mg3-shadowwall/vt.go` watches
  `/sys/class/tty/tty0/active`: leaving the wall's VT shuts the GPU backend down (CRTC back to fbcon),
  returning re-initializes it and rebuilds the scene.
- **Panes** (grid 24 x 48 under the rail; look and order: `docs/DESIGN.md` §6): rail `header`; lead
  `cmdcore` (`MG3 WALL`, the Drift message band, queue); `alerts` (WATCH and host incidents); SESSIONS
  (ROSTER, the coder roster) directly under the alert card; WEB (the sites one at a time) on the right
  over the PAYMENTS card (the `recent` list pinned to its payments source); Desk (BTC
  price and Desk's read); Field. The EVENTS feed is off the wall (2026-12-12, operator: "remove events"):
  the `events` source still publishes, but no card renders it.
- **Probe shape:** each collector fetches on its own interval, error becomes `store.Fail`, a panic is
  recovered, shutdown drains in 5 s; a collector's health reaches the journal once per transition.

## Non-goals

- No interaction, input, focus or navigation; no page rotation.
- No conversation, personas or replies; no Matrix; no outbound reporting (D6).
- No reading of worker, ROSTER's socket or any private GPU worker port; the wall reads the gateway only.
- No unit rendering, udev rules or installer logic (`installer/` owns them).
- No browser, X or Wayland stack.

## Acceptance

- `go build ./views/shadowwall/...`, `go vet`, `go test ./views/shadowwall/...` green: pane census on
  the shipped layout, integrity scan (no clipped, overprinted or sub-28 px text on any mock variant),
  zero steady-state draw allocations, privacy scan, probe fault-injection.
- Budget on the display host: 60 FPS vsync-locked, first frame under 2 s, CPU under 50% of one core
  (measured 20-45%), RSS under 250 MB (measured 214 MiB), incremental VRAM under 500 MB (measured
  +74 MiB; software fallback ~20 MB).
- A dead or absent source dims its pane and the wall stays up; SIGTERM restores the console.
- The look is judged on the running wall's own SIGUSR1 shots, and by the operator from ~3 m
  (`docs/DESIGN.md` §8).

## Provenance

The old Python wall (`the preserved tree's old Python wall`) was recoded from scratch in Go on
operator decision 2026-10-28 (the Python child retired the same day); the render spike measured +60
MiB on the card-a. Every section was rewired to a real source and the look redesigned on 2026-11-03
(`wall-2027`, merged into `main`); the operator's rulings since then are in `docs/DESIGN.md`. The
session history is in `docs/CHANGELOG.md` and git.
