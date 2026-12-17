// Package testing provides test doubles for the device control seam (S2).
//
// A device-runtime adapter's client satisfies device.DeviceControl
// structurally. For tests, use FakeDeviceControl to stand in for a real
// device pack without importing the kernel's internals.
package testing

import (
	"context"
	"sync"

	"github.com/nextark/mg3-core/core/execution/device"
)

// FakeDeviceControl is a configurable test double for device.DeviceControl.
// Set the function fields to control what each verb returns.
type FakeDeviceControl struct {
	// StatusFn returns the status. If nil, Status returns a default ready state.
	StatusFn func(ctx context.Context) (device.Status, error)
	// SelectFn returns the transition result for a profile select. If nil,
	// Select returns an empty transition.
	SelectFn func(ctx context.Context, profile string) (device.TransitionResult, error)
	// StartFn returns the transition result for start. If nil, Start returns
	// an empty transition.
	StartFn func(ctx context.Context) (device.TransitionResult, error)
	// StopFn returns the transition result for stop. If nil, Stop returns an
	// empty transition.
	StopFn func(ctx context.Context) (device.TransitionResult, error)

	mu sync.Mutex
}

func (f *FakeDeviceControl) Status(ctx context.Context) (device.Status, error) {
	if f.StatusFn != nil {
		return f.StatusFn(ctx)
	}
	return device.Status{State: "ready", Profile: "test", Busy: false}, nil
}

func (f *FakeDeviceControl) Select(ctx context.Context, profile string) (device.TransitionResult, error) {
	if f.SelectFn != nil {
		return f.SelectFn(ctx, profile)
	}
	return device.TransitionResult{Status: device.Status{State: "ready", Profile: profile}}, nil
}

func (f *FakeDeviceControl) Start(ctx context.Context) (device.TransitionResult, error) {
	if f.StartFn != nil {
		return f.StartFn(ctx)
	}
	return device.TransitionResult{Status: device.Status{State: "ready", Profile: "test"}}, nil
}

func (f *FakeDeviceControl) Stop(ctx context.Context) (device.TransitionResult, error) {
	if f.StopFn != nil {
		return f.StopFn(ctx)
	}
	return device.TransitionResult{Status: device.Status{State: "stopped", Profile: "test"}}, nil
}

// Compile-time check: FakeDeviceControl satisfies the seam.
var _ device.DeviceControl = (*FakeDeviceControl)(nil)