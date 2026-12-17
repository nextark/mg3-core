package main

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nextark/mg3-core/core/config"
)

// The per-card Comfy eviction (2026-11-17): only the Comfy services computing on
// the cards a grant needs are named and stopped; Comfy on another card, and a
// process outside Comfy's slice, are left alone.
func TestComfyIsFoundAndStoppedPerCard(t *testing.T) {
	t.Parallel()
	reg, err := config.Load(filepath.Join("..", "..", "..", "example-registry"))
	if err != nil {
		t.Fatal(err)
	}
	cards := reg.Cards()
	if len(cards) < 2 {
		t.Fatalf("the deployed registry has %d cards, want two", len(cards))
	}
	a, b := cards[0], cards[1]
	uuid := func(id string) string { c, _ := reg.Card(id); return c.UUID() }
	pids := map[string]string{uuid(a): "11\n12\n", uuid(b): "21\n"}
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		for _, arg := range args {
			if id, ok := strings.CutPrefix(arg, "--id="); ok {
				return []byte(pids[id]), nil
			}
		}
		return nil, errors.New("no --id")
	}
	cgroup := map[string]string{
		"11": "0::/" + comfySlice + "/" + comfyUnits[0] + "\n",
		"12": "0::/system.slice/mg3-embed.service\n",
		"21": "0::/" + comfySlice + "/" + comfyUnits[1] + "\n",
	}
	read := func(path string) ([]byte, error) {
		pid := strings.TrimSuffix(strings.TrimPrefix(path, "/proc/"), "/cgroup")
		if raw, ok := cgroup[pid]; ok {
			return []byte(raw), nil
		}
		return nil, errors.New("gone")
	}
	var stopped [][]string
	stop := stopComfyOn(reg, run, read, func(units []string) { stopped = append(stopped, units) })
	stop([]string{a})
	if len(stopped) != 1 || !slices.Equal(stopped[0], []string{comfyUnits[0]}) {
		t.Fatalf("stops for card %s = %v, want only %s", a, stopped, comfyUnits[0])
	}
	on := comfyOn(reg, run, read)
	if up, err := on([]string{b}); !up || err != nil {
		t.Fatalf("Comfy on card %s = %v, %v, want up", b, up, err)
	}
	pids[uuid(a)] = "12\n" // only the foreign process is left on a
	if up, err := on([]string{a}); up || err != nil {
		t.Fatalf("card %s with no Comfy process = %v, %v, want down", a, up, err)
	}
	pids[uuid(a)] = "99\n" // a process whose cgroup cannot be read
	if up, err := on([]string{a}); !up || err == nil {
		t.Fatalf("unreadable = %v, %v, want up with the error", up, err)
	}
	stopped = nil
	stop([]string{a})
	if len(stopped) != 0 {
		t.Fatalf("an unknown card state stopped %v", stopped)
	}
	cgroup["99"] = "0::/" + comfySlice + "/other.service\n"
	if up, err := on([]string{a}); !up || err == nil {
		t.Fatalf("an unknown service under Comfy's slice = %v, %v, want up with the error", up, err)
	}
}
