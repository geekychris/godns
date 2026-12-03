package server

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
	"github.com/sirupsen/logrus"

	"github.com/geekychris/godns/internal/config"
	"github.com/geekychris/godns/internal/metrics"
	"github.com/geekychris/godns/internal/rest"
	"github.com/geekychris/godns/pkg/api"
	"github.com/geekychris/godns/plugins/dnssec"
)

// DNSServer represents the DNS server
type DNSServer struct {
	config       *config.Config
	server       *dns.Server
	cache        map[string]*cacheEntry
	cacheMutex   sync.RWMutex
	resolvers    []api.Resolver
	resolverLock sync.RWMutex
	providers    []api.RecordProvider
	logger       *logrus.Logger
	metrics      *metrics.Metrics
	restServer   rest.Server
	signer       *dnssec.Signer
	validator    *dnssec.Validator
}

// cacheEntry represents a cached DNS response
type cacheEntry struct {
	ips       []net.IP
	expiresAt time.Time
}

// NewDNSServer creates a new DNS server instance
func NewDNSServer(cfg *config.Config, logger *logrus.Logger) *DNSServer {
	return &DNSServer{
		config:    cfg,
		cache:     make(map[string]*cacheEntry),
		resolvers: make([]api.Resolver, 0),
		logger:    logger,
		metrics:   metrics.New(),
	}
}

// Metrics returns the Prometheus metrics collectors for this server.
func (s *DNSServer) Metrics() *metrics.Metrics {
	return s.metrics
}

// RegisterResolver registers a plugin resolver with the server
func (s *DNSServer) RegisterResolver(resolver api.Resolver) {
	s.resolverLock.Lock()
	defer s.resolverLock.Unlock()

	// Check if the resolver is already registered
	for _, r := range s.resolvers {
		if r.Name() == resolver.Name() {
			s.logger.Warnf("Resolver with name %s already registered", resolver.Name())
			return
		}
	}

	s.resolvers = append(s.resolvers, resolver)
	s.logger.Infof("Registered resolver: %s", resolver.Name())
}

// RegisterRecordProvider registers a zone-authoritative record provider.
// Queries for names the provider Handles are answered by it for every
// record type, bypassing the cache and the upstream forwarder.
func (s *DNSServer) RegisterRecordProvider(p api.RecordProvider) {
	s.resolverLock.Lock()
	defer s.resolverLock.Unlock()

	for _, existing := range s.providers {
		if existing.Name() == p.Name() {
			s.logger.Warnf("Record provider with name %s already registered", p.Name())
			return
		}
	}
	s.providers = append(s.providers, p)
	s.logger.Infof("Registered record provider: %s", p.Name())
}

// providerFor returns the provider responsible for qname, if any.
func (s *DNSServer) providerFor(qname string) api.RecordProvider {
	s.resolverLock.RLock()
	defer s.resolverLock.RUnlock()

	name := strings.ToLower(strings.TrimSuffix(qname, "."))
	for _, p := range s.providers {
		if p.Handles(name) {
			return p
		}
	}
	return nil
}

// answerFromProvider fills m from a provider's answer to q. Provider zones
// are never cached or forwarded, so health changes and staleness limits take
// effect immediately.
func (s *DNSServer) answerFromProvider(m *dns.Msg, r *dns.Msg, q dns.Question, p api.RecordProvider) {
	start := time.Now()
	name := strings.ToLower(strings.TrimSuffix(q.Name, "."))
	res, err := p.Lookup(name, q.Qtype)
	if err != nil {
		s.logger.Warnf("Record provider %s failed for %s: %v", p.Name(), name, err)
		s.metrics.IncPluginFailure(p.Name())
		m.SetRcode(r, dns.RcodeServerFailure)
		s.metrics.ObserveQueryLatency(metrics.StrategyFailed, time.Since(start))
		return
	}

	if res.Rcode == api.RcodeNameErr {
		m.SetRcode(r, dns.RcodeNameError)
		s.metrics.ObserveQueryLatency(metrics.StrategyPlugin, time.Since(start))
		return
	}

	// Group answers into RRsets (same owner and type) so each is signed once.
	var order []string
	sets := map[string][]dns.RR{}
	for _, rec := range res.Answers {
		rr := recordToRR(rec, res.TTL)
		if rr == nil {
			continue
		}
		k := fmt.Sprintf("%s/%d", rr.Header().Name, rr.Header().Rrtype)
		if _, ok := sets[k]; !ok {
			order = append(order, k)
		}
		sets[k] = append(sets[k], rr)
	}
	for _, k := range order {
		m.Answer = append(m.Answer, s.signRRset(sets[k])...)
	}
	for _, rec := range res.Extra {
		if rr := recordToRR(rec, res.TTL); rr != nil {
			m.Extra = append(m.Extra, rr)
		}
	}
	s.metrics.ObserveQueryLatency(metrics.StrategyPlugin, time.Since(start))
}

