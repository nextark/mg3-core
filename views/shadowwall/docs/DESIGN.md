# DESIGN.md — the glance wall's visual contract

How `views/shadowwall` looks and moves; the one reference a coder needs to change a
pane without breaking the look. What each pane shows and where its data comes from is in
`../PLAN.md`. Section numbers are cited from code comments (`DESIGN §0`, `§4`): keep them.

## 0. Art direction: the ops room

**Operator rulings that bind** (2026-11-03 to 2026-11-24):

- He reads the wall from about 3 m: nothing renders below **28 px**. The feed's row size is
  his measured minimum. A theme below it is refused (`config.FloorMicro`) and the integrity
  scan refuses any drawn string below it, on every mock variant.
- The look is an ops-room / hacker-movie wall, "a CIA operations room". Never casino, never
  video game. The show-off is the polish and the animation quality, never flashy things.
- The flame is Drift's cold fire behind the glass: alive, never a hearth. No orange, no bed
  of coals, no glow that does not move.
- A change is judged on the wall's own GPU shots (`kill -USR1` the running wall; PNGs land in
  `<config dir>/shots/`, in production `/var/lib/mg3/shadowwall/shots/`), never on mockups.
  Read the shot, not the mock; the couch look from 3 m (§8) is his.
- The structure (what goes where, §6) is right; do not reshuffle panes without his ask.

**Retired by name** (do not restore; they read as a casino or a template): oxblood ground and
red rail; corner brackets and per-pane accent bars; scanlines, drifting data grid and scan
column; footer, ticker and pop-up cards (the event stream replaced them); the clock; the
`MG3 WALL` wordmark as the hero and the state word as the hero; the heavy condensed
display face; the flame bed under the hero; embers' halos and glow on gauge tips;
placeholder rows and em-dash filler rows; a meta footer on every pane; page rotation; the
lead pane's CARD-C card line and the `RELOADS 1H` vitals (operator 2026-12-10: the line said
nothing the rail and the running rows do not, and the vitals were not useful to read —
the messages took the slot and the stats row counts what he reads for).

**Kept:** one warm family and one cool (red only for real problems), the photosensitivity
caps (§4), stale dimming with an undimmed label, dt-based motion, the "not a website
dashboard" composition rule.

**One line:** a cold dark room, panes of glass with real depth floating in it, light precise
type, one warm accent used small, numbers that move, a column of what just happened, and
nothing on screen that is not true right now.

