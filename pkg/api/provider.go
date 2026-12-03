package api

import "net"

// RecordProvider is an optional interface for plugins that are authoritative
// for a whole DNS zone and answer typed queries (A, AAAA, SRV, TXT) rather
// than only hostname -> IP lookups. Resolver is unchanged.
type RecordProvider interface {
	// Name returns the provider's name.
	Name() string

	// Handles reports whether qname (lowercase, no trailing dot) is inside
	// this provider's zone. Names it handles are never forwarded upstream.
	Handles(qname string) bool

	// Lookup answers one question. A nil error means Result.Rcode is
	// authoritative (NOERROR or NXDOMAIN); a non-nil error means the
	// provider cannot answer reliably and the server replies SERVFAIL.
	Lookup(qname string, qtype uint16) (Result, error)
}

// DNS response codes used by Result.Rcode (values match RFC 1035).
const (
	RcodeSuccess = 0
	RcodeNameErr = 3
)

// Result is a RecordProvider's answer to one question.
type Result struct {
	Rcode   int
	Answers []Record
	// Extra holds additional-section records (e.g. addresses for SRV targets).
	Extra []Record
	// TTL is the TTL in seconds for every returned record.
	TTL uint32
}

// Record is a provider answer record. Which fields apply depends on Type
// (the numeric DNS RR type): IP for A/AAAA; Priority, Weight, Port and
// Target for SRV; Text for TXT. Name is the owner name (no trailing dot).
type Record struct {
	Name     string
	Type     uint16
	IP       net.IP
	Target   string
	Port     uint16
	Priority uint16
	Weight   uint16
	Text     []string
}