// recordToRR converts a provider record to a DNS RR (nil if unsupported).
func recordToRR(rec api.Record, ttl uint32) dns.RR {
	hdr := dns.RR_Header{Name: dns.Fqdn(rec.Name), Rrtype: rec.Type, Class: dns.ClassINET, Ttl: ttl}
	switch rec.Type {
	case dns.TypeA:
		if ip := rec.IP.To4(); ip != nil {
			return &dns.A{Hdr: hdr, A: ip}
		}
	case dns.TypeAAAA:
		if len(rec.IP) == net.IPv6len && rec.IP.To4() == nil {
			return &dns.AAAA{Hdr: hdr, AAAA: rec.IP}
		}
	case dns.TypeSRV:
		return &dns.SRV{Hdr: hdr, Priority: rec.Priority, Weight: rec.Weight, Port: rec.Port, Target: dns.Fqdn(rec.Target)}
	case dns.TypeTXT:
		return &dns.TXT{Hdr: hdr, Txt: rec.Text}
	}
	return nil
}

// ResolverCount returns the number of resolvers currently registered
func (s *DNSServer) ResolverCount() int {
	s.resolverLock.RLock()
	defer s.resolverLock.RUnlock()

	return len(s.resolvers)
}

// SetRESTServer sets the REST API server
func (s *DNSServer) SetRESTServer(server rest.Server) {
	s.restServer = server
	s.logger.Debug("REST server connected to DNS server")
}

// SetSigner enables DNSSEC signing of authoritative answers using signer.
// Passing nil disables signing (the default).
func (s *DNSServer) SetSigner(signer *dnssec.Signer) {
	s.signer = signer
	if signer != nil {
		s.logger.Infof("DNSSEC signing enabled for zone %s", signer.Zone())
	}
}

// SetValidator enables DNSSEC validation of upstream responses using
// validator. Passing nil disables validation (the default).
func (s *DNSServer) SetValidator(validator *dnssec.Validator) {
	s.validator = validator
	if validator != nil {
		s.logger.Info("DNSSEC validation of upstream responses enabled")
	}
}

// signRRset appends an RRSIG to rrset if s.signer is configured and the
// RRset's owner name falls within the signer's zone. Signing failures are
// logged but do not affect the (unsigned) RRset returned to the caller.
func (s *DNSServer) signRRset(rrset []dns.RR) []dns.RR {
	if s.signer == nil || len(rrset) == 0 || !s.signer.MatchesZone(rrset[0].Header().Name) {
		return rrset
	}

	sig, err := s.signer.SignRRset(rrset)
	if err != nil {
		s.logger.Warnf("Failed to sign RRset for %s: %v", rrset[0].Header().Name, err)
		return rrset
	}

	return append(rrset, sig)
}

// Start starts the DNS server
func (s *DNSServer) Start() error {
	// Set up the DNS server
	addr := fmt.Sprintf("%s:%d", s.config.Server.Address, s.config.Server.Port)
	s.server = &dns.Server{
		Addr:    addr,
		Net:     "udp",
		Handler: dns.HandlerFunc(s.handleDNSRequest),
	}

	s.logger.Infof("Starting DNS server on %s (UDP)", addr)

	// Start periodic cache cleanup
	go s.periodicCacheCleanup()

	// Start the DNS server (this will block until the server is stopped)
	return s.server.ListenAndServe()
}

// Stop stops the DNS server
func (s *DNSServer) Stop() error {
	var dnsErr, restErr error

	// Stop DNS server
	if s.server != nil {
		s.logger.Info("Stopping DNS server")
		dnsErr = s.server.Shutdown()
	}

	// Stop REST API server if set
	if s.restServer != nil {
		s.logger.Info("Stopping REST API server")
		restErr = s.restServer.Stop()
	}

	// Return the first error encountered
	if dnsErr != nil {
		return dnsErr
	}
	return restErr
}