**The room.** Near-black cold ground with a soft vignette. Over it two grid planes drawn live:
a far one (256 px, slow, a touch brighter) and a near one (64 px, faster, fainter), drifting
at different speeds under panes that hold still. Three very large soft lights drift behind
the panes on 90 to 170 s sine paths (two cool, bright enough to show through the glass; one
amber, faint). Two diagonal light shafts drift behind the panes. Once every 53 s a soft shaft
of cool light crosses the whole room: the one moving light, and everything it touches
answers it. The software fallback backend draws the room dark. The season's touch (operator
2026-12-11, "a little xmas spirit"): a layer of small cool flakes drifts DOWN behind
the glass — the ember pattern turned over, dust settling through the room's light instead of
rising in it — small and slow, the room's own light made visible, never a decoration the
palette does not hold (`render.Snow`; the turned-up pass, 2026-12-11, thickened it to 90
flakes at the operator's ask).

**The glass.** Panes are translucent so the room's light shows through: soft vertical gradient,
18 px corners, a crisp 1 px rim, a brighter line along the top edge with a soft band reaching
down, a darker line along the bottom edge. Depth is the shadow each pane casts on the room
around it (24 px out on every side, falling to nothing; `render.ShadowAround`, eight draws per
pane because each primitive is a draw call on the GPU backend), never under the pane. As the
room's light passes a pane the rim and top highlight brighten, a sheen crosses the glass, and
the shadow leans away from the light: one light, and glass, rims and shadows agree on where
it is. Every card has a head (title row a shade lighter, tracked title, a hairline rule under
it); a pane with something to say carries a luminous breathing rule on its top edge. Panes
float 16 px apart and 16 px from the canvas edge.

**The life.** Each pane has a life clock that runs only while it is live; its place on the wall
sets its stagger, so no two panes do the same thing at once and a fresh wall is quiet for a
while. On that clock, rarely and never early: a bright point runs the title rule every 41 s;
every 29 s the title glitches for 0.3 s in three beats (mint and gold echoes two pixels to each
side, then two glyphs cycling through scramble glyphs, then settling). The rail's measures
glitch every 23 s (thirds staggered), its top rules spark every 20 s, and a rail number that
changes echoes in mint and gold for its first beat. Text that arrives resolves from a scramble
left to right (`pane.DrawDecode`, 0.5 s): the feed's newest row, a card's model when it
changes, a site's name; a site's numbers count up. Working agents carry an activity trace under
their row every few seconds.

**The flame.** Behind the glass a living flame rises from the foot of the wall: a procedural
additive field (`render.FlameAt`), five octaves of value noise warped by two more, scrolling up
slowly and thinning with height, a body of the cool light with tongues of the live accent. The
GPU computes it per pixel in the fragment shader, one quad a frame; the software canvas
samples the same formulas on a 6 px grid. It breathes on a 7.3 s swell and flares on the shared
flame clock (every 13 s, burning 3.2 s on a sin² envelope). A very large slow field of shade
mixes each color pair (body indigo to violet, tongues accent to cool), and a soft band crosses
the room every 19 s. No hue the palette does not hold. Its mean strength is sized never to lift
the room above the glass: the cards stay the lighter plane (§2). On the same episode clock,
licks of flame stand under the glyphs, the homes one after another, so the flame burns here
and there, never everywhere: mint under the lead title, the message band's drift (the
card-that-answers' home, re-homed 2026-12-10) and the rail's
measure (a different third each episode), gold under the unseen-order count, red under a BAD
alert. Sparse cool embers drift up. None of it carries information except the arrivals.
Knobs, should they ever move: `render.flameBase` (0.5, accepted by the operator 2026-11-03) and
the ramp in `FlameField`'s color mix; both are under the glass budget tests
(`flamefield_test.go`, `hierarchy_test.go`).

**The rail.** The header is the one opaque plane and the loudest thing on the wall. Per third: a
segmented ring gauge with its number inside, the identity label with what the card has loaded
beside it, the two numbers worth glancing for, the third's measure in its biggest face and a
scrolling tail. The measure is a GPU's TOTAL tok/s across the concurrent slots it is
serving now (operator 2026-12-10). The wall uses the gateway's trailing live
aggregate as soon as tokens stream. When there is no sample it falls back to
the newest finished generation and the rates of the generations whose decode spans
overlap it. A generation of a model since unloaded says nothing
about the card today. Or the host's load. A card held with nothing loaded
names its holder where the rate would be and the lease phase (ACTIVE, PARKED) beside the label.
A render job running a card (a queue row of kind render, core/control/queue/PLAN.md C.6) speaks for it: the
tag beside the label names its executor and its model, `WORKER · RENDER-MODEL`, and the measure is its
last progress rate, one decimal, in its own unit, `1.8 IT/S` or `3.4 S/IT`, at the LLM rate's sizes
and colours (an em dash until its first progress report). Everything on the rail he reads stands at the detail tier or above, except the units at the floor,
and never in the dim text (operator 2026-11-25: the model label was gray on black and could not be
read): the label row (identity and loaded model or lease phase) and the ring's number at T2 detail
(34); the identity, the numbers pair and the units in the third's ink (its identity tint carried in
the text, `inkTint`, so the SYS cool holds 7:1 on the rail); the loaded model, the lease phase and
a holder's name in the text (11:1). Only an absent fact, an em dash, stays dim. The rail carries no
freshness word and no count of stale sources: a count with no name says nothing (operator
2026-11-25); a stale source is named on its own pane and in the feed (§5). Each third's top rule
carries its identity tint; while any alert is BAD it turns red end to end, the cue that reads from
across the room. The season's touch on the rail (operator 2026-12-11): a string of small lights
hung along the rail's bottom edge under the instruments — each light in the palette's own hues
(the rail's identity tints and the warm accent, mixed back toward the room's cool light so no
light ever reads as a hue the wall does not hold), breathing on its own slow sine out of phase
with its neighbors, and dimming with the thirds above it (a stale source takes its light with
it). The string stands through an alarm too — the rule turns red, the lights keep burning.
Small and few: a string of lights, never a marquee, never casino. The turned-up passes (2026-12-11,
the operator: "Turn it up") doubled the string (41 lights at 10 px with a stronger halo, hung on a
faint wire that sags in a shallow parabola between its ends), at the operator's ask — still one
string, still the palette's own hues. A shimmer travels the wire on its own slow clock, and the
light of a closure still fresh (younger than three seconds) flares once as it joins the string. And
since Root's answer the same day, the lights ARE the
board's closure log (Root's gimmick, 2026-12-11): each light is one real closure — a finished
generation, palette-hued by the project it closed on — and the dark ones stay dark; the log is
computed once per refresh, never per frame, so the string reads as the board's recent weather
and behaves as a log.

