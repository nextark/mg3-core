// Package cmdcore is the wall's lead pane: the MG3 WALL title with the system's
// state beside it (a dot and a word), the Drift message band under the title row —
// short canonical messages from pane/legacy drift across it, occasionally, the room's
// one literary moment — and the queue under that: every running job first (and on
// which card the gateway says), then the waiting ones, each with who it is for, why it
// waits when the queue names a hold, its priority band and the time it has run or
// waited. The queue's title row carries the wall's honest stats: the running and
// waiting totals, the queue's own earliest advisory start counting down (INV-queue-16),
// and the deploy drain's deadline while a freeze stands (INV-queue-24). The rail
// already carries the card-a and card-b and the pace; the pane repeats none of it
// (operator 2026-11-17). The CARD-C card line came out (operator 2026-12-10: it sat
// above the queue saying nothing the rail and the running rows do not).
package cmdcore

import (
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nextark/mg3-core/views/shadowwall/internal/config"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render"
	"github.com/nextark/mg3-core/views/shadowwall/internal/render/pane"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// Core renders the lead pane.
type Core struct {
	pane.Base
	id string

	hero          state.CommandHero
	backendOnline bool
	stale         state.DomainStatus
	queue         []state.QueueItem
	// drain is the standing deploy drain's view (nil when no freeze stands):
	// the header's DRAIN countdown reads its deadline, never one computed here.
	drain *state.QueueDrain
	// lockWord is the standing card lock's word (the overview's reserved
	// queue_lock field, docs/plans/CARD_LOCK.md): the banner beside the DRAIN
	// countdown while a lock stands, "" when none does. The wall never
	// fabricates one.
	lockWord string

	flour Flourish
	clock time.Time
	seen  *state.Snapshot
	qrows []qrow // precomposed when the snapshot changes; Draw never allocates

	// ghosts are the rows of jobs the gateway stopped reporting running. The
	// gateway drops a finished job's row the moment it completes, so the wall
	// carries the finished row as a GHOST: it fades toward the glass over
	// graceSpan from the finish the wall observed (operator 2026-12-15: "Count
	// from when it is finished ... after you do the fade away"), and leaves the
	// queue when the grace runs out. A ghost keeps the row's last identity so the
	// fade reads as the row it was. Mutated in place (no new slice per frame).
	ghosts []ghostRow

	// Root's MOTD as last seen by Update: the band's line while it stands.
	// motdText is Root's line ('' = nothing published); motdBy names the
	// writer; motdAt is the frame the line was first seen (the arrival clock
	// the line decodes in on).
	motdText string
	motdBy   string
	motdAt   float64
}

// qrow is one pre-composed queue row. The state column names where the job is:
// a running row carries the model it routed to (the routed model is the news —
// operator 2026-12-15: "show there what model it routed to", NOT the word
// "RUNNING"), a finished ghost carries "GRACE", a waiting row its hold word or
// WAITING. who carries the caller/persona (a running row keeps its persona; the
// model lives in the state column). count is how many identical jobs the row
// stands for (1 = a single job): the wall batches a run of the same work into one
// row with a count rather than printing each as its own line (operator 2026-12-02:
// "dozens of the same things in the list"). Running rows are never batched
// (operator 2026-12-14): every running job is its own line.
type qrow struct {
	state, who, prio, age string
	running               bool
	count                 int
	// jobID is the row's identity: a running row's job id (so noteFinished can
	// find its row when the job leaves the running set) and a ghost's finished
	// job id. A waiting row carries none.
	jobID string
	// ghost marks a finished job's row carried past the queue: it fades toward
	// the glass over graceSpan from the finish the wall observed (finishedAt)
	// and leaves when the grace runs out (operator 2026-12-15: "Count from when
	// it is finished ... after you do the fade away").
	ghost      bool
	finishedAt float64 // unix seconds the gateway stopped reporting it running
}

// ghostRow is a finished job's row carried past the queue: the gateway drops a
// finished job's row the moment it completes, so the wall keeps the row's last
// identity and fades it toward the glass over graceSpan from the finish it
// observed (the grace counting from when it finished, operator 2026-12-15). The
// row leaves the queue when the grace runs out.
type ghostRow struct {
	who, prio, age string
	jobID          string
	finishedAt     float64 // unix seconds the gateway stopped reporting it running
}

// NewCore builds the lead pane. The layout's cards option is retired with the CARD-C
// card line (operator 2026-12-10): the pane shows no card rows — the rail carries
// the card-a and card-b and the queue rows name their own card's model.
func NewCore(id string, sans, mono *render.Font) *Core {
	return &Core{id: id, Base: pane.NewBase(sans, mono)}
}

// ID implements pane.Pane.
func (k *Core) ID() string { return k.id }

// Layout implements pane.Pane.
func (k *Core) Layout(r render.Rect, th config.Theme) { k.Base.Layout(r, th) }

// Update implements pane.Pane.
func (k *Core) Update(dt float64, view state.View) {
	k.clock = view.Now
	k.stale = view.Status(view.Now, state.DomainCommand)
	k.Base.Advance(dt, k.stale.Level != state.LevelFresh)
	s := view.Command
	k.hero = s.Hero
	k.backendOnline = s.BackendOnline
	k.drain = view.Queue.Drain
	k.lockWord = view.Queue.LockWord
	if view.Snapshot != k.seen {
		k.seen = view.Snapshot
		// The previous queue and its rows tell noteFinished which jobs were
		// running and are not now — the finishes the grace counts from — and the
		// finished job's last row identity. composeQueueRows reuses k.qrows'
		// backing array, so the previous rows are copied out before the
		// re-compose overwrites them.
		prev := k.queue
		prevRows := append([]qrow(nil), k.qrows...)
		k.queue = view.Queue.Items
		k.composeQueueRows()
		k.noteFinished(prev, prevRows)
		// noteFinished may have carried finished rows forward as ghosts; re-compose
		// so the ghost rows land under the live rows (composeQueueRows reads
		// k.ghosts). The second pass is cheap (a snapshot change, not a frame).
		k.composeQueueRows()
	} else {
		k.queue = view.Queue.Items
	}
	k.motdText = view.MOTD.Text
	k.motdBy = view.MOTD.By
	k.flour.Update(dt)
}

// stateWords is the wording contract (round 9): backend states read
// ANSWERING / QUEUED / LISTENING / NO MODEL ACTIVE — never "BACKEND
// OFFLINE".
func stateWords(h state.CommandHero, online bool) string {
	switch {
	case !online:
		return "NO MODEL ACTIVE"
	case h == state.CommandAnswering:
		return "ANSWERING"
	case h == state.CommandQueued:
		return "QUEUED"
	}
	return "LISTENING"
}

// stateCol maps the backend state to its DESIGN §0 semantic color.
func (k *Core) stateCol() render.Color {
	th := k.Th
	switch {
	case !k.backendOnline:
		return th.Crit
	case k.hero == state.CommandAnswering:
		return th.Active
	case k.hero == state.CommandQueued:
		return th.Warn
	}
	return th.OK
}

// answering reports the one state whose news is the work.
func (k *Core) answering() bool { return k.backendOnline && k.hero == state.CommandAnswering }

// holdWords puts the queue's hold vocabulary (docs/contracts/queue.md) in the
// words the wall is read by from across the room; on is the card the hold
// names. An unknown word shows as itself rather than as nothing.
func holdWords(hold, on string) string {
	on = strings.ToUpper(on)
	switch hold {
	case "":
		return ""
	case "unreachable":
		return strings.TrimSpace(on + " OFFLINE")
	case "lease_held":
		if on == "" {
			return "CARD HELD"
		}
		return on + " HELD"
	case "cooldown_held":
		return "RETRY WAIT"
	case "canary_followup_deferred":
		return "TURN GAP"
	case "residency_deferred":
		return "KV KEPT"
	case "runtime_group_deferred":
		return "BATCH FIRST"
	case "context_fit_deferred":
		// The prompt fits none of the entries that are free; it waits for
		// one with room (the queue's fit gate, 2026-12-01).
		return "NEEDS ROOM"
	case "p1_demand_deferred":
		// A free entry is kept for band-1 work that is queued for it.
		return "P1 FIRST"
	case "elastic_deferred":
		// The job waits for an earlier entry of its chain, busy with band-5
		// work, instead of falling to a weaker one.
		return "BETTER CARD"
	case "maintenance_hold":
		// The deploy's freeze: nothing new starts until the planes are back.
		return "DEPLOY HOLD"
	case "named_model_not_loaded":
		return "NEEDS MODEL"
	case "source_budget_exhausted":
		return "SRC PAUSED"
	case "executor_absent":
		return "NO EXECUTOR"
	case "host_ram_busy":
		return "RAM HELD"
	case "capacity_held":
		// The capacity gate's plain refusal by name (operator 2026-12-07):
		// every entry of the job's chain is busy past its model's
		// max_concurrent_jobs. The words must say capacity, or the row reads
		// as raw CAPACITY_HELD.
		return "FULL"
	case "model_held":
		// The capacity gate's same-model refusal: the entry is busy and has
		// room, but its occupant runs a different model and the lifecycle
		// forbids swapping it under a running generation.
		return "MODEL BUSY"
	case "entry_breaker_held":
		// The entry breaker's demotion (docs/contracts/queue.md, CORE_REQUESTS
		// L140): every eligible entry of the job's chain is demoted, so the
		// job waits for the breaker to half-open or lapse. The words say the
		// entry is held, or the row reads as raw ENTRY_BREAKER_HELD.
		return "ENTRY HELD"
	default:
		return strings.ToUpper(hold)
	}
}

// MapQueueRow projects one queue item onto the row: who the job is for — the
// CALLER (subject) when the job declares one, else the persona the gateway
// reveals (2026-11-24 precedence flip: a job that declares a caller label IS
// that caller — the council's weighing lanes pin persona=model, so the persona
// there is a model alias and the subject says who the work is for); priority
// 1-5 as P1..P5 (clamped); the age is running-age from started_ts (running
// rows) or queued-age from queued_ts; a missing timestamp is absence, not zero.
func MapQueueRow(it state.QueueItem, now float64) QueueRow {
	row := QueueRow{Card: strings.ToUpper(it.Card), Model: strings.ToUpper(it.Model), Who: it.Persona, Running: it.Running, AgeS: -1}
	if !it.Running {
		row.Waits = holdWords(it.Hold, it.HoldOn)
		// A waiting row counts down to the queue's own earliest start for it
		// (INV-queue-16's advisory window, read from the gateway's
		// estimator — never computed here): the number says WHEN, whatever
		// the row's hold word said about WHY. No window named (StartsIn < 0)
		// or a bound already inside this second leaves the word as it is —
		// there is nothing to count.
		if it.StartsIn > 0 {
			buf := pane.AppendHoldIn(make([]byte, 0, 8), it.StartsIn)
			row.Waits = string(buf)
		}
	}
	if it.Subject != "" {
		row.Who = it.Subject
	}
	if it.Render {
		// A render row (docs/QUEUE_PLAN.md C.6): its model and, while it
		// runs, its step of steps.
		row.Who = strings.ToUpper(it.RenderModel)
		if it.HasSteps {
			row.Who += " " + strconv.FormatInt(it.Step, 10) + "/" + strconv.FormatInt(it.Steps, 10)
		}
	}
	switch {
	case it.Priority < 1:
		// absent: designed empty
	case it.Priority <= 5:
		row.Priority = "P" + strconv.Itoa(it.Priority)
	default:
		row.Priority = "P5"
	}
	if it.Running {
		if it.StartedAt > 0 {
			row.AgeS = now - it.StartedAt
		}
	} else if it.QueuedAt > 0 {
		row.AgeS = now - it.QueuedAt
	}
	if row.AgeS < 0 {
		row.AgeS = -1
	}
	// The grace left (operator 2026-12-14): a running row whose card carries an
	// advisory free window counts it down — the grace the card's own window has
	// left, the number the row's grace fade reads. < 0 when no bound is named
	// (absence; the row shows no countdown). A waiting row never carries one.
	row.FreesIn = -1
	if it.Running && it.FreesIn > 0 {
		row.FreesIn = it.FreesIn
	}
	return row
}

// QueueRow is one queue row's display projection: who the job is for, its priority
// band, the card it runs on (when the gateway says) and the time it has run or
// waited. The routing capability is no part of it: it is routing, not news. Absent
// fields stay empty; the draw layer renders designed empties, never inventions.
type QueueRow struct {
	Card     string
	Model    string  // the card's loaded backend model, uppercased ("" = the gateway reported none)
	Who      string  // the caller (subject) when the job declares one, else the persona
	Priority string  // "P1".."P5"; "" when absent
	AgeS     float64 // < 0 = absent
	Running  bool
	// Waits is why a waiting row waits, in plain words ("" = next in order).
	Waits string
	// FreesIn is the grace left on a running row: the card's own advisory free
	// window counting down (INV-queue-16, the gateway's estimator's number).
	// < 0 = no bound named (absence; no countdown, no fade).
	FreesIn float64
}

// Draw implements pane.Pane.
func (k *Core) Draw(c render.Canvas) {
	r := k.R
	if r.Empty() {
		return
	}
	c.Clip(r)
	th := k.Th
	ts := th.TypeScale
	k.DrawGlass(c, k.stateCol(), k.answering())

	pad := k.Pad()
	x := r.X + pad
	right := r.X + r.W - pad
	bottom := r.Y + r.H - pad/2
	// The lead pane's title burns a cool flame now and then, on the shared flame clock:
	// the room's one flame on a quiet wall, in the palette, under the glyphs.
	ta := k.Sans.Atlas(ts.Title)
	render.Flame().DrawLick(c, render.Rect{X: x, Y: r.Y + pad/2, W: pane.SpacedWidth(ta, "MG3 WALL", 3), H: ta.LineHeight},
		render.D().Glow, th.Active, k.GlowScale(), render.FlameLead)
	top := k.Title(c, r, "MG3 WALL")
	staled := k.StaleTag(c, r, k.stale)

	// The message band: the room the freed CARD-C slot gave to the Drift drift —
	// one canonical line per appearance, in the display face, with a flame lick
	// under it on the shared clock (the card that answers' home, re-homed here:
	// operator 2026-12-10, the card was boring and formal). The drift is the
	// band's only content: at rest the band holds nothing, and the queue's rows
	// and the title are the pane's own news. A stale source names itself on the
	// title row instead (DESIGN §5) and the drift holds.
	//
	// The band grows when its line wraps (Root's MOTD can run longer than a
	// drift message): the line drops to the micro tier and wraps to at most
	// two lines there, and the band takes that height — the queue below
	// adapts to what the band took (the queue fits what it is given; the
	// layout never moves).
	band := render.Rect{X: x, Y: top + pad/2, W: right - x, H: th.TypeScale.Detail}
	if k.Display != nil {
		if at := k.Display.Atlas(ts.Detail); at != nil {
			render.Flame().DrawLick(c, band, render.D().Glow, th.Active, 0.7*k.GlowScale(), render.FlameCard)
		}
	}
	// The band's height is decided by its line: a line that wraps grows the
	// band by one micro line and the queue below adapts. When the source is
	// stale the band holds its home height and the line holds (DESIGN §5).
	bandH := th.TypeScale.Detail
	if !staled {
		k.drawState(c, right, r.Y+pad/2, r.W*5/8)
		if h := k.drawFlourish(c, band); h > 0 {
			bandH = h
		}
	}

	y := band.Y + bandH + pad/2
	k.drawQueueTable(c, render.Rect{X: x, Y: y, W: right - x, H: bottom - y})
}

// drawState is the state on the title row: a dot in the state's color, breathing
// while answering, and the word, right-aligned on the title row. Returns the
// width it took.
func (k *Core) drawState(c render.Canvas, right, y, maxW int) int {
	th := k.Th
	ts := th.TypeScale
	la := k.Sans.Atlas(ts.Micro)
	title := k.Sans.Atlas(ts.Title)
	word := stateWords(k.hero, k.backendOnline)
	col := k.Tone(k.stateCol())
	size := ts.Micro / 3
	w := min(la.MeasureString(word), maxW-size-k.Pad()/2)
	if w <= 0 {
		return 0
	}
	x := right - w
	ty := y + title.Ascent - la.Ascent
	pulse := 0.0
	if k.answering() {
		pulse = (0.5 + 0.5*k.Breath()) * k.GlowScale()
	}
	render.LED(c, x-size-k.Pad()/2, ty+(la.LineHeight-size)/2, size, col, pulse, pane.Halo(render.D().Core, pulse))
	render.DrawFit(c, la, word, x, ty, w, col)
	return w + size + k.Pad()/2
}

// Arrival carries the band's line as it arrives: the Drift drift's own
// schedule, or Root's MOTD when she has written one. The band shows one line
// at a time; MOTD is the operator's choice for the day (he asks Root to write
// it), the drift is the wall's own — Root's line outranks it while it stands.
type Arrival struct {
	Text string
	By   string // who wrote it ('root' = Root's MOTD, '' = the wall's drift)
	// Phase is the arrival's progress in [0,1): the message resolves
	// glyph by glyph from a scramble over its first DecodeSpan (the wall's
	// decode register, pane.DrawDecode), then holds, then fades with the
	// band's own envelope.
	Phase    float64
	Strength float64
	Drift    float64
	Active   bool
}

// arrival composes the band's line from the MOTD domain and the drift's
// schedule. Root's MOTD arrives on its own clock: the line starts resolving
// the moment it appears (motdAt is the first frame the line is seen), so a
// new day's line decodes in on the wall the way every other arrival does.
func (k *Core) arrival(motdText, motdBy string) Arrival {
	if motdText != "" {
		if k.motdText != motdText {
			k.motdText = motdText
			k.motdAt = k.Base.Clock()
		}
		age := k.Base.Clock() - k.motdAt
		ph := age / motdArrivalDur
		if ph > 1 {
			ph = 1
		}
		return Arrival{
			Text: motdText, By: motdBy,
			Phase: ph, Strength: 1, Drift: 0.5, Active: true,
		}
	}
	k.motdText = ""
	if !k.flour.Active() {
		return Arrival{}
	}
	return Arrival{
		Text:     k.flour.Message(),
		Phase:    math.Mod(k.flour.t, flourishPeriod) / motdArrivalDur,
		Strength: k.flour.Strength(), Drift: k.flour.Drift(), Active: true,
	}
}

// motdArrivalDur is how long one band line takes to resolve from a scramble
// (the drift's fade-in share; the MOTD's own arrival).
const motdArrivalDur = flourishDur * 0.2

// drawFlourish draws the band's line — Root's MOTD when she has written one,
// otherwise the Drift drift's current message (the wall's own). It returns
// the band's drawn height: a line too wide for one line wraps to at most two
// micro lines, and the band grows by the extra line so the queue below adapts
// (the queue fits what it is given — DESIGN §2's "fewer items, bigger", never
// shrunk below the floor).
func (k *Core) drawFlourish(c render.Canvas, band render.Rect) int {
	h := k.drawBandLine(c, band, k.arrival(k.motdText, k.motdBy))
	if h <= 0 {
		return band.H
	}
	return h
}

// bandWrap is the band's last fit step for a line that does not fit at the
// micro tier: it wraps to at most two lines at the micro tier (the 28 px
// floor, DESIGN §0) and the band grows by one micro line — never a third
// line, never anything below the floor. bandLines is the wrap's scratch: two
// string views, reused every frame (the band never allocates).
var bandLines [2]string

// drawBandLine draws the band's line: the display face at the detail tier,
// resolving glyph by glyph from a scramble over its arrival (the wall's decode
// register, pane.DrawDecode — the hackery on every band arrival), at the
// envelope's strength, over the flame lick the caller paints. A line too wide
// for the band drops to the micro tier (the 28 px floor); a line too wide even
// there wraps to at most two micro lines and returns the height it drew — the
// caller grows the band by it and the queue below adapts. Nothing renders
// below the floor (DESIGN §2: never shrunk); a line that cannot fit even two
// micro lines is ellipsized on the second line (fitment discipline). The echo
// burn stands at the line's leading edge while it burns.
func (k *Core) drawBandLine(c render.Canvas, band render.Rect, a Arrival) int {
	if !a.Active || a.Text == "" || k.Display == nil {
		return 0
	}
	// The band's tier ladder: the line sets at the detail tier while it fits
	// (the band's home); a line that does not fit — Root's MOTD can run
	// longer than a drift message — drops to the micro tier (the 28 px floor).
	at := k.Display.Atlas(k.Th.TypeScale.Detail)
	if at == nil {
		return 0
	}
	mw := at.MeasureString(a.Text)
	if mw > band.W {
		if micro := k.Display.Atlas(k.Th.TypeScale.Micro); micro != nil {
			at = micro
			mw = at.MeasureString(a.Text)
		}
	}
	// The band's home height: one detail line. A line that fits one line is
	// drawn as it always was (the drift's short messages keep the detail
	// tier's look).
	home := band.H
	if mw <= band.W {
		k.drawBandText(c, at, a.Text, band, mw, a)
		return home
	}
	// The wrap: the line breaks at the last space that leaves each line the
	// band's width. Two lines of at most two each fit; a third line's worth
	// of text is the last thing the band ever carries.
	n := wrapBandLines(a.Text, band.W, at)
	if n <= 2 {
		// Two micro lines: the band grows by one micro line, the queue
		// below adapts to what the band took.
		k.drawBandText(c, at, a.Text, render.Rect{X: band.X, Y: band.Y, W: band.W, H: 2 * at.LineHeight}, mw, a)
		return 2 * at.LineHeight
	}
	// Three or more lines would eat the queue: the wrap's first two lines
	// stand in the block, the last of them ellipsized (fitment discipline)
	// rather than shrinking below the floor (DESIGN §2).
	k.drawBandText(c, at, bandLines[0], render.Rect{X: band.X, Y: band.Y, W: band.W, H: 2 * at.LineHeight}, bandLinesW, a)
	return 2 * at.LineHeight
}

// wrapBandLines breaks s into at most two lines of at most bandW pixels each
// at atlas at, breaking at the last space that fits. It returns how many
// lines the text needs (1 = it fits one, 2 = it wraps, 3 = it would need a
// third line) and leaves the first two lines in bandLines with their widths
// in bandLinesW. Allocation-free: the lines are string views.
func wrapBandLines(s string, bandW int, at *render.Atlas) int {
	bandLines[0] = ""
	bandLines[1] = ""
	bandLinesW = 0
	if at.MeasureString(s) <= bandW {
		bandLines[0] = s
		bandLinesW = at.MeasureString(s)
		return 1
	}
	// Line 1: the last space before the width runs out.
	cut := -1
	w := 0
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		g, ok := at.Glyphs[r]
		if !ok {
			g = at.Glyphs['?']
		}
		if r == ' ' && w+g.Advance <= bandW {
			cut = i
		}
		w += g.Advance
		if w > bandW {
			break
		}
		i += n
	}
	if cut < 0 {
		// No space fits: the line is as long as the band holds, ellipsized.
		bandLines[0] = s
		bandLinesW = bandW
		return 3
	}
	bandLines[0] = s[:cut]
	bandLinesW = at.MeasureString(bandLines[0])
	rest := strings.TrimLeft(s[cut:], " ")
	if at.MeasureString(rest) <= bandW {
		bandLines[1] = rest
		return 2
	}
	// Line 2: the same break once more; whatever remains past it is the
	// third line's worth — the band never carries a third line, so the
	// second line is capped at bandW and the caller's DrawFit ellipsizes
	// the rest (fitment discipline).
	cut2 := -1
	w = 0
	for i := 0; i < len(rest); {
		r, n := utf8.DecodeRuneInString(rest[i:])
		g, ok := at.Glyphs[r]
		if !ok {
			g = at.Glyphs['?']
		}
		if r == ' ' && w+g.Advance <= bandW {
			cut2 = i
		}
		w += g.Advance
		if w > bandW {
			break
		}
		i += n
	}
	if cut2 >= 0 {
		bandLines[1] = rest[:cut2]
	} else {
		bandLines[1] = rest
	}
	return 3
}

