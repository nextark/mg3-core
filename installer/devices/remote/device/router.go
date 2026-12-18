package device

import (
	"context"
	"errors"
	"fmt"
	"sort"

	seam "github.com/nextark/mg3-core/core/execution/device" // the kernel S2 seam
	"github.com/nextark/mg3-core/installer/devices/remote"   // parent pack
)

// Handle is the device-side typed control interface: one request line in,
// one typed HTTP response out (the "HTTP-over-ssh" channel's device half).
// The route set is closed — an unregistered profile name is a 404 like an
// unknown route, and every body this handler emits must pass its own strict
// decoder (seam.StrictBody).
func (c *Controller) Handle(ctx context.Context, req seam.Request) seam.Response {
	switch req.Method {
	case "GET":
		switch req.Path {
		case "/lifecycle":
			return c.respond(200, c.lifecycle())
		case "/status":
			status, err := c.Status(ctx)
			if err != nil {
				return errorResponse(500, err)
			}
			return c.respond(200, status)
		default:
			return errorResponse(404, fmt.Errorf("no such control route: %s", req.Path))
		}
	case "POST":
		switch {
		case req.Path == "/control/start":
			return c.mutate(ctx, Action{Kind: ActStart})
		case req.Path == "/control/stop":
			return c.mutate(ctx, Action{Kind: ActStop})
		case req.Profile != "" && req.Path == "/control/select/"+req.Profile:
			profiles, err := c.Profiles()
			if err != nil {
				return errorResponse(500, err)
			}
			if _, ok := profiles[req.Profile]; !ok {
				return errorResponse(404, fmt.Errorf("profile %q is not registered", req.Profile))
			}
			return c.mutate(ctx, Action{Kind: ActSelect, Profile: req.Profile})
		default:
			return errorResponse(404, fmt.Errorf("no such control route: %s", req.Path))
		}
	}
	return errorResponse(405, fmt.Errorf("method %s is not in the closed action set", req.Method))
}

func (c *Controller) mutate(ctx context.Context, action Action) seam.Response {
	result, err := c.Transition(ctx, action)
	if err != nil {
		if errors.Is(err, errBusy) {
			return errorResponse(409, err)
		}
		return errorResponse(500, err)
	}
	body := seam.TransitionResult{Status: result.Status, KVSave: result.KVSave, KVRestore: result.KVRestore}
	return c.respond(200, body)
}

func (c *Controller) lifecycle() seam.Lifecycle {
	out := seam.Lifecycle{
		Unit:    c.Cfg.Unit,
		Actions: remote.ActionList(nil),
	}
	status, err := c.Status(context.Background())
	if err != nil {
		out.Ready = false
		out.State = "stopped"
		return out
	}
	out.Ready = status.State == "ready" && !status.Busy
	out.State = status.State
	out.Profile = status.Profile
	out.PID = status.PID
	if profiles, err := c.Profiles(); err == nil {
		for name := range profiles {
			out.RegisteredProfiles = append(out.RegisteredProfiles, name)
		}
		sort.Strings(out.RegisteredProfiles)
		out.Actions = remote.ActionList(out.RegisteredProfiles)
	}
	return out
}

func (c *Controller) respond(status int, body any) seam.Response {
	raw, err := seam.StrictBody(body)
	if err != nil {
		return errorResponse(500, fmt.Errorf("internal body shape: %w", err))
	}
	return seam.Response{Status: status, Body: raw}
}

func errorResponse(status int, err error) seam.Response {
	raw, derr := seam.StrictBody(seam.ErrorBody{Error: err.Error()})
	if derr != nil {
		raw = []byte(`{"error":"internal body shape"}`)
	}
	return seam.Response{Status: status, Body: raw}
}
