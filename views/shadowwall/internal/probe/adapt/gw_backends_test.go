package adapt

import (
	"testing"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/gwmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

var testCards = []state.GPUCard{{ID: "card-a", UUID: "GPU-080d"}, {ID: "card-b", UUID: "GPU-43ae"}}

func TestFromBackendsRows(t *testing.T) {
	t.Parallel()
	got := FromBackends(gwmon.Snapshot{
		Reported: true,
		Entries: []gwmon.Entry{
			{Entry: "card-GPU-43ae", Profile: "model-b-q4"},
			{Entry: "remote-slot-c", Profile: "model-c"},
		},
		Leases: []gwmon.Lease{
			{LeaseID: "gpu-worker-0fdce83886e4", Card: "card-GPU-080d", Priority: 1, Phase: "active"},
			{LeaseID: "gpu-coder-0fdce83886e5", Card: "card-GPU-43ae", Priority: 2, Phase: "parked", IdleSecs: 61},
		},
		Generations: []gwmon.Generation{
			{Model: "model-a-q5", Card: "card-GPU-080d", DecodeTPS: 90}, // unloaded since
			{Model: "model-c", Card: "remote-slot-c", DecodeTPS: 12},
			{Model: "model-b-q4", Card: "card-GPU-43ae", DecodeTPS: 40, GeneratedTokens: 400, FinishedTS: 100}, // span [90,100]
			{Model: "model-b-q4", Card: "card-GPU-43ae", DecodeTPS: 30, GeneratedTokens: 150, FinishedTS: 85},  // span [80,85]: sequential, not concurrent
		},
	}, testCards)
	want := []state.HostCard{
		{ID: "card-a", Holder: "worker", Priority: 1, Phase: "active"},
		{ID: "card-b", Model: "model-b-q4", Online: true, Holder: "coder", Priority: 2, Phase: "parked", IdleS: 61, TokPerSec: 40, HasPace: true, Answers: "model-b-q4", AnsweredAt: 100},
		{ID: "slot-c", Model: "model-c", Online: true, TokPerSec: 12, HasPace: true, Answers: "model-c"},
	}
	if len(got.Cards) != len(want) {
		t.Fatalf("rows = %+v", got.Cards)
	}
	for i := range want {
		if got.Cards[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, got.Cards[i], want[i])
		}
	}
}

// The card's rate is the TOTAL across its concurrent slots (operator
// 2026-12-10): every generation whose decode span intersects the newest one's
// is a slot the card served together with it, and their rates sum. A
// generation that served earlier (or only beside a non-newest one) does not
// count, and a render generation never does.
func TestFromBackendsTotalsTheConcurrentSlots(t *testing.T) {
	t.Parallel()
	snap := gwmon.Snapshot{
		Reported: true,
		Entries:  []gwmon.Entry{{Entry: "card-GPU-080d", Profile: "model-a-q5"}},
		Leases: []gwmon.Lease{
			{LeaseID: "4e7af28a-bb33-4f55-bb1f-9f28d1d8f8bc", Card: "card-GPU-080d", Role: "model-a-q5", Priority: 1, Phase: "active"},
		},
		Generations: []gwmon.Generation{
			{Model: "model-a-q5", Card: "card-GPU-080d", DecodeTPS: 100, GeneratedTokens: 500, FinishedTS: 100},                     // span [95,100]: the newest
			{Model: "model-a-q5", Card: "card-GPU-080d", DecodeTPS: 200, GeneratedTokens: 600, FinishedTS: 98},                      // span [95,98]: concurrent with the newest
			{Model: "model-a-q5", Card: "card-GPU-080d", DecodeTPS: 300, GeneratedTokens: 300, FinishedTS: 90},                      // span [89,90]: served earlier, not concurrent with the newest
			{Model: "model-a-q5", Card: "card-GPU-080d", DecodeTPS: 999, GeneratedTokens: 999, FinishedTS: 50},                      // far past
			{Kind: "render", Executor: "worker", Model: "render:render-model", Card: "card-GPU-080d", DecodeTPS: 5, FinishedTS: 99}, // a render generation: never an LLM slot
		},
	}
	got := FromBackends(snap, testCards[:1]).Cards[0]
	if !got.HasPace || got.TokPerSec != 300 {
		t.Errorf("concurrent slots = %+v, want the total 100+200 = 300", got)
	}
	if got.Answers != "model-a-q5" {
		t.Errorf("what answers = %q, want the newest generation's key", got.Answers)
	}
}