// bandLinesW is the first wrapped line's width (wrapBandLines' scratch).
var bandLinesW int

// The grace (operator 2026-12-15: "Count from when it is finished, while it is
// running do the colored vibrating, after you do the fade away"). A running row
// reads COLORED AND VIBRATING while the gateway reports it running. The moment
// the gateway stops reporting it running, the grace starts counting — the wall
// counts it from that moment (the finish it observed), because the gateway's
// free window is a rolling estimate that does not drain on a per-second cadence
// the row can read. The row's ink then fades toward the glass over the grace
// span with a per-second breath, and the row leaves the queue when the grace
// runs out. The wall never computes a bound the gateway did not name; it counts
// the grace from the finish it observed and fades over a legible span.
const (
	// graceSpan is the span the fade drains over once the job has finished: the
	// operator's own count (2026-12-15: "fade away in the time of the grace" /
	// "7s I believe that would be") — the grace fades over ~7 s from the observed
	// finish, long enough to read as a slow fade from across the room, short
	// enough to be legible. The wall counts the grace over this span from the
	// finish it observed; it is a wall-chosen fade rate, not a gateway bound.
	graceSpan = 7.0
	// gracePulseHz is the breath's rate: the photosensitivity cap (DESIGN §4,
	// render.MaxPulseHz) — the slowest a "per second" pulse may safely run.
	gracePulseHz = 0.5
	// gracePulseAmt is how far the breath dips the row's ink below its grace
	// level: deep enough to read as a per-second pulse from across the room,
	// shallow enough the row never strobes (DESIGN §4: no alternation in the
	// 2-60 Hz band).
	gracePulseAmt = 0.45
	// graceFloor is the dimmest a finished row's ink goes: the row fades toward
	// the glass as its grace runs out, but never vanishes — a finished row stays
	// readable until the grace runs out and the row leaves (DESIGN §5:
	// legibility beats uniform dimming).
	graceFloor = 0.35
	// graceVibHz is the vibration's rate while the job is running (the row reads
	// colored AND vibrating before the grace kicks in). It sits at the
	// photosensitivity cap (DESIGN §4: nothing may approach the 2-60 Hz danger
	// band; 0.5 Hz is the slowest safe rate).
	graceVibHz = 0.5
	// graceVibAmt is how far the vibration dips the row's ink while the job is
	// running: a visible tremor, never a strobe.
	graceVibAmt = 0.3
	// The running row's position tremor: the same shake the header's 100% gauge
	// carries (operator 2026-12-15: "vibrate like when GPU is at 100 at the header
	// same effect"). The row's text shakes a pixel on two incommensurate
	// frequencies (they never align, so it never reads as a tick) — the card
	// chewing, the work burning. A finite per-frame offset, not a luminance flip,
	// so it never passes through the FlipGuard (DESIGN §4: continuous changes are
	// not flips).
	queueTremorPx  = 1.6
	queueTremorHzX = 8.3
	queueTremorHzY = 11.7
)

