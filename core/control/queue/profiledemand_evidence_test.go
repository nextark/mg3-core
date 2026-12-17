package queue

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/wire"
)

// 2026-10-29 final-wire decision:
//
//	(1) the queue's named-profile demand carries the cold gate's fallback-
//	    demand evidence (the proven DemandRow mirror: unit + job id + live
//	    owner proof + eligible) and
//	(4) the demand's chat/coding class derives from the demanding job's
//	    PERSONA capability (llm.coding vs llm.chat — the caller's model name
//	    IS the persona), never the HTTP route; a named-model hold demand is
//	    switch demand REGARDLESS of class.

type evidenceFeed struct {
	batches [][]wire.ProfileDemand
}

func (f *evidenceFeed) PublishProfileDemand(batch []wire.ProfileDemand) error {
	f.batches = append(f.batches, batch)
	return nil
}

type proofLedger struct{ proof string }

func (l proofLedger) LiveOwnerProof(j Job) string                        { return l.proof }
func (l proofLedger) PublishDemand(entry string, rows []DemandRow) error { return nil }
func (l proofLedger) WithdrawDemand(entry string, jobIDs []string) error { return nil }
func (l proofLedger) SignalWait(entry, jobID string, p int, u string) error {
	return nil
}
func (l proofLedger) WithdrawWait(entry string, jobIDs []string) error { return nil }

// fixedProfiles reports one loaded profile for every job's chain (the
// reported profile surface's test shape).
type fixedProfiles struct{ loaded string }

func (p fixedProfiles) LoadedProfile(j Job) string { return p.loaded }
func (p fixedProfiles) EntryProfile(string) string { return p.loaded }

func evidenceRegistry(t *testing.T) *config.Registry {
	t.Helper()
	files := map[string]string{
		"models.json": `{"models": {
			"model-coding": {"id": "model-coding", "path": "/var/lib/mg3/models/model-coding.gguf",
				"quantization": "Q6_K_M", "context": 98304, "kv_type": "Q8_K", "size_bytes": 1},
			"model-o-chat": {"path": "/data/device-a/models/Model-O-1.0-9B-MTP-Q6_K.gguf",
				"quantization": "Q6_K", "context": 65536, "kv_type": "Q8_K"},
			"model-coder": {"path": "/data/device-a/models/model-coder.gguf",
				"quantization": "Q5_K_M", "context": 65536, "kv_type": "Q8_K"},
			"model-coder-alt": {"path": "/data/device-a/models/model-medium.gguf",
				"quantization": "IQ2", "context": 65536, "kv_type": "Q8_K"}}}`,
		"cards.json": `{"card-GPU-11111111-2222-3333-4444-555555555555": {
			"uuid": "GPU-11111111-2222-3333-4444-555555555555", "bdf": "00000000:01:00.0",
			"vram_floor_mb": 30000, "resident_lane": "model-coding", "resident_model_key": "model-coding"},
			"slots": {"remote-device-a": {"host": "127.0.0.1", "port": 8081,
				"endpoint": "http://127.0.0.1:8081/v1/chat/completions", "enabled": true,
				"model": "model-o-chat", "idle_grace_seconds": 300, "switch_backoff_secs": 60,
				"profiles": {
					"model-o-chat": {"model": "/data/device-a/models/Model-O-1.0-9B-MTP-Q6_K.gguf", "context_tokens": 65536, "gpu_kv": true},
					"model-coder": {"model": "/data/device-a/models/model-coder.gguf", "context_tokens": 65536, "gpu_kv": true},
					"model-coder-alt": {"model": "/data/device-a/models/model-medium.gguf", "context_tokens": 65536, "gpu_kv": true}}}},
			"queue": {"band_wait_secs": {"1": 300, "2": 900, "3": 1800, "4": 3600, "5": 7200}}}`,
		"personas.json": `{"personas": [
			{"persona": "device-a-coder", "capabilities": ["llm.coding"], "model": "model-coder-alt",
				"card_chain": ["remote-device-a"], "default_priority": 3},
			{"persona": "device-a-chat", "capabilities": ["llm.chat"], "model": "model-coder",
				"card_chain": ["remote-device-a"], "default_priority": 3},
			{"persona": "device-a-parent", "capabilities": ["llm.chat", "llm.coding"], "model": "model-coder-alt",
				"card_chain": ["remote-device-a"], "default_priority": 3}]}`,
	}
	return loadFixture(t, files)
}