func TestFromBackendsUsesLiveDecodeBeforeTheFirstCompletion(t *testing.T) {
	t.Parallel()
	snapshot := gwmon.Snapshot{
		LiveDecodeTPS: map[string]float64{"card-GPU-43ae": 172.5},
		Entries:       []gwmon.Entry{{Entry: "card-GPU-43ae", Profile: "model-b"}},
	}
	cards := FromBackends(snapshot, testCards).Cards
	if !cards[1].HasPace || cards[1].TokPerSec != 172.5 || cards[0].HasPace {
		t.Fatalf("live decode rate was attributed incorrectly: %+v", cards)
	}
	snapshot.Generations = []gwmon.Generation{{Card: "card-GPU-43ae", Model: "model-b", DecodeTPS: 29}}
	got := FromBackends(snapshot, testCards).Cards[1]
	if got.TokPerSec != 172.5 || got.Answers != "model-b" {
		t.Fatalf("live display lost its rate or completion label: %+v", got)
	}
}

// While the arbiter's own runtime lease stands on a card, the card serves that
// runtime: its newest generation is the card's rate whatever key the completion was
// recorded under (the plane reported model-a-q5 loaded while recording its generations as
// model-a-q6, 2026-11-03). A client's lease carries no such claim.
func TestFromBackendsRateUnderARuntimeLease(t *testing.T) {
	t.Parallel()
	snap := gwmon.Snapshot{
		Reported: true,
		Entries:  []gwmon.Entry{{Entry: "card-GPU-080d", Profile: "model-a-q5"}},
		Leases: []gwmon.Lease{
			{LeaseID: "4e7af28a-bb33-4f55-bb1f-9f28d1d8f8bc", Card: "card-GPU-080d", Role: "model-a-q5", Priority: 1, Phase: "active"},
		},
		Generations: []gwmon.Generation{
			{Model: "model-a-q6", Card: "card-GPU-080d", DecodeTPS: 55, GeneratedTokens: 550, FinishedTS: 100}, // span [90,100]
			{Model: "model-a-q5", Card: "card-GPU-080d", DecodeTPS: 48, GeneratedTokens: 480, FinishedTS: 88},  // span [78,88]: sequential
		},
	}
	got := FromBackends(snap, testCards[:1]).Cards[0]
	if !got.HasPace || got.TokPerSec != 55 || got.Holder != "model-a-q5" {
		t.Errorf("under the runtime lease = %+v, want the newest generation's 55", got)
	}
	if got.Answers != "model-a-q6" || got.Model != "model-a-q5" {
		t.Errorf("what answers = %q (reported %q), want model-a-q6 answering on a card reported as model-a-q5", got.Answers, got.Model)
	}
	snap.Leases[0].Phase = "parked"
	if got := FromBackends(snap, testCards[:1]).Cards[0]; !got.HasPace || got.TokPerSec != 55 {
		t.Errorf("parked runtime lease = %+v, want the rate kept: the runtime is still loaded", got)
	}
	snap.Leases[0] = gwmon.Lease{LeaseID: "gpu-worker-0fdce83886e4", Card: "card-GPU-080d", Priority: 1, Phase: "active"}
	snap.Entries = nil
	if got := FromBackends(snap, testCards[:1]).Cards[0]; got.HasPace {
		t.Errorf("under a client's lease with nothing loaded = %+v, want no rate", got)
	}
}

func TestFromQueueTable(t *testing.T) {
	t.Parallel()
	got := FromQueue(gwmon.Snapshot{
		Rows: []gwmon.Row{
			{JobID: "j1", Status: "running", Priority: 1, Subject: "coder", NamedModel: "model-a-q5", Persona: "coder.q5", QueuedTS: 100, StartedTS: 104},
			{JobID: "j2", Status: "queued", Priority: 3, Subject: "root", Capability: "chat", QueuedTS: 110},
		},
		Leases: []gwmon.Lease{
			{LeaseID: "gpu-coder-0fdce83886e5", Card: "card-GPU-080d", Priority: 1, ActiveJobID: "j1", Phase: "active"},
			{LeaseID: "gpu-worker-0fdce83886e4", Card: "card-GPU-43ae", Priority: 1, ActiveJobID: "69669", Phase: "active"},
			{LeaseID: "gpu-worker-0fdce83886e6", Card: "card-GPU-43ae", Priority: 1, ActiveJobID: "60759", Phase: "parked"},
		},
	}, testCards)
	if len(got.Items) != 3 {
		t.Fatalf("items = %+v, want two rows and one active foreign lease", got.Items)
	}
	if r := got.Items[0]; !r.Running || r.Card != "card-a" || r.Persona != "coder.q5" || r.StartedAt != 104 {
		t.Errorf("running row = %+v", r)
	}
	if r := got.Items[1]; r.Running || r.Card != "" || r.Capability != "chat" || r.Priority != 3 {
		t.Errorf("queued row = %+v", r)
	}
	if r := got.Items[2]; !r.Running || r.Subject != "worker" || r.Card != "card-b" || r.QueuedAt != 0 {
		t.Errorf("foreign lease row = %+v", r)
	}
	if empty := FromQueue(gwmon.Snapshot{}, testCards); len(empty.Items) != 0 {
		t.Errorf("empty = %+v", empty)
	}
}