// queueTremor is the running row's shake at time t: a pixel-scale offset on two
// frequencies that never align. A running row's whole text carries it; a
// finished/waiting row holds still (the caller only asks while running).
func queueTremor(t float64) (int, int) {
	return int(math.Round(queueTremorPx * math.Sin(2*math.Pi*queueTremorHzX*t))),
		int(math.Round(queueTremorPx * math.Sin(2*math.Pi*queueTremorHzY*t)))
}

// noteFinished carries the finished jobs forward as ghosts. A job the gateway
// reported running in the previous snapshot but not in this one has finished:
// the wall records the moment it observed the finish and keeps the job's last
// row identity as a ghost, which fades toward the glass over graceSpan from that
// finish (the grace counting from when it finished, operator 2026-12-15). A ghost
// whose grace has run out leaves. It runs when the queue snapshot changes, after
// composeQueueRows has rebuilt k.qrows from the new queue (so the finished job's
// row is gone from k.qrows and the wall must carry it forward itself). The
// finished job's last identity is read from the PREVIOUS qrows, captured before
// the re-compose. The steady-state frame (PLAN.md: allocates nothing) never
// reaches here.
func (k *Core) noteFinished(prev []state.QueueItem, prevRows []qrow) {
	now := float64(k.clock.UnixNano()) / 1e9
	// A job that was running last snapshot and is not running now finished.
	for i := range prev {
		it := &prev[i]
		if !it.Running || it.JobID == "" {
			continue
		}
		if k.stillRunning(it.JobID) {
			continue
		}
		// Finished: keep its last row as a ghost (do not duplicate an existing
		// ghost for the same job).
		if k.hasGhost(it.JobID) {
			continue
		}
		who, prio, age := lastRowOf(prevRows, it.JobID)
		k.ghosts = append(k.ghosts, ghostRow{
			who: who, prio: prio, age: age,
			jobID: it.JobID, finishedAt: now,
		})
	}
	// Drop ghosts whose grace has run out (the row leaves the queue).
	kept := k.ghosts[:0]
	for _, g := range k.ghosts {
		if now-g.finishedAt < graceSpan {
			kept = append(kept, g)
		}
	}
	k.ghosts = kept
}