**The season up front (operator 2026-12-11, six rounds: "you could put the snow up front …
decorate cards themselves … think stickers … it's HARDLY changed", "still looks the same" ×3,
"where are my stickers … not like flakes tho … it still doesnt awaken xmas season feelings", then
"it is all true but implemented poorly. The sticker is the same everywhere, it covers parts —
make a nice christmas atmosphere").** The wall's festive register is WHITE CHRISTMAS, the wall's
own palette: the warm amber (`Notable`) and the near-white silver — snow, gold lights,
ornaments. The far snowfall stays behind the glass; the NEAR layer (`render.SnowFront`, 140
flakes in front of the panes) falls as CRISP six-armed snowflake crystals (`render.D().Flake`,
14–24 px, tinted toward white, a faint halo of the room's own light around each) — the first
pass's big soft glow discs read as light blobs from the seat, so the flake is a thin crystal:
bright with dark neighbors. Every card's top edge wears a string of small warm lights
(`Base.drawCardString`): gold and warm-white bulbs of 9 px on a faint wire, a bright floor (a
string that dims to near-dark reads as not there), and a glint crossing the string every ~9 s.
And every card wears ONE ornament — never the same one on every card: each card of the
page wears one of six kinds (gold five-point star, crystal flake, gold bauble, six-point
crystal star, fir tree, warm white bauble — `Base.ornaments`), and the kind is assigned by
the card's PLACE IN THE PAGE (`SetOrnamentSlot`, set by the scene from the page order —
the scene's bookkeeping of who sits on the wall, not a hash of the rect: a divisor hash of
the layout's rects cannot be made collision-free on this wall, recent and field share Y and
nearly share X, and every divisor set found put two cards on the same kind). An ornament is
SOLID (normal blend, `BlitSpriteTint`) — an additive one blends into the string's light and
reads as not there — 18×18 px with a breathing halo (the life is in the twinkle, not the
body: the ornament never fades), at the card's TOP-RIGHT under the string's last bulb, 2 px
from the card's edge: the zone no reading reaches (the title is left-aligned, every
right-aligned fact/stale tag/state pill ends at `r.W−pad`, so the rightmost pad and the
corner under the last bulb are clear — verified offline: the rightmost title-row text ink on
each of the six cards ends 4–8 px left of the ornament's left edge). The first pass's
"it covers parts" was the ornament hanging over the title with its top clipped off the
card's edge; the sixth pass hangs it in the clear pad where nothing is written.
The rail's own garland idles in the same family. Status surfaces (the alert band and the
event feed — chrome, `Content` off) wear the string but no ornament — they are reports, not
cards to dress. All of it stays in the palette
(census OTHER 0), allocation-free (crystals, stars, baubles and trees built once at init; the
zero-alloc lock holds), and nothing on a stale card (a dead source is still — §5).

