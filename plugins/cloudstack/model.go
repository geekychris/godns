// Package cloudstack serves cloud-stack's service registry as DNS records
// (A/AAAA, SRV, TXT) under svc.<zone>.
package cloudstack

import "encoding/json"

// Instance is one running instance of a service.
type Instance struct {
	ID      string `json:"id"`
	Address string `json:"address"`
	Port    int    `json:"port"`
	Proto   string `json:"proto"` // "tcp" (default) or "udp"
	Weight  int    `json:"weight"`
	Healthy bool   `json:"healthy"`
}

// Service is a registered service and its instances.
type Service struct {
	Name      string     `json:"name"`
	Kind      string     `json:"kind"`
	URL       string     `json:"url"`
	Instances []Instance `json:"instances"`
}

// Event types on the registry change feed.
const (
	EventSnapshot = "snapshot" // full state: Services replaces everything
	EventUpsert   = "upsert"   // Service added or replaced
	EventDelete   = "delete"   // Service (by name) removed
	EventResync   = "resync"   // server asks the client to refetch a snapshot
	EventPing     = "ping"     // heartbeat; refreshes liveness only
)

// Event is one message of the feed (NDJSON, one per line).
//
// ASSUMED SCHEMA: the cloud-stack side is not specified in this repository;
// see README.md. All wire decoding lives in decodeEvent so a different
// schema only touches that function.
type Event struct {
	Revision int64     `json:"revision"`
	Type     string    `json:"type"`
	Service  *Service  `json:"service,omitempty"`
	Services []Service `json:"services,omitempty"`
}

// decodeEvent decodes one feed line.
func decodeEvent(line []byte) (Event, error) {
	var ev Event
	if err := json.Unmarshal(line, &ev); err != nil {
		return Event{}, err
	}
	return ev, nil
}