// lastRowOf reads a finished job's last row identity from the previous snapshot's
// rows (the row the gateway showed while it ran). The state column is deliberately
// not carried: a finished row's state is "GRACE" (composeQueueRows sets it), so the
// ghost keeps only who/prio/age.
func lastRowOf(rows []qrow, jobID string) (who, prio, age string) {
	for i := range rows {
		if rows[i].jobID == jobID {
			return rows[i].who, rows[i].prio, rows[i].age
		}
	}
	return pane.EmDash(), pane.EmDash(), pane.EmDash()
}

// stillRunning reports whether the job is in the current running set.
func (k *Core) stillRunning(jobID string) bool {
	for i := range k.queue {
		if k.queue[i].JobID == jobID && k.queue[i].Running {
			return true
		}
	}
	return false
}

// hasGhost reports whether a ghost already carries this job.
func (k *Core) hasGhost(jobID string) bool {
	for i := range k.ghosts {
		if k.ghosts[i].jobID == jobID {
			return true
		}
	}
	return false
}

// graceScale is the multiplier on a finished (ghost) row's ink at the moment.
// The grace counts from the finish the wall observed: the row's ink fades toward
// the glass over graceSpan with a per-second breath (gracePulseHz), floored at
// graceFloor so a finished row stays readable until the grace runs out and the
// row leaves. The scale moves every frame (the breath), so the fade is visible,
// not a static level. A running row never reaches here (it reads colored and
// vibrating in the draw path).
func (k *Core) graceScale(finishedAt float64) float64 {
	elapsed := float64(k.clock.UnixNano())/1e9 - finishedAt
	g := 1 - elapsed/graceSpan
	if g <= 0 {
		return 0 // the grace ran out: the row leaves
	}
	if g > 1 {
		g = 1
	}
	breath := 1 - gracePulseAmt*(0.5+0.5*math.Sin(2*math.Pi*gracePulseHz*k.Clock()))
	s := graceFloor + (1-graceFloor)*g*breath
	if s > 1 {
		s = 1
	}
	if s < graceFloor {
		s = graceFloor
	}
	return s
}