**The lead pane.** `MG3 WALL` is the title; the state sits on the title row as a dot and a
word (the dot breathes while answering). Under the title row is the message band: the Drift
drift's home since the CARD-C line came out (operator 2026-12-10 — the card was "boring and
formal"), and since 2026-12-11 the home of Root's MOTD as well (operator: "let root put MOTD
every day as she chooses" — Root writes one line per day to the handoff file; the band shows
it while it stands and falls back to the drift when she has written nothing; a day without a
line is her choice, never a stale source). One canonical short message from `pane/legacy`
appears every 27 s and drifts slowly
left to right in the display face at the detail tier, over a flame lick on the shared clock
(the card-that-answers' home, re-homed here), at the fade envelope's strength; the schedule is
deterministic and budgeted (duty < 25%, never wallpaper), and at rest the band holds nothing —
the pane's own news is the title and the queue. Every band line arrives by decode (the
turned-up pass, 2026-12-11): glyphs resolve left to right from a scramble over the arrival's
first fifth (`pane.DrawDecode`, the wall's own hackery register), then hold, then fade. A line
that does not fit the band at the detail tier drops to the micro tier (the 28 px floor); a line
that does not fit even there WRAPS to at most two micro lines and the band grows by the extra
line (the band's fit ladder, 2026-12-11 — Root's MOTD can run longer than a drift message). The
ladder never shrinks below the floor and never carries a third line: whatever the band cannot
hold in two micro lines is capped on the second (fitment discipline, DESIGN §2), and the queue
below adapts to what the band took — the layout never moves.
hackery on the drift (operator 2026-12-11,
"a little drift flame … some hackery gimmicks"): while a message drifts, a small cool burn
stands at its leading edge on the message's own envelope and flicker — the flame answering the
room's one literary moment, travelling with the words and dying with them (additive light
beside the glyphs, never a halo on them), the band's steady lick remaining the room's. The rest is the queue: running jobs first, each
named by the card's loaded backend model — the same string the
rail's header shows, which carries the card (`MODEL-B`, `MODEL-A-35B-512K`) — or the
card alone when the gateway reported no model for it (the row's color is what says it runs; the word
need not repeat it, operator 2026-12-08), then
the waiting ones, `WAITING` with the hold in plain words (`KV KEPT`, `CARD-C OFFLINE`, `BATCH FIRST`,
`NEEDS ROOM` for a prompt that fits none of the free entries, `DEPLOY HOLD` while a deploy's freeze
stands, `P1 FIRST` when a free entry is kept for queued band-1 work, `BETTER CARD` when the job waits for
an earlier entry of its chain that band-5 work is about to leave; an unknown word shows as itself, and a test holds every hold of `shared/spec/job-queue-rows.json`
to having words; a render job no executor slot waits for reads `NO EXECUTOR`); each
row is who it is for (the queue row's `subject`, else the persona, else `—`; a render row is its
model and, while it runs, its step of steps, `RENDER-MODEL 12/30`), its priority band and the time run or
waited; identical jobs batch into one row with a count, `xN` (operator 2026-12-02). The routing capability
(`llm.chat`) is never shown. The stats sit on the queue's title row: `n RUNNING · n WAITING`,
then the countdowns that answer "when" — the queue's own earliest advisory start (`NEXT 3m`,
INV-queue-16's estimator window, read from the overview's `jobs`) and the standing deploy
drain's deadline (`DRAIN 10m`, INV-queue-24, read from `GET /v1/queue/drain`). Each segment
appears only when it has something true to say, and when the row cannot hold them all the
advisory window gives way first: a freeze holds the whole queue. The wall never computes a
start or a deadline. The reloads count and the average job time came out (operator
2026-12-10: the line was not useful to read).

