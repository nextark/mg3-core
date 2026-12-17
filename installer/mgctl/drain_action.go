package main

// `mgctl drain status|release` (2026-12-09, incident): the operator's way into
// and out of a standing queue hold WITHOUT a live deploy process. A deploy's
// all-priority freeze is durable across a control restart on purpose (a
// rollback's verification must not drop the barrier), so when a deploy process
// dies mid-wait the freeze stands until its own deadline — and its only pre-
// deadline release was a gateway DELETE carrying the deploy's internal reason
// string, which no one had. The queue core already answers an operator
// release: a DELETE with NO reason releases whatever stands (INV-queue-24:
// "a clear without a reason is the operator's release"). This action is that
// release, by name, plus the read that tells the operator a hold is standing
// at all. It holds no grant and needs none: it talks to the local gateway on
// the single ingress (127.0.0.1:9090), exactly like deploy's drain calls —
// and it is refused as root (the helper role is systemctl-only).
import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

const (
	drainAction = "drain"
	drainHost   = "127.0.0.1:9090"
	drainURL    = "http://127.0.0.1:9090/v1/queue/drain"
)

// drainState is the standing hold on the wire (GET /v1/queue/drain, the
// gateway's drainViewOf of the queue's standing() — so a hold past its
// deadline already reads as null / none standing).
type drainState struct {
	Active    bool    `json:"-"`
	SinceUnix float64 `json:"since_unix"`
	UntilUnix float64 `json:"until_unix"`
	Reason    string  `json:"reason"`
	FreezeAll bool    `json:"freeze_all"`
}

// drainAPI is the gateway seam: tests drive a fake, production is HTTP on the
// single ingress.
type drainAPI struct {
	state   func(ctx context.Context) (drainState, error)
	release func(ctx context.Context) (bool, error)
}

// drainAPIFactory builds the gateway seam. It defaults to a hermetic "none
// standing" so a unit test (or a tooling call) never reaches the live gateway
// by accident; main() wires the real HTTP client (liveDrainAPI) before run().
var drainAPIFactory = func() *drainAPI {
	return &drainAPI{
		state:   func(context.Context) (drainState, error) { return drainState{}, nil },
		release: func(context.Context) (bool, error) { return false, nil },
	}
}

// liveDrainAPI is the production gateway client: HTTP on the single ingress.
func liveDrainAPI() *drainAPI {
	get := func(ctx context.Context, method string) (*json.RawMessage, *bool, int, error) {
		req, err := http.NewRequestWithContext(ctx, method, drainURL, nil)
		if err != nil {
			return nil, nil, 0, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("gateway %s unreachable: %v (is mg3-control running?)", drainHost, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if err != nil {
			return nil, nil, 0, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, nil, resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
		}
		var out struct {
			Drain    *json.RawMessage `json:"drain"`
			Released *bool            `json:"released"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, nil, resp.StatusCode, fmt.Errorf("unreadable drain answer: %s", string(body))
		}
		return out.Drain, out.Released, resp.StatusCode, nil
	}
	return &drainAPI{
		state: func(ctx context.Context) (drainState, error) {
			raw, _, code, err := get(ctx, http.MethodGet)
			if err != nil {
				return drainState{}, err
			}
			if code != http.StatusOK {
				return drainState{}, fmt.Errorf("GET %s: HTTP %d", drainURL, code)
			}
			if raw == nil {
				return drainState{}, nil // none standing
			}
			var st drainState
			if err := json.Unmarshal(*raw, &st); err != nil {
				return drainState{}, err
			}
			st.Active = true // the gateway sends the object only while a hold stands
			return st, nil
		},
		release: func(ctx context.Context) (bool, error) {
			_, released, _, err := get(ctx, http.MethodDelete)
			if err != nil {
				return false, err
			}
			// A reasonless DELETE is the operator's release (INV-queue-24); the
			// gateway answers released=true when it stood, false when not.
			return released != nil && *released, nil
		},
	}
}

func runDrain(args []string, ctl *control, api *drainAPI, isRoot bool) int {
	if isRoot {
		return ctl.refuse("the helper role (as root) is systemctl-only — run `mgctl drain …` as yourself: the gateway is local (%s) and needs no privilege", drainHost)
	}
	switch len(args) {
	case 0:
		return ctl.refuseUsage("drain names no sub-action")
	case 1:
		switch args[0] {
		case "status":
			return drainStatus(ctl, api)
		case "release":
			return drainRelease(ctl, api)
		}
	}
	return ctl.refuse("unknown drain sub-action %q — the set is status|release", args[0])
}

// drainStatus answers the question that was invisible on 2026-12-09: is a hold
// standing on the queue right now, and what ends it.
func drainStatus(ctl *control, api *drainAPI) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := api.state(ctx)
	if err != nil {
		fmt.Fprintf(ctl.errw, "mgctl drain status: cannot read the queue hold: %v\n", err)
		return exitFailed
	}
	if !st.Active {
		fmt.Fprintln(ctl.out, "queue hold: none standing (the queue admits normally)")
		return exitOK
	}
	kind := "drain (new P2-P5 held; P1 and running work run)"
	if st.FreezeAll {
		kind = "FREEZE (ALL priorities held — the deploy barrier)"
	}
	until := time.Unix(0, int64(st.UntilUnix*1e9))
	fmt.Fprintf(ctl.out, "queue hold: %s — since %s until %s (%ds left) reason=%q\n",
		kind, time.Unix(0, int64(st.SinceUnix*1e9)).Format(time.TimeOnly),
		until.Format(time.TimeOnly), int(time.Until(until).Seconds()), st.Reason)
	fmt.Fprintln(ctl.out, "queue hold: clear it now:  mgctl drain release")
	return exitOK
}

// drainRelease is the operator's release: a reasonless DELETE, which the queue
// core accepts for whatever stands — a deploy freeze included (a named clear is
// the deploy's own; the operator's is the unnamed one, INV-queue-24).
func drainRelease(ctl *control, api *drainAPI) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	released, err := api.release(ctx)
	if err != nil {
		// The release was attempted and answered (or the gateway was not
		// reached): a failure, not a refusal — and the deadline remains the
		// backstop the operator can still rely on.
		fmt.Fprintf(ctl.errw, "mgctl drain release: %v — a standing hold still ends at its own deadline\n", err)
		return exitFailed
	}
	if !released {
		fmt.Fprintln(ctl.out, "queue hold: none standing (nothing released)")
		return exitOK
	}
	fmt.Fprintln(ctl.out, "queue hold: released — the queue resumes now")
	return exitOK
}

// drainLine is the standing hold, one line for `mgctl status`: the operator
// restarts a unit and the hold's the thing he needs to see (2026-12-09: two
// plane restarts in a row while a freeze stood, and status showed none of it).
func drainLine(out io.Writer, api *drainAPI) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := api.state(ctx)
	if err != nil {
		fmt.Fprintf(out, "queue hold: unreadable (%v)\n", err)
		return
	}
	if !st.Active {
		fmt.Fprintln(out, "queue hold: none standing")
		return
	}
	kind := "drain (P2-P5)"
	if st.FreezeAll {
		kind = "FREEZE (ALL priorities — clear with `mgctl drain release`)"
	}
	fmt.Fprintf(out, "queue hold: %s until %s reason=%q\n", kind,
		time.Unix(0, int64(st.UntilUnix*1e9)).Format(time.TimeOnly), st.Reason)
}