// TestProfileDemandCarriesClassAndProof pins the final-wire evidence on the
// published rows: the demand's class rides the persona's capability (a
// coding persona is the coding class even when it carries llm.chat; a chat
// persona is the chat class), and the row carries the proven fallback-demand
// evidence (unit + job id + live owner proof + eligible).
func TestProfileDemandCarriesClassAndProof(t *testing.T) {
	reg := evidenceRegistry(t)
	feed := &evidenceFeed{}
	q := newFromStore(reg, newTempStore(t, "evidence"), Options{
		Clock:         NewFakeClock(time.Unix(1_730_000_000, 0)),
		Profiles:      fixedProfiles{loaded: "model-o-chat"}, // altRow/coderRow demand HOLDS
		Demand:        proofLedger{proof: "proof-live-1"},
		ProfileDemand: feed,
	})

	// The named-model hold demand (the exact profile is not loaded).
	coding := q.Admit(AdmitInput{Persona: "device-a-coder", NamedModel: "model-coder-alt",
		Payload: json.RawMessage(`{"messages":[]}`), NativeSession: fixtureIdentity(q, "device-a-coder")})
	if coding.Error != nil {
		t.Fatalf("Admit coding: %v", coding.Error)
	}
	chat := q.Admit(AdmitInput{Persona: "device-a-chat", NamedModel: "model-coder",
		Payload: json.RawMessage(`{"messages":[]}`)})
	if chat.Error != nil {
		t.Fatalf("Admit chat: %v", chat.Error)
	}

	rows := map[string]wire.ProfileDemand{}
	for _, batch := range feed.batches {
		for _, r := range batch {
			if r.Profile != nil {
				rows[*r.Profile+"|"+r.JobID] = r
			}
		}
	}
	// (i) the coding class derives from llm.coding; the proof fields land.
	altRow := rows["model-coder-alt|"+coding.Job.JobID]
	if altRow.Class != wire.ProfileDemandClassCoding {
		t.Errorf("coding class = %q, want %q (the persona's capability, not the route)", altRow.Class, wire.ProfileDemandClassCoding)
	}
	if altRow.Unit != "model-coder-alt" || altRow.JobID != coding.Job.JobID ||
		altRow.LiveOwnerProof != "proof-live-1" || !altRow.Eligible {
		t.Errorf("fallback-demand evidence = %+v, want unit=model-coder-alt + job + proof + eligible", altRow)
	}
	// (ii) a named-model hold demand is switch demand REGARDLESS of class:
	// the chat class publishes its demand row exactly like the coding class.
	coderRow := rows["model-coder|"+chat.Job.JobID]
	if coderRow.Class != wire.ProfileDemandClassChat {
		t.Errorf("chat class = %q, want %q", coderRow.Class, wire.ProfileDemandClassChat)
	}
	if coderRow.JobID == "" || coderRow.LiveOwnerProof == "" {
		t.Errorf("chat-class named demand must carry its proof too: %+v", coderRow)
	}
}

// TestProfileDemandMixedCapabilityIsCoding pins the class rule's stricter
// identity: a persona carrying BOTH llm.chat and llm.coding is the coding
// class (the caller's model name IS the persona; the class rides the
// capability set).
func TestProfileDemandMixedCapabilityIsCoding(t *testing.T) {
	reg := evidenceRegistry(t)
	feed := &evidenceFeed{}
	q := newFromStore(reg, newTempStore(t, "mixed"), Options{
		Clock:         NewFakeClock(time.Unix(1_730_000_000, 0)),
		Profiles:      fixedProfiles{loaded: "model-o-chat"},
		Demand:        proofLedger{proof: "proof-live-1"},
		ProfileDemand: feed,
	})
	adm := q.Admit(AdmitInput{Persona: "device-a-parent", NamedModel: "model-coder-alt",
		Payload: json.RawMessage(`{"messages":[]}`), NativeSession: fixtureIdentity(q, "device-a-parent")})
	if adm.Error != nil {
		t.Fatalf("Admit: %v", adm.Error)
	}
	found := false
	for _, batch := range feed.batches {
		for _, r := range batch {
			if r.Profile != nil && *r.Profile == "model-coder-alt" {
				found = true
				if r.Class != wire.ProfileDemandClassCoding {
					t.Errorf("mixed-capability class = %q, want %q", r.Class, wire.ProfileDemandClassCoding)
				}
			}
		}
	}
	if !found {
		t.Fatal("the mixed-capability named demand must publish its row")
	}
}

// TestProfileDemandUnnamedChatNeverDemands pins rule 3's shape: unnamed chat
// demand (no named model) is never a named-profile demand row — the anchor
// serves it without switching, and the frame set stays empty (rule 3 governs
// unnamed chat demand; ProfilePolicy.Chat itself is untouched).
func TestProfileDemandUnnamedChatNeverDemands(t *testing.T) {
	reg := evidenceRegistry(t)
	feed := &evidenceFeed{}
	q := newFromStore(reg, newTempStore(t, "unnamed"), Options{
		Clock:         NewFakeClock(time.Unix(1_730_000_000, 0)),
		Profiles:      fixedProfiles{loaded: "model-o-chat"},
		Demand:        proofLedger{proof: "proof-live-1"},
		ProfileDemand: feed,
	})
	adm := q.Admit(AdmitInput{Persona: "device-a-chat",
		Payload: json.RawMessage(`{"messages":[]}`)})
	if adm.Error != nil {
		t.Fatalf("Admit: %v", adm.Error)
	}
	for _, batch := range feed.batches {
		for _, r := range batch {
			t.Errorf("unnamed chat demand published a demand row: %+v", r)
		}
	}
}
