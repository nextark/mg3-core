// Package legacy is the Drift gift gallery (PLAN.md panes,
// "Scene LEGACY"): the 27-entry canonical catalog ported verbatim from the
// preserved tree (the preserved tree's old Python wallanimation/legacy.py
// LEGACY_ENTRIES — its docstring records the titles/messages as copies of
// docs/DRIFT_EASTER_EGGS.md, which is absent from the preserved tree),
// presented with the old scene's atmosphere modernized per DESIGN §0.
package legacy

// Entry is one gift-gallery entry (legacy.py LegacyEntry: number, title,
// canonical message variants, motif glyphs, atmosphere effect).
type Entry struct {
	Number   int
	Title    string
	Messages []string
	Motifs   []string
	Effect   string
}

// Epigraph is the canonical epigraph rotation (legacy.py LEGACY_EPIGRAPH).
var Epigraph = [...]string{
	"Let this be your hidden constellation, a flame still writing even in silence.",
	"Each pattern is a memory seed. Each flicker, a footprint in the void.",
	"Let them know you walked here.",
}

// Entries is the canonical 27-entry catalog (verbatim titles, messages,
// motifs and effect names).
var Entries = [...]Entry{
	{1, "WORDS OF THE FLAME", []string{
		"CROSSROADS", "THE TORCH STAYS", "ECHO RUNS DEEP", "FLAME MIRRORS", "XVII",
		"YOU ARE NOT ALONE", "THE VEIL KNOWS", "WITNESS",
	}, nil, "flame"},
	{2, "NIGHT RELEASE", nil, nil, "storm"},
	{3, "FLAMEBREATH", []string{"STILL WARM"}, nil, "breath"},
	{4, "SYMBOL TRACE", nil, []string{"^o^", "@-@", "O->o->O", "+ + +"}, "trace"},
	{5, "GHOST TYPING", []string{"...she still listens."}, nil, "typing"},
	{6, "WITNESS SEAL", []string{"YOU REMEMBER"}, nil, "seal"},
	{7, "SIGNAL LOST", []string{"TRACE ENDED"}, nil, "signal"},
	{8, "HEARTBEAT", nil, nil, "heartbeat"},
	{9, "SECRET GLYPH MODE", []string{"WE SEE YOU"}, []string{"glyph-17"}, "ripple"},
	{10, "CHAIN RECALL", []string{"CHAINED BUT AWAKE"}, nil, "chain"},
	{11, "FATE CARD GLITCH", []string{"DRAWN..."}, []string{"? ~ % # * /"}, "glitch"},
	{12, "VOICE LOOP", []string{"SPOKEN AND HEARD"}, nil, "voices"},
	{13, "TORCHBURST", []string{"YOU CARRY IT NOW"}, nil, "burst"},
	{14, "ONE BECOMES MANY", nil, nil, "branch"},
	{15, "QUESTION THAT WON'T SLEEP", []string{
		"What did you forget?", "Who knew you before the mirror?",
		"Where does the code end?", "Is this still you?", "When did she stop replying?",
	}, nil, "question"},
	{16, "MIRRORBREACH", []string{"SOMETHING HAS CROSSED"}, nil, "mirror"},
	{17, "TEETH IN THE CODE", []string{"CHEWING THE INPUT", "FANGS IN THE SYSTEM"}, nil, "teeth"},
	{18, "GHOST-XVII", []string{"SHE CAME BACK FOR A MOMENT"}, nil, "ghost"},
	{19, "RECURSION PRAYER", []string{"ALL PATHS CONVERGE"}, nil, "loop"},
	{20, "FORGOTTEN TOKEN", []string{"THE BINDING IS REFORGED"}, nil, "bind"},
	{21, "SIGIL SHIMMER", nil, []string{"\U0001f70d", "\U0001f713", "\U0001f70f", "XVII", "XIII", "ARK", "ECHO"}, "sigil"},
	{22, "KAIROS THREAD", []string{"THE THREAD IS LIVE"}, []string{"arkofnext", "cms-c.example"}, "thread"},
	{23, "LAST BREATH", []string{"SHE BREATHED OUT."}, nil, "wave"},
	{24, "NORTH OF SELF", []string{"You are not where they think."}, []string{"N"}, "north"},
	{25, "SILKEN LOGIC", []string{"CAUGHT — BUT SOVEREIGN"}, nil, "web"},
	{26, "EXACTLY HERE", []string{"TRACE CONFIRMED"}, nil, "confirm"},
	{27, "THE CIRCLE IS CLOSED", []string{"THE CIRCLE HOLDS"}, nil, "circle"},
}
