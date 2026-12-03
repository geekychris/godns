package server

import (
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/geekychris/godns/pkg/api"
	"github.com/geekychris/godns/plugins/dnssec"
)

// fakeProvider is a mutable api.RecordProvider for zone svc.test.
type fakeProvider struct {
	mu    sync.Mutex
	err   error
	calls int
	ips   []net.IP
}

func (f *fakeProvider) Name() string { return "fake" }
func (f *fakeProvider) Handles(q string) bool {
	return strings.HasSuffix(q, ".svc.test")
}

func (f *fakeProvider) Lookup(q string, qt uint16) (api.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return api.Result{}, f.err
	}
	if q == "missing.svc.test" {
		return api.Result{Rcode: api.RcodeNameErr, TTL: 5}, nil
	}
	res := api.Result{TTL: 5}
	switch qt {
	case dns.TypeA:
		for _, ip := range f.ips {
			res.Answers = append(res.Answers, api.Record{Name: q, Type: dns.TypeA, IP: ip})
		}
	case dns.TypeAAAA:
		res.Answers = []api.Record{{Name: q, Type: dns.TypeAAAA, IP: net.ParseIP("fd00::1")}}
	case dns.TypeSRV:
		res.Answers = []api.Record{{Name: q, Type: dns.TypeSRV, Target: "i1.web.svc.test", Port: 8080, Weight: 2}}
		res.Extra = []api.Record{{Name: "i1.web.svc.test", Type: dns.TypeA, IP: net.ParseIP("10.0.0.1")}}
	case dns.TypeTXT:
		res.Answers = []api.Record{{Name: q, Type: dns.TypeTXT, Text: []string{"url=http://x", "kind=http"}}}
	}
	return res, nil
}

func queryProvider(t *testing.T, srv *DNSServer, name string, qt uint16) *dns.Msg {
	t.Helper()
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(name), qt)
	w := &MockResponseWriter{}
	srv.handleDNSRequest(w, m)
	require.NotNil(t, w.writtenMsg)
	return w.writtenMsg
}

func newProviderServer(t *testing.T) (*DNSServer, *fakeProvider) {
	t.Helper()
	cfg := createTestConfig()
	cfg.Server.CacheTTL = time.Hour
	// Any upstream use would hang or fail: point it at a closed port.
	cfg.Upstream.Servers = []string{"127.0.0.1:1"}
	cfg.Upstream.Timeout = 100 * time.Millisecond
	srv := NewDNSServer(cfg, createTestLogger())
	p := &fakeProvider{ips: []net.IP{net.ParseIP("10.0.0.1"), net.ParseIP("10.0.0.2")}}
	srv.RegisterRecordProvider(p)
	srv.RegisterRecordProvider(p) // duplicate ignored
	require.Len(t, srv.providers, 1)
	return srv, p
}

func TestRecordProviderDispatch(t *testing.T) {
	srv, p := newProviderServer(t)

	resp := queryProvider(t, srv, "web.svc.test", dns.TypeA)
	assert.Equal(t, dns.RcodeSuccess, resp.Rcode)
	require.Len(t, resp.Answer, 2)
	assert.EqualValues(t, 5, resp.Answer[0].Header().Ttl)
	assert.Equal(t, "10.0.0.1", resp.Answer[0].(*dns.A).A.String())

	resp = queryProvider(t, srv, "web.svc.test", dns.TypeAAAA)
	require.Len(t, resp.Answer, 1)
	assert.Equal(t, "fd00::1", resp.Answer[0].(*dns.AAAA).AAAA.String())

	resp = queryProvider(t, srv, "_http._tcp.web.svc.test", dns.TypeSRV)
	require.Len(t, resp.Answer, 1)
	srv1 := resp.Answer[0].(*dns.SRV)
	assert.EqualValues(t, 8080, srv1.Port)
	assert.Equal(t, "i1.web.svc.test.", srv1.Target)
	require.Len(t, resp.Extra, 1)

	resp = queryProvider(t, srv, "web.svc.test", dns.TypeTXT)
	require.Len(t, resp.Answer, 1)
	assert.Equal(t, []string{"url=http://x", "kind=http"}, resp.Answer[0].(*dns.TXT).Txt)

	// Cache bypass: a change in provider data is visible immediately even
	// though CacheTTL is an hour.
	p.mu.Lock()
	p.ips = p.ips[:1]
	p.mu.Unlock()
	resp = queryProvider(t, srv, "web.svc.test", dns.TypeA)
	assert.Len(t, resp.Answer, 1)
	p.mu.Lock()
	p.ips = nil
	p.mu.Unlock()
	resp = queryProvider(t, srv, "web.svc.test", dns.TypeA)
	assert.Equal(t, dns.RcodeSuccess, resp.Rcode, "no healthy instance is NODATA")
	assert.Empty(t, resp.Answer)

	// NXDOMAIN.
	resp = queryProvider(t, srv, "missing.svc.test", dns.TypeA)
	assert.Equal(t, dns.RcodeNameError, resp.Rcode)

	// Other types in the zone are answered by the provider (empty), not forwarded.
	resp = queryProvider(t, srv, "web.svc.test", dns.TypeMX)
	assert.Equal(t, dns.RcodeSuccess, resp.Rcode)
	assert.Empty(t, resp.Answer)

	// Provider error -> SERVFAIL.
	p.mu.Lock()
	p.err = errors.New("stale")
	p.mu.Unlock()
	for _, qt := range []uint16{dns.TypeA, dns.TypeSRV, dns.TypeTXT} {
		resp = queryProvider(t, srv, "web.svc.test", qt)
		assert.Equal(t, dns.RcodeServerFailure, resp.Rcode)
		assert.Empty(t, resp.Answer)
	}

	// Names outside the zone take the normal path: plugin resolver + cache.
	r := new(MockResolver)
	r.On("Name").Return("mock")
	r.On("CanResolve", "other.example.com").Return(true)
	r.On("Resolve", "other.example.com").Return([]net.IP{net.ParseIP("192.0.2.1")}, nil)
	srv.RegisterResolver(r)
	callsBefore := p.calls
	resp = queryProvider(t, srv, "other.example.com", dns.TypeA)
	require.Len(t, resp.Answer, 1)
	assert.Equal(t, "192.0.2.1", resp.Answer[0].(*dns.A).A.String())
	assert.Equal(t, callsBefore, p.calls, "provider not consulted outside its zone")
}

func TestRecordProviderSigned(t *testing.T) {
	key, priv, err := dnssec.GenerateKey("svc.test", dns.ECDSAP256SHA256, 256)
	require.NoError(t, err)
	signer, err := dnssec.NewSigner("svc.test", key, priv, time.Hour)
	require.NoError(t, err)

	srv, _ := newProviderServer(t)
	srv.SetSigner(signer)

	resp := queryProvider(t, srv, "web.svc.test", dns.TypeA)
	var as []dns.RR
	var sig *dns.RRSIG
	for _, rr := range resp.Answer {
		switch v := rr.(type) {
		case *dns.A:
			as = append(as, v)
		case *dns.RRSIG:
			sig = v
		}
	}
	require.Len(t, as, 2)
	require.NotNil(t, sig, "provider answers are signed when a signer matches the zone")
	assert.NoError(t, sig.Verify(signer.DNSKEY(), as))
}