// stateColor is a row's resting state-column ink by its state (operator
// 2026-12-15): a RUNNING row goes the warm orange — a distinct, hot hue that
// reads as "the work is burning" (the header's 100% gauge heat) — a finished
// ghost goes the running accent (blue, the colour running rows wore before), and
// a waiting row the dim resting ink. The warm orange is deliberately NOT the
// priority band's gold and NOT the running accent, so the three states and the
// priority band each read a distinct hue from across the room.
func stateColor(running, ghost bool, th config.Theme) render.Color {
	switch {
	case running:
		return th.Warn
	case ghost:
		return th.Active
	}
	return th.TextDim
}

// whoColor is a row's resting who-column ink by its state: a running row's who
// (the persona/subject) carries the running accent (blue) so the row's two
// columns read distinct hues — orange state, blue who; a finished ghost's who
// carries the same accent (blue) as its state, so the finished row reads as one
// blue thing fading; a waiting row the dim resting ink.
func whoColor(running, ghost bool, th config.Theme) render.Color {
	switch {
	case running:
		return th.Active
	case ghost:
		return th.Active
	}
	return th.TextDim
}

// prioColor is a row's resting priority-band ink: P1/P2 the notable (warm
// gold), P3 the text ink, the rest the dim resting ink. The warm gold — NOT the
// running accent — so a running P1 row's state column (the accent) reads a
// distinct hue from its priority band (operator 2026-12-15: "same color in the
// queue"): the two columns a running row paints were the SAME accent, which read
// as one color and hid the running state.
func prioColor(prio string, th config.Theme) render.Color {
	switch prio {
	case "P1", "P2":
		return th.Notable
	case "P3":
		return th.Text
	}
	return th.TextDim
}

