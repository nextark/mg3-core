package lifecycle

// The no-pin runtime key's spelling is owned by the JSON contract
// (config.ModelCurrent) and interpreted by the slot actor (slot.RuntimeNoPin);
// the two spellings are pinned together here.

import (
	"testing"

	"github.com/nextark/mg3-core/core/config"
	"github.com/nextark/mg3-core/core/execution/slot"
)

func TestNoPinRuntimeSpellingIsPinned(t *testing.T) {
	t.Parallel()
	if config.ModelCurrent != slot.RuntimeNoPin {
		t.Fatalf("config.ModelCurrent %q != slot.RuntimeNoPin %q", config.ModelCurrent, slot.RuntimeNoPin)
	}
}