// handleDNSRequest handles incoming DNS requests
func (s *DNSServer) handleDNSRequest(w dns.ResponseWriter, r *dns.Msg) {
	m := new(dns.Msg)
	m.SetReply(r)
	m.Authoritative = true

questionLoop:
	for _, q := range r.Question {
		s.logger.Debugf("Received query for %s (type: %d)", q.Name, q.Qtype)

		provider := s.providerFor(q.Name)

		switch {
		case q.Qtype == dns.TypeDNSKEY && s.signer != nil && s.signer.MatchesZone(q.Name):
			dnskey := s.signer.DNSKEY()
			rrset := s.signRRset([]dns.RR{dnskey})
			m.Answer = append(m.Answer, rrset...)

		case provider != nil:
			s.answerFromProvider(m, r, q, provider)

		case q.Qtype == dns.TypeA:
			start := time.Now()
			hostname := q.Name
			// Remove trailing dot from hostname if present
			if len(hostname) > 0 && hostname[len(hostname)-1] == '.' {
				hostname = hostname[:len(hostname)-1]
			}

			hostname = strings.ToLower(hostname)

			// Try to resolve using cache first
			if ips := s.resolveFromCache(hostname); ips != nil {
				s.logger.Debugf("Cache hit for %s", hostname)
				var rrset []dns.RR
				for _, ip := range ips {
					rrset = append(rrset, &dns.A{
						Hdr: dns.RR_Header{
							Name:   q.Name,
							Rrtype: dns.TypeA,
							Class:  dns.ClassINET,
							Ttl:    uint32(s.config.Server.CacheTTL.Seconds()),
						},
						A: ip,
					})
				}
				m.Answer = append(m.Answer, s.signRRset(rrset)...)

				s.metrics.IncCacheHit()
				s.metrics.ObserveQueryLatency(metrics.StrategyCache, time.Since(start))

				continue
			}

			s.metrics.IncCacheMiss()

			// Try to resolve using plugins
			resolved := false
			validationFailed := false
			ips, err := s.resolveWithPlugins(hostname)
			if err == nil && len(ips) > 0 {
				s.logger.Debugf("Resolved %s using plugins: %v", hostname, ips)

				// Cache the result
				s.cacheResult(hostname, ips)

				var rrset []dns.RR
				for _, ip := range ips {
					rrset = append(rrset, &dns.A{
						Hdr: dns.RR_Header{
							Name:   q.Name,
							Rrtype: dns.TypeA,
							Class:  dns.ClassINET,
							Ttl:    uint32(s.config.Server.CacheTTL.Seconds()),
						},
						A: ip,
					})
				}
				m.Answer = append(m.Answer, s.signRRset(rrset)...)

				s.metrics.ObserveQueryLatency(metrics.StrategyPlugin, time.Since(start))

				resolved = true
			}

			// Fall back to upstream DNS server if plugins couldn't resolve.
			// Forwarded answers are never signed: godns has no authority
			// over data it fetched from elsewhere.
			if !resolved {
				ips, err := s.forwardQuery(hostname)
				if err == nil && len(ips) > 0 {
					s.logger.Debugf("Resolved %s using upstream: %v", hostname, ips)

					// Cache the result
					s.cacheResult(hostname, ips)

					for _, ip := range ips {
						rr := &dns.A{
							Hdr: dns.RR_Header{
								Name:   q.Name,
								Rrtype: dns.TypeA,
								Class:  dns.ClassINET,
								Ttl:    uint32(s.config.Server.CacheTTL.Seconds()),
							},
							A: ip,
						}
						m.Answer = append(m.Answer, rr)
					}

					s.metrics.ObserveQueryLatency(metrics.StrategyUpstream, time.Since(start))

					resolved = true
				} else if errors.Is(err, dnssec.ErrValidationFailed) {
					validationFailed = true
				}
			}

			switch {
			case validationFailed:
				s.logger.Warnf("DNSSEC validation failed for upstream response for %s", hostname)
				m.SetRcode(r, dns.RcodeServerFailure)

				s.metrics.ObserveQueryLatency(metrics.StrategyFailed, time.Since(start))
			case !resolved:
				s.logger.Warnf("Failed to resolve %s", hostname)

				// Set NXDOMAIN (Name Error) response code for unresolvable hostnames
				m.SetRcode(r, dns.RcodeNameError)

				s.metrics.ObserveQueryLatency(metrics.StrategyFailed, time.Since(start))
			}

		default:
			// For all other record types, forward directly to upstream
			response, err := s.forwardQueryRaw(r)
			if err == nil {
				// Replace our empty reply with the forwarded response
				*m = *response
				break questionLoop // We've replaced the entire message, so we're done
			} else {
				s.logger.Warnf("Failed to forward query: %v", err)

				// For non-A records, the response should be NOERROR even if we don't have records
				// This indicates the domain exists but we don't have that record type
				m.SetRcode(r, dns.RcodeSuccess)
			}
		}
	}

	if err := w.WriteMsg(m); err != nil {
		s.logger.Errorf("Error writing DNS response: %v", err)
	}
}

// resolveFromCache tries to resolve a hostname from the cache
func (s *DNSServer) resolveFromCache(hostname string) []net.IP {
	s.cacheMutex.RLock()
	defer s.cacheMutex.RUnlock()

	entry, found := s.cache[hostname]
	if !found {
		return nil
	}

	// Check if cache entry has expired
	if time.Now().After(entry.expiresAt) {
		s.logger.Debugf("Cache entry for %s has expired", hostname)
		return nil
	}

	return entry.ips
}