// scaleColor dims a color toward the glass by the scale s (1 = unchanged, lower
// = dimmer): the grace fade's legible dim of a running row's ink. It scales each
// channel toward black by (1-s), so the row fades toward the glass without
// changing hue — the row's own ink fading away, not a lerp to a different ink.
func scaleColor(c render.Color, s float64) render.Color {
	if s >= 1 {
		return c
	}
	if s <= 0 {
		s = 0
	}
	return render.Color{R: uint8(float64(c.R) * s), G: uint8(float64(c.G) * s), B: uint8(float64(c.B) * s), A: c.A}
}

// bandSheenHz is how often a sheen of light crosses the settled band line:
// fast enough to be read as motion from across the room (the operator: "animate
// Root's message"), slow enough to stay a passing of light and not a chase.
const bandSheenHz = 1 / 4.0

// bandBreathAmt is how far the settled line's glow breathes: the line carries
// a continuous halo that swells and dims, so the message reads as alive, not
// painted on.
const bandBreathAmt = 0.5

// bandGlowPeriod is the period of the band line's breathing halo, in seconds.
const bandGlowPeriod = 3.4

// drawBandText draws one band line (or two, when band.H spans two line
// heights) at the arrival's phase: glyph by glyph from a scramble while the
// line resolves, then settled. The settled line breathes on the band's own
// clock and a sheen of light crosses it now and then; the echo burn stands at
// the last line's leading edge while it burns. `text` is the block's text;
// when band.H spans two line heights the block is the wrap's two lines
// (bandLines), otherwise it is the single line passed.
func (k *Core) drawBandText(c render.Canvas, at *render.Atlas, text string, band render.Rect, mw int, a Arrival) {
	if text == "" {
		return
	}
	col := k.bandColor(a)
	// The settled line breathes (the band's own liveness) and a sheen crosses
	// it on a slow clock. The sheen is the band's, in the palette's light.
	if a.Phase >= 1 {
		breath := 1 - bandBreathAmt/2 + bandBreathAmt/2*math.Sin(2*math.Pi*k.Clock()/bandGlowPeriod)
		col.A = uint8(float64(col.A) * breath)
	}
	// One line: centered in the band, drifting across it as the line
	// arrives (the drift's own passage); a wrapped block stacks its lines
	// from the band's top, no drift — the wrap is Root's full line, read,
	// not the drift's passage.
	if band.H <= at.LineHeight {
		mx := band.X + int(a.Drift*float64(band.W-mw))
		y := band.Y + (band.H-at.LineHeight)/2
		if a.Phase >= 1 {
			render.DrawFit(c, at, text, mx, y, mw, col)
			k.drawBandSheen(c, render.Rect{X: mx, Y: y, W: mw, H: at.LineHeight}, a)
		} else {
			pane.DrawDecode(c, at, mx, y, text, a.Phase, col, col)
		}
		if s := a.Strength; s > 0.15 {
			drawEchoBurn(c, mx+mw-4, band.Y+band.H/2, s*k.GlowScale(), k.Clock(), k.Th.Active)
		}
		return
	}
	// The wrapped block: lines stacked from the band's top, each centered
	// in the band's width (the wrap is the line's own measure, not the
	// drift's passage). The block's lines are the wrap's scratch.
	nl := 1
	if len(bandLines[1]) > 0 {
		nl = 2
	}
	for i := 0; i < nl; i++ {
		line := bandLines[i]
		if line == "" {
			continue
		}
		lw := at.MeasureString(line)
		mx := band.X + (band.W-lw)/2
		y := band.Y + i*at.LineHeight
		if a.Phase >= 1 {
			render.DrawFit(c, at, line, mx, y, lw, col)
			k.drawBandSheen(c, render.Rect{X: mx, Y: y, W: lw, H: at.LineHeight}, a)
		} else {
			// The arrival resolves the whole line's worth of glyphs left
			// to right across the block: the first line carries the first
			// span, the second the rest.
			phase := a.Phase
			if i == 1 {
				phase = (a.Phase - 0.5) / 0.5
				if phase < 0 {
					phase = 0
				}
			}
			pane.DrawDecode(c, at, mx, y, line, phase, col, col)
		}
		if s := a.Strength; s > 0.15 && i == nl-1 {
			drawEchoBurn(c, mx+lw-4, band.Y+nl*at.LineHeight/2, s*k.GlowScale(), k.Clock(), k.Th.Active)
		}
	}
}

// drawBandSheen is the light the room catches on a settled band line: a soft
// band of the room's cool light crossing the words once every ~11 s, additive
// (the glass's own sheen register, on the band's line). It runs only while the
// line stands (phase settled), at the line's own strength — a dead band holds
// still (DESIGN §5's motion discipline).
func (k *Core) drawBandSheen(c render.Canvas, lr render.Rect, a Arrival) {
	if a.Phase < 1 || lr.W <= 0 {
		return
	}
	period := 1 / bandSheenHz
	t := math.Mod(k.Clock(), period)
	if t >= 1.6 {
		return
	}
	p := t / 1.6
	// A wide, bright sweep — the message reads as lit from across the room,
	// not a faint glint (the operator: "animate Root's message").
	w := lr.W / 2
	if w < 48 {
		w = 48
	}
	x := lr.X - w + int(p*float64(lr.W+w))
	c.BlitSpriteAdd(render.D().Band, render.Rect{X: x, Y: lr.Y, W: w, H: lr.H}, 0.55*a.Strength, k.Th.Cool)
}

// drawEchoBurn is the Drift echo at one point: five stacked glows rising from
// the point, narrowing upward, flickering on their own sine — a small cool flame
// carried at the message's leading edge. scale is the message's own envelope.
func drawEchoBurn(c render.Canvas, x, y int, scale, t float64, tint render.Color) {
	glow := render.D().Glow
	if glow == nil || scale <= 0.02 {
		return
	}
	flick := 0.72 + 0.28*math.Sin(t*6.1)
	for i := 0; i < 5; i++ {
		a := scale * (0.62 - 0.1*float64(i)) * flick
		if a <= 0.02 {
			continue
		}
		sz := 44 - i*8
		c.BlitSpriteAdd(glow, render.Rect{X: x - sz/2, Y: y + 12 - i*11 - sz/2, W: sz, H: sz}, a, tint)
	}
}

// flourColor is the message's tint: the cool accent at the fade envelope's
// strength, dimmed with the pane (DESIGN §0: the flame is the cool accent's;
// never a hue the palette does not hold).
func (k *Core) flourColor() render.Color {
	col := k.Th.Active
	col.A = uint8(255 * k.flour.Strength() * 0.9 * (1 - k.StaleMix()))
	return col
}

