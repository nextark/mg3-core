# TODO — views/shadowwall

Legend: `[ ]` open · `[~]` in progress · `[!]` blocked · `[?]` operator decision

One code change waits on Desk (M1); the rest is live observations and decisions that are the
operator's or outside mg3. The wall is live and every pane reads a real source (`PLAN.md`).

## Waiting on Desk
- [ ] M1 Desk's "packet 2" replaces the health answer and the mirror files with one request.
      `internal/probe/deskmon` is the only package that knows the sources (D14); change it and the
      `adapt.FromDesk` thresholds only if the contract's numbers change. **Owns:**
      `views/shadowwall/internal/probe/deskmon/`.

## Waiting on a live observation
- [ ] H1 The reworked rail and stale naming (2026-11-25, `docs/DESIGN.md` §0 The rail, §5) on the
      running wall's own shot. Proven offline on mock shots only. After the deploy, `SIGUSR1` the
      running `mg3-shadowwall` and read the PNG: each card's model or lease phase at 34 px in the
      text, no freshness word in the SYS card, and any stale source named on its pane and as a
      `<NAME> FEED STALE` row in EVENTS.
      **Acceptance:** the shot shows all three; the operator reads the model labels from his seat.
      **Owns:** none (a signal to the live wall after the parent's deploy).
- [ ] H2 The Desk probe on the host after the deploy (2026-11-25 move to host-a): the journal has no
      `deskmon: ... unavailable` line, and the Desk pane's title row shows `READ <age>` (or the
      Desk state it names: `DOWN`, `DEGRADED`, `MIRROR STALE`), not `STALE`. **Acceptance:** the
      running wall's own shot agrees with `GET http://127.0.0.1:8000/healthz`. **Owns:** none.
- [ ] M20.2 The wall's own shot with no incident standing. Send `SIGUSR1` to the running
      `mg3-shadowwall` on a day with no open incident (none has been open since 2026-11-17 22:51) and
      read the new PNG in `/var/lib/mg3/shadowwall/shots/`: the alert pane must read `ALL CLEAR`
      (or `ALERTS NOT CHECKED` if a source is stale), not a stale WATCH row. The standing half was
      read 2026-11-12 (`WATCH THERMAL CRITICAL` headed the pane).
      **Acceptance:** the shot shows the calm line and no WATCH row.  **Owns:** none (a signal to the live wall).
- [ ] VT1 VT follow on the box. `cmd/mg3-shadowwall/vt.go` releases the display when the active VT
      leaves `tty1` and takes it back on return; it is proven by build and tests only. Needs the
      operator's Ctrl+Alt+F2 then back to F1 on the wall machine.
      **Acceptance:** F2 shows a console, F1 returns the wall within a second, the journal logs the
      release and the re-init, no DRM error.  **Owns:** `views/shadowwall/cmd/mg3-shadowwall/vt.go`
      (a fix only if the keypress shows a fault).
- [ ] C1 The reworked lead pane (2026-12-10, `docs/DESIGN.md` §0 The lead pane) on the running
      wall's own shot: the CARD-C line gone, a Drift message drifting the band under the title
      (display face, flame lick, ~1 message per 27 s), the QUEUE title row reading
      `n RUNNING · n WAITING` with `NEXT <t>` counting down (and `DRAIN <t>` while a freeze
      stands). Proven offline on mock shots only. After the deploy, `SIGUSR1` the running
      `mg3-shadowwall` and read the PNG in `/var/lib/mg3/shadowwall/shots/`.
      **Acceptance:** the shot shows the message band and the countdown stats; the operator reads
      the card from his seat and judges the decoration.  **Owns:** none (a signal to the live wall
      after the deploy).
- [ ] C2 Verify the running rail shows model-b's gateway-supplied tok/s before
      the turn completes and the card-a's aggregate under concurrent decode.
      Offline coverage includes the live aggregate, per-card attribution, the
      finished-generation fallback and render-rate precedence.
- [ ] C3 The festive pass (2026-12-11, `docs/DESIGN.md` §0 the room / the rail / the lead pane,
      `PLAN.md` D15) on the running wall's own shot: the garland of lights along the rail's bottom
      edge (palette hues, out-of-phase breath, dimming with stale thirds, standing through an
      alarm), the sparse snowfall behind the glass, and the cool burn at the drifting message's
      leading edge. Deployed and shot-verified offline+live; the operator's couch judgment is the
      remaining half. `SIGUSR1` the running `mg3-shadowwall` and read the PNG in
      `/var/lib/mg3/shadowwall/shots/` (the message band only shows inside its 5 s window each
      27 s; the flame burn rides the message's own envelope).
      **Acceptance:** the operator reads the lights, the snow and the echo from his seat and
      judges the season.  **Owns:** none (a signal to the live wall).
- [ ] C4 Root's MOTD on the live wall (2026-12-11, `PLAN.md` D17, `docs/DESIGN.md` §0 the lead
      pane): Root writes her daily line to `/dev/shm/mg3-shadowwall-motd/motd.json`
      (`{"version":1,"text":"<line>","by":"root"}`); the wall reads it once a minute and the band
      shows it (decoding in) while it stands, falling back to the Drift drift when she has
      written nothing. A line too wide for the band drops to the micro tier and WRAPS to at most
      two micro lines (the band grows by the extra line, the queue below adapts) — never an
      ellipsis for a line that fits two (`PLAN.md` D19, `TestBandWrapsRootsFullLine`). Proven
      offline (`motdmon` tests, `TestMOTDOutcanksTheDrift`); the live
      half is Root's first line. **Acceptance:** the band shows Root's line in full after she
      writes one, and the drift again after the file goes away.  **Owns:** `views/shadowwall/internal/probe/motdmon/`
      (a fix only if the read misbehaves).
