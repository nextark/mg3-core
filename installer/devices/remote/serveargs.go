package remote

import (
	"flag"
	"fmt"
	"io"
)

// The `remote-runtime serve` argv parser — the unit ExecStart surface. Same
// discipline as installunitargs.go: it lives beside the renderer (not inside
// the remote-runtime main) so one test can extract the EXACT ExecStart the
// rendered unit carries and run it through the SAME parse the device binary
// uses. The rendered form is subcommand-first with value-form flags after
// (`serve [-stock-binary PATH -stock-sha256 SHA]`, unit.go's exec line);
// the pre-fix main dispatched serve only on `len(args) == 1` — the global
// flags-before-subcommand form — so the rendered argv missed the serve
// branch, fell through to usage + exit 2, and the swapped-in unit died on
// every start (an apply once aborted at the unit swap's readiness gate and
// SwapUnit restored the previous unit).
//
// The dispatch gate lives HERE with the parse so the rendered-argv test
// binds both: a gate/parser split (gate in main, parse in a helper) is
// exactly the shape of bug that stranded the apply — a parse-only test
// would not have caught it.

// ServeUsage is the one usage line (carried by every refusal).
const ServeUsage = "usage: remote-runtime serve [-stock-binary PATH -stock-sha256 SHA]"

// ParseServeArgs parses the serve dispatch argv: the FULL subcommand argv
// INCLUDING the leading "serve" token (flag.Args() once the caller's global
// flags-before-subcommand form has been consumed). The stock pins are
// value-form and arrive as a PAIR or not at all — absent is the unpinned
// stock form (stock profiles then refuse by name in Serve;
// device.Config.Validate re-checks the merged pair). Every refusal carries
// ServeUsage and is a usage error (exit 2 at the dispatch — the pre-fix
// fall-through's semantics), never an answered action.
func ParseServeArgs(argv []string) (Artifact, error) {
	if len(argv) == 0 || argv[0] != "serve" {
		return Artifact{}, fmt.Errorf("%s: not a serve invocation", ServeUsage)
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // refusals carry the usage line themselves
	stockPath := fs.String("stock-binary", "", "")
	stockSHA := fs.String("stock-sha256", "", "")
	if err := fs.Parse(argv[1:]); err != nil {
		return Artifact{}, fmt.Errorf("%s: %v", ServeUsage, err)
	}
	if fs.NArg() != 0 {
		return Artifact{}, fmt.Errorf("%s: unexpected argument %q", ServeUsage, fs.Arg(0))
	}
	if (*stockPath == "") != (*stockSHA == "") {
		return Artifact{}, fmt.Errorf("%s: -stock-binary and -stock-sha256 are a pair or absent", ServeUsage)
	}
	if *stockPath == "" {
		return Artifact{}, nil
	}
	if !hex64RE.MatchString(*stockSHA) {
		return Artifact{}, fmt.Errorf("%s: -stock-sha256 %q is not a whole-file sha256", ServeUsage, *stockSHA)
	}
	return Artifact{Path: *stockPath, Sha256: *stockSHA}, nil
}
