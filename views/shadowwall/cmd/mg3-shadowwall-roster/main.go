// Command mg3-shadowwall-roster publishes the ROSTER coder roster for the wall.
// ROSTER's socket is its full control API and belongs to the operator's account,
// so the service-account wall never holds it: this user unit runs as the
// operator, reads one session.snapshot per tick and atomically writes the
// sanitized projection the wall reads (rostermon/status.go). On a failed read it
// writes nothing, so the file ages and the wall's pane goes stale.
package main

import (
	"context"
	"log"
	"os/signal"
	"syscall"
	"time"

	"github.com/nextark/mg3-core/views/shadowwall/internal/probe/rostermon"
)

func main() {
	log.SetFlags(0) // the journal stamps every line
	log.SetPrefix("shadowwall-roster: ")
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	path := rostermon.StatusPath()
	collector := rostermon.New()
	failing := ""
	publish := func() {
		snap, err := collector.Fetch(ctx)
		if err == nil {
			err = rostermon.WriteStatus(path, snap)
		}
		switch {
		case err != nil && err.Error() != failing:
			failing = err.Error()
			log.Print(failing)
		case err == nil && failing != "":
			failing = ""
			log.Print("recovered")
		}
	}

	log.Printf("publishing %s every %s", path, rostermon.PublishEvery)
	publish()
	tick := time.NewTicker(rostermon.PublishEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			publish()
		}
	}
}
