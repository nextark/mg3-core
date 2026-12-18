// Package sentinelmon reads Guard's evidence store for the wall: the
// sentinel's tripwire incidents, over mg3-system's loopback door
// (GET /v1/sentinel/incidents?state=open, shared/spec/system-sentinel.json
// IncidentsResponse). It is a wire read only: no import of system/sentinel,
// never a POST, the answer decoded strictly against the frozen shape.
package sentinelmon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

// DefaultDoor is mg3-system's loopback door (installer/site.env
// MG3_SENTINEL_URL names it; the env wins).
const DefaultDoor = "http://127.0.0.1:9102"

// maxBody bounds one answer; the sentinel's incident list is small, so a larger
// one is a named failure, never a silent cut.
const maxBody = 1 << 20

// Incident is one tripwire incident as the sentinel serves it.
type Incident struct {
	ID       string `json:"id"`
	Class    string `json:"class"`
	Host     string `json:"host"`
	Subject  string `json:"subject"`
	Detail   string `json:"detail"`
	Severity string `json:"severity"`
	Evidence string `json:"evidence"`
	OpenedAt int64  `json:"opened_at"`
	ToldAt   int64  `json:"told_at"`
	ClosedAt int64  `json:"closed_at"`
	ClosedBy string `json:"closed_by"`
}

// Snapshot is one read.
type Snapshot struct {
	At        time.Time
	Incidents []Incident // newest first, as served
}

// Collector reads the door. Zero value is not usable; call New.
type Collector struct {
	Door    string
	Client  *http.Client
	Timeout time.Duration
	Now     func() time.Time
}

// New returns the live collector on the declared door.
func New() *Collector {
	door := strings.TrimSpace(os.Getenv("MG3_SENTINEL_URL"))
	if door == "" {
		door = DefaultDoor
	}
	// The loopback read budget of the wall's other door probes (fieldmon).
	return &Collector{Door: strings.TrimRight(door, "/"), Client: &http.Client{}, Timeout: 2 * time.Second, Now: time.Now}
}

var incidentID = regexp.MustCompile(`^[0-9a-f]{16}$`)

// Fetch reads the incidents that are open: the sentinel closes an incident
// when its condition clears or the operator acknowledges it (system/sentinel
// PLAN D20), so what the wall shows needs no age rule. A door that is down, refuses
// or answers off-contract is an error naming it: the wall then says the
// source is not checked, never that nothing is wrong.
func (c *Collector) Fetch(ctx context.Context) (*Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Door+"/v1/sentinel/incidents?state=open", nil)
	if err != nil {
		return nil, fmt.Errorf("sentinelmon: %w", err)
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sentinelmon: sentinel unreachable: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("sentinelmon: read: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sentinelmon: sentinel answered %d: %s", resp.StatusCode, strings.TrimSpace(string(body[:min(len(body), 200)])))
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("sentinelmon: answer exceeds %d bytes", maxBody)
	}
	incidents, err := Parse(body)
	if err != nil {
		return nil, err
	}
	for _, inc := range incidents {
		if inc.ClosedAt != 0 {
			return nil, fmt.Errorf("sentinelmon: asked for open incidents, got %s closed (%s)", inc.ID, inc.ClosedBy)
		}
	}
	return &Snapshot{At: c.Now(), Incidents: incidents}, nil
}

// Parse decodes an IncidentsResponse strictly: an unknown key, a missing
// count, a count that disagrees with the list or a malformed incident is
// refused by name. The valid-empty list is a quiet estate.
func Parse(body []byte) ([]Incident, error) {
	var doc struct {
		Incidents *[]Incident `json:"incidents"`
		Count     *int        `json:"count"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("sentinelmon: answer does not parse: %w", err)
	}
	if doc.Incidents == nil || doc.Count == nil {
		return nil, fmt.Errorf("sentinelmon: answer lacks incidents or count")
	}
	if *doc.Count != len(*doc.Incidents) {
		return nil, fmt.Errorf("sentinelmon: count %d, %d incidents", *doc.Count, len(*doc.Incidents))
	}
	for i, inc := range *doc.Incidents {
		if !incidentID.MatchString(inc.ID) || inc.Class == "" || inc.Subject == "" || inc.OpenedAt <= 0 {
			return nil, fmt.Errorf("sentinelmon: incident %d is malformed: %+v", i, inc)
		}
	}
	return *doc.Incidents, nil
}