- [ ] C5 Root's garland gimmick on the live wall (2026-12-11, `PLAN.md` D18,
      `docs/DESIGN.md` §0 the rail): the rail's lights are the board's closure log —
      each light one real closure, palette-hued by the project it closed on, the dark
      ones staying dark; computed once per refresh (`observeClosures`, domain
      `closures`), never per frame. Proven offline (`TestGarlandIsTheClosureLog`); the
      live half is the board's own closures. **Acceptance:** the string shows the
      board's recent closures as lights, hue by project, and goes dark with it.
      **Owns:** `views/shadowwall/internal/probe/adapt/events.go` (a fix only if the
      log misbehaves).
- [ ] C6 The season up front at WHITE-CHRISTMAS amplitude on the live wall (2026-12-11, `PLAN.md`
      D20+D21+D22, `docs/DESIGN.md` §0 the room): the near snowfall crossing in front of the
      panes as CRISP six-armed crystals (`render.D().Flake`, not the blob discs the operator
      rejected), a gold star topper in every card's corner (`render.D().Star5`, the sticker at
      last), a string of warm gold/white lights on every card's top edge
      (`Base.drawCardSeason`), and the rail garland idling in the same warm family. The white-
      Christmas ruling (D22): amplitude alone does not make a season — a seasonal element must
      READ as its name from the seat (a flake is a crystal, a sticker is a star, and the
      season is warm: gold and near-white, the wall's own palette). Proven offline and live
      (census OTHER 0, zero-alloc lock, density and integrity floors green; live wall: the
      corner star stands ≈240–490 bright px, the lead card's string row ≈745, the flakes read
      as crystals at local variance ≈3.3k). The live half is the operator's seat.
      **Acceptance:** the operator sees real flakes, the gold stars, and the light strings
      from his seat. **Owns:** none (a signal to the live wall after the deploy).

- [ ] C7 The ornament set on the live wall (2026-12-12, `PLAN.md` D23, `docs/DESIGN.md` §0):
       the fifth pass's "the sticker is the same everywhere, it covers parts" was real on the
       true `RectPx` rects — the divisor hash put recent and field on the same kind (its
       one-per-kind proof had run against stale mock rects) and the ornament's top sat 7 px
       above the card top, clipped off by the pane's own clip (amputated). The fix: the kind
       is the card's place in the page (`Base.SetOrnamentSlot`, scene-assigned), the body is
       18×18 in the clear pad corner under the string's last bulb (rightmost title-row text
       ends 4–8 px left of its left edge, verified offline), chrome (the feed, like the alert
       band) wears the string alone. Census OTHER 0, zero-alloc lock, density and integrity
       floors green offline. The live half is the operator's seat: six distinct ornaments,
       none covering a reading, none clipped.
       **Owns:** `views/shadowwall/internal/render/pane/instrument.go`,
       `views/shadowwall/internal/render/pane/pane.go`,
       `views/shadowwall/cmd/mg3-shadowwall/scene.go`.

 - [ ] C8 The SESSIONS reflow on the live wall (2026-12-12, operator: "Rename AGENTS card to
       SESSIONS … put it center center under watch, place the web and payments in the right
       swapping with agents, remove events"): the AGENTS card is SESSIONS (the live ROSTER coder
       roster: agent, workspace, what it is on, state dot); it moves to the middle column
       under the WATCH alert card; the right column is WEB over a dedicated PAYMENTS card
       (the `recent` pane's new `options.view` pin); the EVENTS feed is off the wall.
       Tiling, the pinned PAYMENTS title (not cycling), and the empty old-feed slot verified
       on mock shots; census OTHER 0, 28 suites, integrity 0/0, shadow_check ok. The live
       half is the operator's seat: SESSIONS under WATCH, WEB + PAYMENTS on the right, no EVENTS.
       **Owns:** `views/shadowwall/config/layout.json`,
       `views/shadowwall/internal/render/pane/roster/roster.go`,
       `views/shadowwall/internal/render/pane/recent/list.go`,
       `views/shadowwall/internal/probe/adapt/events.go`,
       `views/shadowwall/cmd/mg3-shadowwall/scene.go`.

 - [ ] C9 The standing card lock's word on the live wall (2026-12-13, `PLAN.md` D24,
        `docs/plans/CARD_LOCK.md` R1): `mg3-lock <engine>` makes the lock's
        `<ENGINE>-LOCK` word stand beside the DRAIN countdown on the `cmdcore`
        queue stats line — the overview's `queue_lock` carried into the wall's
        own `QueueTable.LockWord` (internal state, no cross-plane contract),
        calm when null. Proven offline (`cmdcore` render tests: the banner word
        when set, nothing when null; the `gwmon`/`adapt`/`state` carry tests).
        The live half: `SIGUSR1` the running `mg3-shadowwall` with a lock
        standing (`GET /v1/queue` → `queue_lock == "<ENGINE>-LOCK"`) and read
        the PNG in `/var/lib/mg3/shadowwall/shots/`; the word stands beside the
        DRAIN countdown, and is gone after `mg3-unlock`.
        **Owns:** none (a signal to the live wall after the parent's deploy).

  - [ ] C10 The grace fade on the running rows + ungrouped running rows on the
        live wall (2026-12-14, `PLAN.md` D25): a running row wears its grace as
        light that slowly fades away — the overview's `cards[].frees_in`
        advisory free window (INV-queue-16) sets the drain span when named, the
        wall's default otherwise; `noteGrace`/`graceBrightness` advance the fade
        on the wall-clock every frame, the row dimming toward the glass as the
        light runs out. The age column stays the run age, never the countdown;
        running rows never batch (each is its own live job), only identical
        WAITING rows collapse into a counted row. Proven offline (`cmdcore`: the
        grace clock's carry, the wall-clock drain, the grouping rule; the
        `gwmon`/`adapt` carry tests; two mock shots a span apart show the row's
        light draining). The live half: `SIGUSR1` the running `mg3-shadowwall`
        while jobs are running and read the PNG in `/var/lib/mg3/shadowwall/shots/`
        — the running rows show their grace fading, each on its own line.
        **Owns:** none (a signal to deploy).

## Resolved investigations
- [x] W1 (2026-12-16) The card-a "total decode" readout looks degraded while model-demo runs
      (operator: used to see 500–1000 tok/s, now rarely over 500/600; suspected a single slot
      or parked-KV drag). **Resolved: the wall is correct — it already shows the TOTAL across
      the card-a's concurrent slots, not a single slot.** The live path reads the gateway's
      per-entry `live_decode_tps` (`gwmon.go` → `adapt/host.go` `backendRow`, which overrides the
      finished-generation fallback when >0); that aggregate is by design the SUM of the entry's
      concurrent slots (`core/control/queue/liverate.go`: "the aggregate IS the sum of the entry's
      concurrent slots (every slot's tokens stamp the same entry)"), fed one tick per `wire.Chunk`
      (one token per chunk, `stream_listener.go`). Live proof 2026-12-16: with 2 model-demo jobs on the
      card-a the readout was 425–526 tok/s — above the solo ceiling (~396) and ≈2× the batched
      per-slot rate (~210–260), i.e. the sum of both slots. The card-b (1 job) read 111.8, matching
      its per-job 100–276 — confirming the tracker counts tokens, not batches. The lower number is
      the workload (2 concurrent slots now vs 3 before: 3×~210–260 ≈ 630–780 is the "500–1000" the
      operator used to see). The host-b waybar counter "reads better" because it is a different metric:
      `hypr-host-c-gpu`/`gpu_status.py` reads `recent_generations[].decode_tps` — the most recent
      COMPLETED job's solo rate (~560 warm model-demo), not the live cross-slot total. No wall change
      needed. Parked-KV rows (17, avg 272 tok/s) are finished-generation data and do not feed the
      live aggregate. **Owns:** none.

## Deferred / open
- [?] The wall judged from ~3 m against `docs/DESIGN.md` §8. Until then it is judged on its own
      SIGUSR1 shots only; failing rows become tuning items here. Owner: operator. Expiry: his ruling
      after the couch read.
- [?] Rates for image and video work (diffusion `it/s`, seconds per frame) on the rail. The wall
      never reads worker and the gateway shows only the lease, so worker would have to publish a
      status file the way ROSTER does, e.g. `/var/lib/mg3/shadowwall/worker/status.json` (mode 640,
      group mg3, atomic, every 2 s while a job runs, `{"version":1,"at":"<RFC3339>","jobs":[{"card":"card-b","model":"RENDER-MODEL","step":12,"steps":30,"rate":3.2,"unit":"it/s"}]}`).
      The reader is a day's work once a publisher exists and is not built ahead of one. Meanwhile the
      rail names the holder and the lease phase. Owner: operator (worker side, outside mg3). Expiry:
      worker publishes such a file or he drops the ask.
- [?] SITE-C's visit feed and the open shop order's amount: no feed carries either, so WEB
      shows `VISITS NO FEED` for Site-c and ORDERS shows `N OPEN ORDER(S)` without an amount. Both
      are producers in `/var/lib/mg3/feeds` (outside mg3). Owner: operator (webservices). Expiry: a feed
      exists, then the wall reads it in one probe change.