// A running row carries the card's loaded backend model — the same profile the
// header's card tag reads (operator 2026-12-08: see the card AND the model on a
// running queue row). The model comes from the entry's report; a row whose entry
// reported nothing carries none.
func TestFromQueueCarriesTheCardModel(t *testing.T) {
	t.Parallel()
	got := FromQueue(gwmon.Snapshot{
		Reported: true,
		Entries:  []gwmon.Entry{{Entry: "card-GPU-080d", Profile: "model-a-35b"}},
		Rows: []gwmon.Row{
			{JobID: "j1", Status: "running", Priority: 1, Persona: "coder", Entry: "card-GPU-080d", QueuedTS: 100, StartedTS: 104},
			{JobID: "j2", Status: "running", Priority: 2, Persona: "root", Entry: "card-GPU-43ae", QueuedTS: 105, StartedTS: 106},
		},
	}, testCards)
	if len(got.Items) != 2 {
		t.Fatalf("items = %+v, want two rows", got.Items)
	}
	if r := got.Items[0]; r.Model != "model-a-35b" || r.Card != "card-a" {
		t.Errorf("reported row = %+v, want the card-a's profile", r)
	}
	if r := got.Items[1]; r.Model != "" {
		t.Errorf("unreported row model = %q, want none", r.Model)
	}
}

// A running row that holds no lease (a remote slot's job) is placed by the entry
// that accepted it, and a waiting row carries the queue's hold and the card it
// names (operator 2026-11-17: "which one is being processed is not being marked").
func TestFromQueuePlacesLeaselessRowsAndNamesHolds(t *testing.T) {
	t.Parallel()
	got := FromQueue(gwmon.Snapshot{
		Rows: []gwmon.Row{
			{JobID: "j1", Status: "running", Priority: 5, Persona: "guard", Entry: "remote-slot-c"},
			{JobID: "j2", Status: "queued", Priority: 4, Persona: "drift", Entry: "remote-slot-c", Hold: "unreachable"},
			{JobID: "j3", Status: "queued", Priority: 3, Persona: "root", Hold: "residency_deferred"},
		},
	}, testCards)
	if len(got.Items) != 3 {
		t.Fatalf("items = %+v", got.Items)
	}
	if r := got.Items[0]; !r.Running || r.Card != "slot-c" {
		t.Errorf("lease-less running row = %+v, want card slot-c", r)
	}
	if r := got.Items[1]; r.Card != "" || r.Hold != "unreachable" || r.HoldOn != "slot-c" {
		t.Errorf("held waiting row = %+v", r)
	}
	if r := got.Items[2]; r.Hold != "residency_deferred" || r.HoldOn != "" {
		t.Errorf("policy-held row = %+v", r)
	}
}

// A card's label is the runtime the gateway's profile report says is loaded on it,
// never the runtime that answered last: the card-a answered under the key model-a-q6 while
// model-a-q5 was reported loaded (2026-11-17: the wall read q6), and a card the report no
// longer lists has nothing loaded whatever answered there before.
func TestFromBackendsLabelIsTheLoadedProfile(t *testing.T) {
	t.Parallel()
	snap := gwmon.Snapshot{
		Reported: true,
		Entries:  []gwmon.Entry{{Entry: "card-GPU-080d", Profile: "model-a-q5"}},
		Leases:   []gwmon.Lease{{LeaseID: "4e7af28a-bb33-4f55-bb1f-9f28d1d8f8bc", Card: "card-GPU-080d", Role: "model-a-q5", Priority: 1, Phase: "active"}},
		Generations: []gwmon.Generation{
			{Model: "model-a-q6", Card: "card-GPU-080d", DecodeTPS: 55},
		},
	}
	if got := FromBackends(snap, testCards[:1]).Cards[0]; got.Model != "model-a-q5" || !got.Online {
		t.Errorf("loaded card = %+v, want the reported model-a-q5", got)
	}
	snap.Entries = nil // the plane reports the entry unloaded: it is omitted
	got := FromBackends(snap, testCards[:1]).Cards[0]
	if got.Model != "" || got.Online {
		t.Errorf("unloaded card = %+v, want nothing loaded", got)
	}
}