**The feed (EVENTS).** Real events only (`adapt.EventTracker`). A standing Desk failure (`Desk DOWN`:
the desk's page has not answered for 10 minutes) holds the head in red until it clears (state, not news,
so a restart cannot lose it; `Desk DEGRADED` and `Desk MIRROR STALE`, amber, are news when they
begin and do not stand); under it an entry the queue reports free past its idle-with-work alarm
while a job that could run on it waits holds a standing warn row, `card-b IDLE WITH WORK · GUARD P3 ·
NONE` (the entry as the wall names it, the waiting job's persona and band, the queue's word for its
hold; `NONE`: nothing explains the wait), aged from the spell's start, until the entry takes work
(core/control/queue/PLAN.md R9; only while the queue's own read is fresh); under those a source that is not
fresh holds a standing warn row naming its feed, `Desk FEED STALE`, aged from its last good read,
until it reads again (§5). Below it newest first, a relative age on every row, repeats folded into a
count, a long name broken onto a second line (never after a separator, never between a number
and its unit). Every measured generation is a row (what answered, tokens, speed, at its real
time; a render generation its card, executor, model, steps and rate,
`card-b · WORKER · RENDER-MODEL · 30 STEPS · 1.8 IT/S`, core/control/queue/PLAN.md C.6). The newest rows that fit whole are shown, a new one slides in at the top; what no longer
fits is counted at the foot (`+5 EARLIER`). It never crawls.

**The alert pane.** Top of the middle column, one line that gives way to the next in two beats,
most severe first, newest first within a severity (an unknown severity reads as critical, never
understated). WATCH tripwire incidents (`WATCH <CLASS>` over `host · age · subject`) lead it and
stand while the incident is open, however old. It holds its own slot and is always on screen:
alerts can stand for days, so an overlay would hide what it covered.

**Orders.** The pane cycles ORDERS / INQUIRIES / PAYMENTS (12 s hold each; news holds the cycle).
A standing line at its foot on every page, `N OPEN ORDER(S) · OLDEST age` in amber, from the shop
feed's own time. The unseen-order count is the hero only while there is one. No names, no
addresses, no mailbox content ever cross. Short row lists take an even pitch up to a line and a
half: a card breathes, it never holds a hole.

**Empty is one calm line:** `QUEUE CLEAR`, `NO SESSIONS`, `NOTHING YET`, `ALL CLEAR`, `NO ORDERS`.
Never rows of placeholders; an absent fact in a row of facts is an em dash. `ALL CLEAR` is a claim
about current readings: with a source behind it stale the pane says `ALERTS NOT CHECKED`. Rows
that do not fit are counted (`+3 MORE`, `7 OF 11`), never dropped silently.

**Instruments.** A ring gauge is a baked annulus track with a continuous lit arc from twelve
o'clock ending in a brighter cap, never a row of dots. A card's memory ring is neutral at any
level (a resident model filling its card is the design). A reading carries its heat: a
temperature runs cool → text → amber → coral → red over its degrees (`pane.GPUTempRamp`,
`pane.CPUTempRamp`) on its own digits; a load ring keeps its tint to half and heats from there;
at 90 or more a ring and its number shake up to 1.6 px on two frequencies that never align and the
ring sends a pulse every 2.6 s. A measure that changes flashes toward white and settles in half a
second. A tail ends in a dot at its newest sample, is a bright line with a short glow beneath it,
four pixels per column; a rate's tail has a zero floor so a steady rate is a steady height.

## 1. Viewing context

- **Distance ~3 m**, standing or seated; read in glances of 1-3 s, not studied.
- **Always-on** in a living space: dark theme, low glare, no bright full-screen fields.
- **Ambient light varies**: the theme holds >= 7:1 contrast for primary content, >= 4.5:1 for
  secondary, by day and night (§3, the night light).
- Display-only (PLAN D2): no cursor, hover, focus or scroll. Everything fits or cycles.

## 2. Information hierarchy (three tiers)

| Tier | Role | px @1200p | Face | Examples |
|---|---|---|---|---|
| **T1 value** | the rail's numbers | up to 64 | Mono Medium | `59° · 326W`, `60.1 T/S` |
| **T1 lead** | what you glance for | 56, fit ladder below | Condensed Light | the work being answered, the unseen-order count |
| **T2 strip** | a loud line | 56 | Sans Medium | the alert headline |
| **T2 detail** | rows you read | 34 | Sans / Mono | feed rows, agent rows, what is running |
| **T3 title** | a pane's quiet name | 30 tracked | Sans Medium | `ORDERS`, `SESSIONS` |
| **T3 micro** | **the floor** | 28 | Sans / Mono | labels, table rows, ages |

- If content cannot be legible at its tier's floor it moves up a tier (fewer items, bigger) or is
  dropped, never shrunk.
- At most ~40 simultaneous text elements. Glanceability dies from density, not missing data.
- Numbers are typographic heroes: tabular figures, unit suffixes small and quieter than their
  number (on the rail in the third's ink, never the dim text), deltas colored by semantics; a
  number that matters is never smaller than its label.
- Time is relative (`3m ago`, `since 09:14`), never raw epoch or full-precision timestamps at T1/T2.

## 3. Color system (semantic, not decorative)

One palette, `config/theme.json`: night ink with an indigo tilt for ground and glass, lavender-steel
neutrals for quiet text, ivory for what is read, periwinkle for the room's light.

| Meaning | Role | Use |
|---|---|---|
| OK / nominal | warm white (`text`) | default state |
| Active / working | aqua-mint (`active`) | the rail's rates, answering dot, working agent, lit rule, arrival tick |
| Notable | amber (`notable`) | good news, used small: an order, payment, inquiry, the NEW count |
| Warn | coral (`warn`) | degraded, elevated, a failed unit |
| Crit | red (`crit`) | incidents and failures that need a person now |
| Stale / absent | dimmed pane (content fades toward slate, `stale`) + its label in coral (`warn`) | data source dead or missing |
| Heat | cool → text → amber → coral → red | a temperature over its degrees, a load ring over its share |
| Identity | cool blue (`cool`) and its silver | the rail's SYS and second card; nowhere else |
| Structure | ink surfaces, 1 px hairlines | chrome |

Amber → coral → red reads as heat (the hotter, the worse), the mint outside it for what is simply
alive; ANSWERING and FAIL never share a color and neither does money. **Color never carries meaning
alone** (also shape, icon, label or position). **Red is reserved** for real problems. Saturation
stays moderate; no neon field larger than a hero number.

**The night light.** The wall owns the whole frame, so last in the frame the room and panes are
multiplied by the color of a blackbody (`render.Kelvin`, white at 6500 K) on the theme's schedule
(`theme.night`: `from`, `to` as clock times that may cross midnight, `kelvin`, `ramp_minutes` for a
linear fade at each edge). Shipped: 19:00 to 07:00 at 3600 K, 45-minute ramps. One multiplicative
quad on the GPU, per pixel in software. The palette's meaning and the contrast floors survive
because every channel scales together. Mock and review runs show the day palette unless `--night`
holds a strength.

## 4. Motion design (smooth, purposeful)

Motion signals change and keeps the wall alive; never decorative noise.

| Motion | Spec |
|---|---|
| State change | number tweens 300-600 ms ease-out cubic; status color cross-fade 200 ms |
| View transitions | 400-700 ms slide + fade ease-in-out, a hold of 12 s or more per view; never a hard cut |
| Reveal at start | panes rise and fade in, rail first, each 70 ms after the one before, 0.7 s each |
| Ambient liveness | <= 1 slow loop (<= 0.5 Hz) per pane region (breathing dot, rule, glass highlight, drifting tail, the 2.6 s ring pulse past 90) plus the room's light (53 s) and embers. No halos, no crawl |
| Rare moments | per pane on its staggered clock, never early: rule spark 41 s (1.2 s), title glitch 29 s (0.3 s, three beats), rail glitch 23 s (0.25 s), rail spark 20 s, flame licks on the 13 s episode clock. A glitch is 18 frames at most |
| Arrivals | a new row, model or name resolves from a scramble (0.5 s), a site's numbers count up (0.8 s), a changed rail number echoes in two hues (0.4 s), a new feed row slides in with an accent tick and settles from white, the lead changes in two beats (old line rises out, new one decodes in; never two lines over each other) |

Hard rules:

- **All animation is dt-based** (identical at 30 and 60 fps), with explicit easing; no linear-only entrances.
- **Photosensitivity:** no strobing; no full-screen luminance change more than 3 times per second;
  nothing alternates at 2-60 Hz across a large region (the tween engine's `FlipGuard` caps it).
- **No gratuitous motion:** a change with no informational value does not move.

## 5. Staleness and failure affordances

- A pane whose source is stale or absent **dims to ~45% luminance via a 200 ms cross-fade** (never a
  hard flip), shows a `STALE · nS` label at T3 size undimmed in the warn tone on its title row
  (3 m legibility beats uniform dimming; the slate it fades toward holds about 2:1 and is never a
  label's color) and keeps its last values in gray. A stale source never blanks or crashes the wall.
- A source behind a pane that does not dim it is still named there: Desk dims with the desk
  (`market`) and names Desk's own state (`desk`, its health answer and mirror) as `STALE · 41m` on its
  title row while the live prices stay bright. What that state says is named there too: `DOWN · 12m`
  in the alarm color (even while the desk is stale with it), `DEGRADED` or `MIRROR STALE` in the warn tone.
- **A stale source is named, never counted** (operator 2026-11-25). Every source that is not fresh
  holds one standing warn row in the feed, `<NAME> FEED STALE` (the name the wall gives it:
  `Desk`, `Desk DESK`, `SESSIONS`, `ORDERS`, `SYS`, else the domain), aged from its last good read;
  one that never published is named once the wall has run past the BAD age without it. A source
  back after BAD is one row of news, `<NAME> FEED BACK`; a blip that never reached BAD leaves none.
  Nothing anywhere shows a number of stale sources.
- The wall is never fully blank while running; a global "no data" state is calm and labeled.
  Startup is a designed boot page, then the first real frame, not a black flash.

## 6. Layout

Fixed canvas 1920x1200, a 24 x 48 module grid with a 16 px gutter (`config/layout.json`; exactly one
page, a layout with more is refused). Three columns under the rail (6 rows):

- **Left, 10 of 24:** the lead pane (message band and queue, rows 6-28) over Desk beside Field (rows 28-48).
- **Middle, 7:** the alert pane (WATCH) at the very top, then SESSIONS (the coder roster, rows 14-48).
- **Right, 7:** WEB on top (rows 6-27), the PAYMENTS card below (rows 27-48). The EVENTS feed is
  off the wall (2026-12-12); the right column is WEB over PAYMENTS, not the old EVENTS-over-AGENTS.

WEB pages, in order (12 s each): SITE-A (the main page: countries, media, payments), SITE-TOURS,
SITE-C SITE-C (`VISITS NO FEED`, it has no analytics key), SITE-D with SITE-E on one page,
SITE-F. Desk shows BTC only: the live price large, then Desk's read (call, targets, frame);
the other symbol was removed so the rest is bigger (operator 2026-11-24).

## 7. Typography

Fira, named per role in `theme.json` (`file.ttf` or `file.ttf#Instance` for a variable font; system
fonts, never vendored): Fira Sans Condensed Light for the lead and heroes (the register of a briefing
screen); Fira Sans Medium for titles, labels and read rows; Fira Code Retina for data and Fira Code
Medium for the rail's numbers. Numbers sit in the mono face so columns hold when values change.
Labels are short and uppercase; a pane's title is tracked and dim. The heavy display face read as a
sports board; Adwaita was even but characterless.

## 8. Readability checklist (the operator runs it from ~3 m)

- [ ] Every T1 element readable at a glance without leaning in; every T2 within ~2 s.
- [ ] No element violates its tier's size floor; nothing is smaller than he can read.
- [ ] Overall state (fine / warn / crit) inferable in under 1 s from color and shape.
- [ ] Red appears only for real problems.
- [ ] No strobing or large-area flashing while content animates (observe 60 s).
- [ ] Numbers legible: no collisions or clipping; tabular alignment holds as values change.
- [ ] Stale panes unmistakable (gray + warn label), the `STALE · nS` label legible under ~45% dimming;
      every stale source named in the feed, no count of them anywhere.
- [ ] Night variant holds the same checklist.
- [ ] The wall looks intentional: consistent spacing rhythm, aligned edges, no orphan labels.

## 9. Where the knobs are

- Colors, type scale, motion durations, fonts, night light: `config/theme.json`. Pane order, rects,
  options: `config/layout.json`. Both hot-reload on SIGHUP; a bad file keeps the running one and logs.
  The running wall reads `/var/lib/mg3/shadowwall/`, a copy of `config/`; install the copy with the
  binary when the loader's shape changes.
- A new pane is one package under `internal/render/pane/<name>/` plus its kind in
  `config.KnownPaneKinds` and `cmd/mg3-shadowwall/scene.go`; build on `pane.Base`, `pane.Carousel`,
  `pane.DrawDecode`, the heat ramps. Keep every draw path at zero steady-state allocations
  (`TestDrawPathAllocsZero`) and run `go test ./views/shadowwall/...`: the integrity scan, the density
  and hierarchy gates and the scene census fail a pane that clips, collides or drops under the floor.
- Review without live data: `--mock --mock-variant healthy|stale|alert|offline --backend memory --png out.png`.