// cacheResult caches a DNS resolution result
func (s *DNSServer) cacheResult(hostname string, ips []net.IP) {
	s.cacheMutex.Lock()
	defer s.cacheMutex.Unlock()

	ttl := s.config.Server.CacheTTL
	s.cache[hostname] = &cacheEntry{
		ips:       ips,
		expiresAt: time.Now().Add(ttl),
	}
	s.logger.Debugf("Cached %s with TTL %v", hostname, ttl)
}

// resolveWithPlugins tries to resolve a hostname using registered plugins
func (s *DNSServer) resolveWithPlugins(hostname string) ([]net.IP, error) {
	s.resolverLock.RLock()
	defer s.resolverLock.RUnlock()

	for _, resolver := range s.resolvers {
		if resolver.CanResolve(hostname) {
			s.logger.Debugf("Resolver %s can resolve %s", resolver.Name(), hostname)
			ips, err := resolver.Resolve(hostname)
			if err != nil {
				s.metrics.IncPluginFailure(resolver.Name())
			}
			return ips, err
		}
	}

	return nil, fmt.Errorf("no plugin can resolve %s", hostname)
}

// forwardQuery forwards a query to upstream DNS servers
func (s *DNSServer) forwardQuery(hostname string) ([]net.IP, error) {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(hostname), dns.TypeA)
	m.RecursionDesired = true
	if s.validator != nil {
		// Request DNSSEC records via the EDNS0 DO bit so the upstream
		// response includes the RRSIGs we need to validate.
		m.SetEdns0(4096, true)
	}

	var ips []net.IP
	var lastErr error

	for _, server := range s.config.Upstream.Servers {
		c := &dns.Client{
			Timeout: s.config.Upstream.Timeout,
		}
		r, _, err := c.Exchange(m, server)
		if err != nil {
			s.logger.Warnf("Error querying upstream DNS %s: %v", server, err)
			lastErr = err
			continue
		}

		if r.Rcode != dns.RcodeSuccess {
			s.logger.Warnf("Upstream DNS %s returned non-success code: %d", server, r.Rcode)
			continue
		}

		if s.validator != nil {
			if err := s.validator.ValidateMsg(r); err != nil {
				s.logger.Warnf("DNSSEC validation failed for upstream response from %s for %s: %v", server, hostname, err)
				return nil, err
			}
		}

		for _, answer := range r.Answer {
			if a, ok := answer.(*dns.A); ok {
				ips = append(ips, a.A)
			}
		}

		if len(ips) > 0 {
			return ips, nil
		}
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("no A records found for %s", hostname)
}

// forwardQueryRaw forwards a raw DNS query to upstream DNS servers
func (s *DNSServer) forwardQueryRaw(r *dns.Msg) (*dns.Msg, error) {
	var lastErr error

	for _, server := range s.config.Upstream.Servers {
		c := &dns.Client{
			Timeout: s.config.Upstream.Timeout,
		}
		resp, _, err := c.Exchange(r, server)
		if err != nil {
			s.logger.Warnf("Error forwarding query to upstream DNS %s: %v", server, err)
			lastErr = err
			continue
		}

		if resp.Rcode != dns.RcodeSuccess {
			s.logger.Warnf("Upstream DNS %s returned non-success code: %d", server, resp.Rcode)
			continue
		}

		return resp, nil
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("no response from any upstream DNS server")
}

// periodicCacheCleanup periodically removes expired entries from the cache
func (s *DNSServer) periodicCacheCleanup() {
	// Use half the cache TTL as the cleanup interval, but at least every 60 seconds
	interval := s.config.Server.CacheTTL / 2
	if interval < 60*time.Second {
		interval = 60 * time.Second
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	s.logger.Infof("Starting cache cleanup routine with interval %v", interval)

	for {
		select {
		case <-ticker.C:
			s.cleanupExpiredCache()
		}
	}
}

// cleanupExpiredCache removes expired entries from the cache
func (s *DNSServer) cleanupExpiredCache() {
	now := time.Now()
	expiredCount := 0

	s.cacheMutex.Lock()
	defer s.cacheMutex.Unlock()

	for hostname, entry := range s.cache {
		if now.After(entry.expiresAt) {
			delete(s.cache, hostname)
			expiredCount++
		}
	}

	if expiredCount > 0 {
		s.logger.Debugf("Cleaned up %d expired cache entries", expiredCount)
	}
}

// Addr returns the server's address in the format "ip:port"
func (s *DNSServer) Addr() string {
	if s.server == nil {
		return fmt.Sprintf("%s:%d", s.config.Server.Address, s.config.Server.Port)
	}
	// Return the actual server address if it's running
	if s.server.PacketConn != nil {
		return s.server.PacketConn.LocalAddr().String()
	}
	return s.server.Addr
}
