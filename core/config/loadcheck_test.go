package config

import "testing"

func TestExampleRegistryLoads(t *testing.T) {
	reg, err := Load("../../example-registry")
	if err != nil {
		t.Fatalf("example-registry failed to load: %v", err)
	}
	t.Logf("loaded: %d models, %d cards, %d personas, %d slots",
		reg.ModelCount(), reg.CardCount(), reg.PersonaCount(), len(reg.Slots()))
}