// bandColor is the band line's tint at the arrival's own strength: the cool
// accent, dimmed with the pane (DESIGN §0: never a hue the palette does not
// hold). Root's MOTD reads in the same cool accent — the wall's voice does not
// change color by whose line it carries.
func (k *Core) bandColor(a Arrival) render.Color {
	col := k.Th.Active
	col.A = uint8(255 * a.Strength * 0.9 * (1 - k.StaleMix()))
	return col
}

// composeQueueRows projects the queue into display rows when the snapshot changes:
// running jobs first (the gateway's order inside each group), the designed-empty em
// dashes decided here so Draw only places bytes.
func (k *Core) composeQueueRows() {
	k.qrows = k.qrows[:0]
	now := float64(k.clock.UnixNano()) / 1e9
	if now <= 0 {
		now = 0
	}
	for _, running := range [2]bool{true, false} {
		for i := range k.queue {
			if k.queue[i].Running != running {
				continue
			}
			row := MapQueueRow(k.queue[i], now)
			qr := qrow{running: running, who: row.Who, prio: row.Priority, state: "WAITING"}
			if row.Waits != "" {
				qr.state = row.Waits
			}
			if running {
				// The state column names WHERE the job is: the model it routed
				// to (the routed model is the news — operator 2026-12-15: "show
				// there what model it routed to", NOT the word "RUNNING"). The
				// model is what runs, so it stands in the state column; the who
				// column keeps the caller/persona. When the gateway reported no
				// model the card stands in its place. The orange state ink plus
				// the tremor say it runs.
				qr.state = row.Model
				if qr.state == "" {
					qr.state = row.Card
				}
				if qr.state == "" {
					qr.state = "RUNNING"
				}
			}
			if qr.who == "" {
				qr.who = pane.EmDash()
			}
			if qr.prio == "" {
				qr.prio = pane.EmDash()
			}
			if row.AgeS >= 0 {
				qr.age = string(pane.AppendAge(make([]byte, 0, 8), row.AgeS))
			} else {
				qr.age = pane.EmDash()
			}
			// A running row carries its job id, so noteFinished can find its row
			// when the job leaves the running set and carry it forward as a
			// fading ghost (operator 2026-12-15: the grace counts from when it
			// finished). A waiting row carries none.
			if running {
				qr.jobID = k.queue[i].JobID
			}
			qr.count = 1
			k.qrows = append(k.qrows, qr)
		}
	}
	k.batchQueueRows()
	// The ghosts (operator 2026-12-15: "Count from when it is finished ... after
	// you do the fade away"): the rows of jobs the gateway stopped reporting
	// running. They sit under the live rows, fading toward the glass over
	// graceSpan from the finish the wall observed, and leave when the grace runs
	// out. They are never batched (each is its own finished job). The state
	// column reads GRACE — the job finished and is waiting for its grace to
	// expire — so a finished row never reads as still running (operator
	// 2026-12-15: the running/finished distinction must be unmistakable).
	for i := range k.ghosts {
		g := &k.ghosts[i]
		k.qrows = append(k.qrows, qrow{
			state: "GRACE", who: g.who, prio: g.prio, age: g.age,
			running: false, count: 1, jobID: g.jobID,
			ghost: true, finishedAt: g.finishedAt,
		})
	}
}

// batchQueueRows collapses every WAITING row that stands for the same work (same
// who, band, state) into one row carrying a count, in first-appearance order.
// The gateway interleaves identical jobs (a batch of the same QC persona split by
// other rows), so a stable group-by — not a contiguous merge — is what turns
// "dozens of the same things" into one "… xN" line (operator 2026-12-02).
//
// RUNNING rows are NEVER grouped (operator 2026-12-14: "dont group the running
// ones, only same things queued should get grouped"): every running job is its
// own line, because each one is a live job with its own grace running down and
// its own card — a count would hide the very thing the wall is for. The head of
// the queue is unchanged: the first row is still the true head, and the distinct
// waiting rows keep their first-appearance order.
func (k *Core) batchQueueRows() {
	if len(k.qrows) < 2 {
		return
	}
	out := k.qrows[:0]
	index := make(map[qrow]int, len(k.qrows))
	for _, qr := range k.qrows {
		if qr.running {
			out = append(out, qr)
			continue
		}
		key := qrow{state: qr.state, who: qr.who, prio: qr.prio, running: qr.running}
		if i, ok := index[key]; ok {
			out[i].count++
			continue
		}
		index[key] = len(out)
		out = append(out, qr)
	}
	k.qrows = out
}

// statsLine composes the queue's title row: the totals, the deploy drain's
// deadline while a freeze stands, the standing card lock's word, and the
// queue's own earliest advisory start counting down. Every segment appears
// only when it has something true to say; the line is truncated before ink
// placement when it cannot fit (never clipped glyphs), and the segments give
// way in order of what the operator reads them for: a standing freeze holds
// the WHOLE queue (INV-queue-24), so DRAIN outranks the advisory NEXT window
// (INV-queue-16), which gives way first; the totals never give. A card lock
// (docs/plans/CARD_LOCK.md) shows as the banner word beside DRAIN — a
// standing pin, no countdown — and gives way before NEXT. The countdowns are
// the queue's own numbers — the wall never computes a start or a deadline.
func (k *Core) statsLine(b []byte, w int, a *render.Atlas) []byte {
	running, grace, waiting := 0, 0, 0
	for i := range k.qrows {
		switch {
		case k.qrows[i].running:
			running += k.qrows[i].count
		case k.qrows[i].ghost:
			grace += k.qrows[i].count
		default:
			waiting += k.qrows[i].count
		}
	}
	b = strconv.AppendInt(b, int64(running), 10)
	b = append(b, " RUNNING"...)
	// GRACE: the jobs that finished and are waiting for their grace to expire —
	// counted beside RUNNING and WAITING so the operator reads the three states
	// at a glance (operator 2026-12-15: "which ones are currently running ...
	// and which have finished and are now waiting grace to expire").
	if grace > 0 {
		b = append(b, " · "...)
		b = strconv.AppendInt(b, int64(grace), 10)
		b = append(b, " GRACE"...)
	}
	b = append(b, " · "...)
	b = strconv.AppendInt(b, int64(waiting), 10)
	b = append(b, " WAITING"...)
	if a.MeasureBytes(b) > w {
		return b[:0]
	}
	// DRAIN: the standing freeze's deadline, counting down to when the queue
	// thaws (the drain's own deadline, INV-queue-24 — never a wall-computed
	// bound; a passed deadline floors at 0s until the gateway releases it).
	// Beside it, when a card lock stands, the lock's word (the overview's
	// reserved queue_lock field, docs/plans/CARD_LOCK.md): the standing
	// banner, no countdown — the lock holds until the operator releases it.
	// Both give way to the totals when the line cannot fit; DRAIN keeps the
	// word (a freeze holds the whole queue).
	if d := k.drain; d != nil && d.UntilUnix > 0 {
		keep := len(b)
		b = append(b, " · DRAIN "...)
		b = pane.AppendHoldIn(b, d.UntilUnix-float64(k.clock.UnixNano())/1e9)
		if a.MeasureBytes(b) > w {
			return b[:keep]
		}
	}
	if k.lockWord != "" {
		keep := len(b)
		b = append(b, " · "+k.lockWord...)
		if a.MeasureBytes(b) > w {
			return b[:keep]
		}
	}
	// NEXT: the earliest advisory start any waiting row carries. The queue's
	// estimator named it; the number counts down to when the work can start.
	if s := k.nextStartSecs(); s > 0 {
		keep := len(b)
		b = append(b, " · NEXT "...)
		b = pane.AppendHoldIn(b, s)
		if a.MeasureBytes(b) > w {
			return b[:keep]
		}
	}
	return b
}

