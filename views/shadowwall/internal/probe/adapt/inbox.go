package adapt

import (
	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/siteinboxmon"
	"github.com/nextark/mg3-core/views/shadowwall/internal/state"
)

// FromSiteInbox maps one watcher-unit read into domain "inbox": one wall
// lane per site-inbox lane, each carrying the old wall's exact display
// label (WATCHING / NOT INSTALLED / FAILED / OFFLINE / UNKNOWN). This is
// watcher availability only — mailbox content stays private.
func FromSiteInbox(s siteinboxmon.Snapshot) state.InboxWatchers {
	out := state.InboxWatchers{Lanes: make([]state.InboxWatch, 0, len(s.Lanes))}
	for _, l := range s.Lanes {
		out.Lanes = append(out.Lanes, state.InboxWatch{
			Name:    l.Name,
			Display: l.DisplayState(),
		})
	}
	return out
}