// nextStartSecs is the earliest advisory start across the waiting rows: the
// minimum positive StartsIn the queue named (Go's zero default for absent is
// not a window; a negative is absence). < 0 = no waiting row counts down.
func (k *Core) nextStartSecs() float64 {
	best := -1.0
	for i := range k.queue {
		if k.queue[i].Running || k.queue[i].StartsIn <= 0 {
			continue
		}
		if best < 0 || k.queue[i].StartsIn < best {
			best = k.queue[i].StartsIn
		}
	}
	return best
}

// drawQueueTable renders the queue under its header row (QUEUE and the stats). An
// empty queue is one calm line, never rows of placeholders; rows that cannot fit are
// counted, never dropped silently.
func (k *Core) drawQueueTable(c render.Canvas, r render.Rect) {
	th := k.Th
	ts := th.TypeScale
	micro := k.Mono.Atlas(ts.Micro)
	microL := k.Sans.Atlas(ts.Micro)
	x := r.X
	right := r.X + r.W

	// The stats take what the QUEUE label leaves of the row, a pad apart.
	label := pane.SpacedWidth(microL, "QUEUE", 2)
	vit := k.statsLine(k.Buf[:0], r.W-label-k.Pad(), micro)
	render.DrawFitBytes(c, micro, vit, right-micro.MeasureBytes(vit), r.Y, micro.MeasureBytes(vit), k.Tone(th.TextDim))
	render.DrawSpacedFit(c, microL, "QUEUE", x, r.Y, 2, label, k.Tone(th.TextDim))
	if len(k.qrows) == 0 {
		if r.H >= 2*microL.LineHeight {
			render.DrawSpacedFit(c, microL, "QUEUE CLEAR", x, r.Y+microL.LineHeight, 2, r.W*2/5, k.Tone(th.TextDim))
		}
		return
	}
	colW := x + r.W*46/100
	colP := x + r.W*72/100
	colA := x + r.W*84/100
	y := r.Y + microL.LineHeight
	rowH := micro.LineHeight + 2
	fit := (r.Y + r.H - y) / rowH
	if fit < 1 {
		return
	}
	shown := len(k.qrows)
	if shown > fit {
		shown = fit - 1 // the last row counts the rest
	}
	for i := 0; i < shown; i++ {
		qr := &k.qrows[i]
		// The three states, in the operator's own words (2026-12-15): "IF
		// something is running, I want it to go another color like ORANGE or
		// something and vibrate like when GPU is at 100 at the header ... and when
		// it finishes running and the grace starts counting, I want it go blue ...
		// and pulse like it does now and fade away slowly" — over the grace span
		// ("fade away in the time of the grace").
		//   RUNNING: warm orange (th.Warn) + a tremor (the header's 100% gauge
		//     heat) — the work is burning.
		//   GRACE: the running accent (blue) + a per-second breath + a slow fade
		//     toward the glass over graceSpan from the observed finish.
		//   WAITING: the dim resting ink, untouched.
		stateCol := k.Tone(stateColor(qr.running, qr.ghost, th))
		whoCol := k.Tone(whoColor(qr.running, qr.ghost, th))
		prioCol := k.Tone(prioColor(qr.prio, th))
		ageCol := k.Tone(th.TextDim)
		switch {
		case qr.ghost:
			// A finished row: the grace is counting from its observed finish. Fade
			// toward the glass over graceSpan with the per-second breath.
			if s := k.graceScale(qr.finishedAt); s < 1 {
				stateCol = scaleColor(stateCol, s)
				whoCol = scaleColor(whoCol, s)
				prioCol = scaleColor(prioCol, s)
				ageCol = scaleColor(ageCol, s)
			}
		case qr.running:
			// Actively running: orange and vibrating (the tremor before the
			// grace kicks in).
			vib := 1 - graceVibAmt*(0.5+0.5*math.Sin(2*math.Pi*graceVibHz*k.Clock()))
			stateCol = scaleColor(stateCol, vib)
			whoCol = scaleColor(whoCol, vib)
			prioCol = scaleColor(prioCol, vib)
			ageCol = scaleColor(ageCol, vib)
		}
		// The running row's tremor: the same shake the header's 100% gauge carries
		// (operator 2026-12-15: "vibrate like when GPU is at 100 at the header same
		// effect") — the row's whole text shakes a pixel on two incommensurate
		// frequencies, the card chewing. A finished/waiting row holds still.
		jx, jy := 0, 0
		if qr.running {
			jx, jy = queueTremor(k.Clock())
		}
		render.DrawFit(c, micro, qr.state, x+jx, y+jy, colW-x-6, stateCol)
		who := qr.who
		if qr.count > 1 {
			who += " \u00d7" + strconv.Itoa(qr.count)
		}
		render.DrawFit(c, micro, who, colW+jx, y+jy, colP-colW-6, whoCol)
		render.DrawFit(c, micro, qr.prio, colP+jx, y+jy, colA-colP-6, prioCol)
		render.DrawFit(c, micro, qr.age, colA+jx, y+jy, right-colA, ageCol)
		y += rowH
	}
	if shown < len(k.qrows) {
		// The hidden rows are batches: count the jobs they stand for, not the rows.
		hidden := 0
		for _, qr := range k.qrows[shown:] {
			hidden += qr.count
		}
		more := append(strconv.AppendInt(append(k.Buf[:0], '+'), int64(hidden), 10), " MORE"...)
		c.DrawTextBytes(microL, more, x, y, k.Tone(th.TextDim))
	}
}
