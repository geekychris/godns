package cloudstack

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const zone = "lab.hitorro.com"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeFeed is a scriptable Feed. Each Watch call opens a stream whose events
// are served from the feed's current registry (like a real server would):
// since==0 yields a snapshot first.
type fakeFeed struct {
	mu       sync.Mutex
	down     bool
	rev      int64
	services map[string]Service
	streams  []chan Event
	sinces   []int64
	opened   chan struct{}
}

func newFakeFeed() *fakeFeed {
	return &fakeFeed{services: map[string]Service{}, opened: make(chan struct{}, 100)}
}

func (f *fakeFeed) Watch(ctx context.Context, since int64) (<-chan Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return nil, errors.New("feed down")
	}
	f.sinces = append(f.sinces, since)
	ch := make(chan Event, 256)
	if since != f.rev { // 0, or the feed cannot replay what was missed
		var all []Service
		for _, s := range f.services {
			all = append(all, s)
		}
		ch <- Event{Type: EventSnapshot, Revision: f.rev, Services: all}
	}
	f.streams = append(f.streams, ch)
	f.opened <- struct{}{}
	return ch, nil
}

func (f *fakeFeed) emit(typ string, svc Service) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rev++
	if typ == EventDelete {
		delete(f.services, svc.Name)
	} else {
		f.services[svc.Name] = svc
	}
	if n := len(f.streams); n > 0 {
		f.streams[n-1] <- Event{Type: typ, Revision: f.rev, Service: &svc}
	}
}

// mutateOffline changes the registry without delivering events.
func (f *fakeFeed) mutateOffline(typ string, svc Service) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rev++
	if typ == EventDelete {
		delete(f.services, svc.Name)
	} else {
		f.services[svc.Name] = svc
	}
}

func (f *fakeFeed) disconnect() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = true
	for _, s := range f.streams {
		close(s)
	}
	f.streams = nil
}

func (f *fakeFeed) reconnectable() { f.mu.Lock(); f.down = false; f.mu.Unlock() }

func svc(name string, ins ...Instance) Service {
	return Service{Name: name, Kind: "http", URL: "http://" + name + ".lan:8080", Instances: ins}
}

func inst(id, addr string, port, weight int, healthy bool) Instance {
	return Instance{ID: id, Address: addr, Port: port, Proto: "http", Weight: weight, Healthy: healthy}
}

func newPlugin(t *testing.T, feed Feed, mutate func(*Config)) (*Plugin, *clock) {
	t.Helper()
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	cfg := Config{
		Zone: zone, MaxStaleness: time.Minute, TTL: 5 * time.Second,
		Now: clk.Now, MinBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond,
		Logger: logrus.New(),
	}
	cfg.Logger.SetLevel(logrus.PanicLevel)
	if mutate != nil {
		mutate(&cfg)
	}
	p, err := New(cfg, feed)
	require.NoError(t, err)
	return p, clk
}

// seeded returns a plugin whose state is loaded directly (no goroutines).
func seeded(t *testing.T, services ...Service) *Plugin {
	t.Helper()
	p, _ := newPlugin(t, newFakeFeed(), nil)
	p.st.replace(services, 1, p.cfg.Now())
	p.st.setConnected(true, p.cfg.Now())
	return p
}

func addrs(recs []string) []string { return recs }

func ips(t *testing.T, p *Plugin, name string, qt uint16) []string {
	t.Helper()
	res, err := p.Lookup(name, qt)
	require.NoError(t, err)
	var out []string
	for _, r := range res.Answers {
		out = append(out, r.IP.String())
	}
	return out
}

func eventually(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	require.Eventually(t, cond, 3*time.Second, 2*time.Millisecond, msg)
}

func TestApplyEvents(t *testing.T) {
	st := newState()
	now := time.Unix(1, 0)
	a := svc("a", inst("1", "10.0.0.1", 80, 1, true))
	b := svc("b", inst("1", "10.0.0.2", 80, 1, true))

	require.NoError(t, st.apply(Event{Type: EventSnapshot, Revision: 5, Services: []Service{a}}, now))
	assert.EqualValues(t, 5, st.rev())
	assert.Contains(t, st.services, "a")

	require.NoError(t, st.apply(Event{Type: EventUpsert, Revision: 6, Service: &b}, now))
	assert.Contains(t, st.services, "b")
	assert.EqualValues(t, 6, st.rev())

	require.NoError(t, st.apply(Event{Type: EventDelete, Revision: 7, Service: &a}, now))
	assert.NotContains(t, st.services, "a")

	// Replayed (old) event is ignored.
	require.NoError(t, st.apply(Event{Type: EventDelete, Revision: 7, Service: &b}, now))
	assert.Contains(t, st.services, "b")

	// Gap triggers resync.
	assert.ErrorIs(t, st.apply(Event{Type: EventUpsert, Revision: 9, Service: &a}, now), errGap)
	assert.EqualValues(t, 7, st.rev())

	// Explicit resync request; unknown types ignored; ping is a no-op.
	assert.ErrorIs(t, st.apply(Event{Type: EventResync, Revision: 8}, now), errResync)
	assert.NoError(t, st.apply(Event{Type: "future-thing", Revision: 8}, now))
	assert.NoError(t, st.apply(Event{Type: EventPing}, now))

	// A snapshot replaces everything, dropping deleted services.
	require.NoError(t, st.apply(Event{Type: EventSnapshot, Revision: 20, Services: []Service{a}}, now))
	assert.NotContains(t, st.services, "b")
	assert.EqualValues(t, 20, st.rev())

	// Upserts before any snapshot are a gap.
	assert.ErrorIs(t, newState().apply(Event{Type: EventUpsert, Revision: 1, Service: &a}, now), errGap)
}

func TestLookupA_AAAA(t *testing.T) {
	p := seeded(t,
		svc("web",
			inst("w1", "10.0.0.1", 80, 1, true),
			inst("w2", "10.0.0.2", 80, 1, false),
			inst("w3", "fd00::3", 80, 1, true)),
		svc("down", inst("d1", "10.0.0.9", 80, 1, false)),
	)
	assert.Equal(t, []string{"10.0.0.1"}, ips(t, p, "web.svc."+zone+".", dns.TypeA))
	assert.Equal(t, []string{"fd00::3"}, ips(t, p, "web.svc."+zone, dns.TypeAAAA))

	res, err := p.Lookup("nope.svc."+zone, dns.TypeA)
	require.NoError(t, err)
	assert.Equal(t, 3, res.Rcode)

	res, err = p.Lookup("down.svc."+zone, dns.TypeA)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Rcode, "known service with no healthy instance is NODATA")
	assert.Empty(t, res.Answers)
	assert.EqualValues(t, 5, res.TTL)

	// Unparsable address is never served.
	p2 := seeded(t, svc("bad", inst("b", "not-an-ip", 1, 1, true)))
	assert.Empty(t, ips(t, p2, "bad.svc."+zone, dns.TypeA))
}

func TestUnhealthyInstanceDropped(t *testing.T) {
	p := seeded(t, svc("web", inst("w1", "10.0.0.1", 80, 1, true), inst("w2", "10.0.0.2", 80, 1, true)))
	assert.ElementsMatch(t, []string{"10.0.0.1", "10.0.0.2"}, ips(t, p, "web.svc."+zone, dns.TypeA))

	updated := svc("web", inst("w1", "10.0.0.1", 80, 1, true), inst("w2", "10.0.0.2", 80, 1, false))
	require.NoError(t, p.st.apply(Event{Type: EventUpsert, Revision: 2, Service: &updated}, p.cfg.Now()))

	assert.Equal(t, []string{"10.0.0.1"}, ips(t, p, "web.svc."+zone, dns.TypeA))
	res, _ := p.Lookup("_http._tcp.web.svc."+zone, dns.TypeSRV)
	require.Len(t, res.Answers, 1)
	assert.Equal(t, "w1.web.svc."+zone, res.Answers[0].Target)
}

func TestWeightedRoundRobin(t *testing.T) {
	p := seeded(t, svc("web",
		inst("a", "10.0.0.1", 80, 5, true),
		inst("b", "10.0.0.2", 80, 1, true),
		inst("c", "10.0.0.3", 80, 0, true), // weight 0 counts as 1
	))
	first := map[string]int{}
	const n = 700
	for i := 0; i < n; i++ {
		got := ips(t, p, "web.svc."+zone, dns.TypeA)
		require.Len(t, got, 3, "every healthy instance is in each answer")
		first[got[0]]++
	}
	assert.Equal(t, n*5/7, first["10.0.0.1"])
	assert.Equal(t, n/7, first["10.0.0.2"])
	assert.Equal(t, n/7, first["10.0.0.3"])
}

func TestLookupSRV(t *testing.T) {
	p := seeded(t, svc("web",
		inst("w1", "10.0.0.1", 8080, 3, true),
		inst("w2", "fd00::2", 9090, 0, true),
		Instance{ID: "u1", Address: "10.0.0.5", Port: 53, Proto: "udp", Healthy: true},
	))
	res, err := p.Lookup("_http._tcp.web.svc."+zone+".", dns.TypeSRV)
	require.NoError(t, err)
	require.Len(t, res.Answers, 2)
	byTarget := map[string]uint16{}
	for _, r := range res.Answers {
		assert.EqualValues(t, dns.TypeSRV, r.Type)
		byTarget[r.Target] = r.Port
	}
	assert.Equal(t, map[string]uint16{"w1.web.svc." + zone: 8080, "w2.web.svc." + zone: 9090}, byTarget)
	for _, r := range res.Answers {
		if r.Target == "w1.web.svc."+zone {
			assert.EqualValues(t, 3, r.Weight)
		} else {
			assert.EqualValues(t, 1, r.Weight)
		}
	}
	require.Len(t, res.Extra, 2)
	for _, r := range res.Extra {
		if r.Name == "w1.web.svc."+zone {
			assert.Equal(t, uint16(dns.TypeA), r.Type)
			assert.Equal(t, "10.0.0.1", r.IP.String())
		} else {
			assert.Equal(t, uint16(dns.TypeAAAA), r.Type)
		}
	}

	// The SRV targets resolve to their own instance.
	assert.Equal(t, []string{"10.0.0.1"}, ips(t, p, "w1.web.svc."+zone, dns.TypeA))
	assert.Empty(t, ips(t, p, "w1.web.svc."+zone, dns.TypeAAAA))

	// Wrong application label for the http instances: NODATA (only tcp-any instances would match).
	res, _ = p.Lookup("_grpc._tcp.web.svc."+zone, dns.TypeSRV)
	assert.Equal(t, 0, res.Rcode)
	assert.Empty(t, res.Answers)
	// udp transport never matches an http instance, only the udp one.
	res, _ = p.Lookup("_http._udp.web.svc."+zone, dns.TypeSRV)
	require.Len(t, res.Answers, 1)
	assert.Equal(t, "u1.web.svc."+zone, res.Answers[0].Target)
	// Transport-style proto matches any app label.
	res, _ = p.Lookup("_dns._udp.web.svc."+zone, dns.TypeSRV)
	require.Len(t, res.Answers, 1)
	assert.EqualValues(t, 53, res.Answers[0].Port)
	// Unknown service.
	res, _ = p.Lookup("_http._tcp.zzz.svc."+zone, dns.TypeSRV)
	assert.Equal(t, 3, res.Rcode)
	// Non-SRV types on an SRV name: NODATA.
	res, _ = p.Lookup("_http._tcp.web.svc."+zone, dns.TypeA)
	assert.Empty(t, res.Answers)
}

func TestLookupTXT(t *testing.T) {
	p := seeded(t, svc("web", inst("w1", "10.0.0.1", 80, 1, true)))
	res, err := p.Lookup("web.svc."+zone, dns.TypeTXT)
	require.NoError(t, err)
	require.Len(t, res.Answers, 1)
	assert.Equal(t, []string{"url=http://web.lan:8080", "kind=http"}, res.Answers[0].Text)
}

func TestZoneParsing(t *testing.T) {
	p := seeded(t, svc("web", inst("w1", "10.0.0.1", 80, 1, true)))
	tests := []struct {
		name    string
		handles bool
		rcode   int
		answers int
	}{
		{"web.svc.lab.hitorro.com", true, 0, 1},
		{"WEB.Svc.LAB.hitorro.com.", true, 0, 1},
		{"web.svc.other.com", false, 0, 0},
		{"web.lab.hitorro.com", false, 0, 0},
		{"notsvc.lab.hitorro.com", false, 0, 0},
		{"xlab.hitorro.com", false, 0, 0},
		{"lab.hitorro.com", true, 0, 0},
		{"svc.lab.hitorro.com.", true, 0, 0},
		{"missing.svc.lab.hitorro.com", true, 3, 0},
		{"a.b.c.d.svc.lab.hitorro.com", true, 3, 0},
		{".svc.lab.hitorro.com", true, 3, 0},
		{"web.svc.lab.hitorro.com.evil.com", false, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.handles, p.Handles(tc.name))
			if !tc.handles {
				return
			}
			res, err := p.Lookup(tc.name, dns.TypeA)
			require.NoError(t, err)
			assert.Equal(t, tc.rcode, res.Rcode)
			assert.Len(t, res.Answers, tc.answers)
		})
	}

	// Zone configured with trailing dot and mixed case.
	p2, err := New(Config{Zone: "Lab.Example.COM."}, newFakeFeed())
	require.NoError(t, err)
	assert.True(t, p2.Handles("x.svc.lab.example.com"))
	_, err = New(Config{Zone: ""}, newFakeFeed())
	assert.Error(t, err)
}

func TestServeStaleThenServfail(t *testing.T) {
	feed := newFakeFeed()
	feed.emit(EventUpsert, svc("web", inst("w1", "10.0.0.1", 80, 1, true)))
	p, clk := newPlugin(t, feed, nil)

	// Never synced: no data to serve.
	_, err := p.Lookup("web.svc."+zone, dns.TypeA)
	assert.ErrorIs(t, err, ErrStale)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)
	defer p.Stop()
	eventually(t, func() bool { _, err := p.Lookup("web.svc."+zone, dns.TypeA); return err == nil }, "initial sync")

	// Still fresh while connected, however long it is quiet.
	clk.Advance(time.Hour)
	_, err = p.Lookup("web.svc."+zone, dns.TypeA)
	require.NoError(t, err)

	feed.disconnect()
	eventually(t, func() bool {
		p.st.mu.RLock()
		defer p.st.mu.RUnlock()
		return !p.st.connected
	}, "disconnect noticed")

	clk.Advance(59 * time.Second)
	assert.Equal(t, []string{"10.0.0.1"}, ips(t, p, "web.svc."+zone, dns.TypeA), "stale data served within bound")

	clk.Advance(2 * time.Second)
	_, err = p.Lookup("web.svc."+zone, dns.TypeA)
	assert.ErrorIs(t, err, ErrStale)
	_, err = p.Lookup("_http._tcp.web.svc."+zone, dns.TypeSRV)
	assert.ErrorIs(t, err, ErrStale)
}

func TestResyncAfterReconnect(t *testing.T) {
	feed := newFakeFeed()
	feed.emit(EventUpsert, svc("keep", inst("k1", "10.0.0.1", 80, 1, true), inst("k2", "10.0.0.2", 80, 1, true)))
	feed.emit(EventUpsert, svc("gone", inst("g1", "10.0.0.3", 80, 1, true)))
	p, _ := newPlugin(t, feed, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)
	defer p.Stop()
	<-feed.opened
	eventually(t, func() bool { return len(ips(t, p, "gone.svc."+zone, dns.TypeA)) == 1 }, "initial")

	feed.disconnect()
	feed.mutateOffline(EventDelete, svc("gone"))
	feed.mutateOffline(EventUpsert, svc("new", inst("n1", "10.0.0.4", 80, 1, true)))
	feed.mutateOffline(EventUpsert, svc("keep", inst("k1", "10.0.0.1", 80, 1, true), inst("k2", "10.0.0.2", 80, 1, false)))
	feed.reconnectable()

	eventually(t, func() bool {
		r, err := p.Lookup("gone.svc."+zone, dns.TypeA)
		return err == nil && r.Rcode == 3
	}, "deleted service disappears")
	assert.Equal(t, []string{"10.0.0.4"}, ips(t, p, "new.svc."+zone, dns.TypeA))
	assert.Equal(t, []string{"10.0.0.1"}, ips(t, p, "keep.svc."+zone, dns.TypeA))

	// Live events keep applying on the new stream.
	feed.emit(EventUpsert, svc("new", inst("n1", "10.0.0.4", 80, 1, false)))
	eventually(t, func() bool { return len(ips(t, p, "new.svc."+zone, dns.TypeA)) == 0 }, "live event after resync")
}

func TestGapTriggersFullResync(t *testing.T) {
	feed := newFakeFeed()
	feed.emit(EventUpsert, svc("web", inst("w1", "10.0.0.1", 80, 1, true)))
	p, _ := newPlugin(t, feed, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)
	defer p.Stop()
	<-feed.opened

	// A skipped revision (the feed lost an event): plugin must reconnect with since=0.
	feed.mu.Lock()
	feed.rev += 3
	feed.services["web"] = svc("web", inst("w1", "10.0.0.1", 80, 1, true), inst("w9", "10.0.0.9", 80, 1, true))
	rev := feed.rev
	w := svc("web", inst("w1", "10.0.0.1", 80, 1, true), inst("w9", "10.0.0.9", 80, 1, true))
	feed.streams[len(feed.streams)-1] <- Event{Type: EventUpsert, Revision: rev, Service: &w}
	feed.mu.Unlock()

	eventually(t, func() bool { return len(ips(t, p, "web.svc."+zone, dns.TypeA)) == 2 }, "resynced")
	feed.mu.Lock()
	defer feed.mu.Unlock()
	assert.Equal(t, int64(0), feed.sinces[len(feed.sinces)-1], "full resync requested with revision 0")
}

func TestPeriodicResync(t *testing.T) {
	feed := newFakeFeed()
	feed.emit(EventUpsert, svc("web", inst("w1", "10.0.0.1", 80, 1, true)))
	p, _ := newPlugin(t, feed, func(c *Config) { c.ResyncInterval = 20 * time.Millisecond })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)
	defer p.Stop()
	<-feed.opened
	<-feed.opened // second connection caused by the resync timer
}

func TestHTTPFeed(t *testing.T) {
	var gotAuth, gotRev atomic.Value
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/registry/watch", func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		gotRev.Store(r.URL.Query().Get("revision"))
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Write([]byte(`{"revision":1,"type":"snapshot","services":[{"name":"web","kind":"http","url":"http://x","instances":[{"id":"w1","address":"10.0.0.1","port":80,"healthy":true}]}]}` + "\n"))
		w.Write([]byte("this is not json\n\n"))
		w.Write([]byte(`{"revision":2,"type":"delete","service":{"name":"web"}}` + "\n"))
	})
	mux.HandleFunc("/boom/v1/registry/watch", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	logger := logrus.New()
	logger.SetLevel(logrus.PanicLevel)

	f := NewHTTPFeed(ts.URL+"/", "tok", time.Second, logger)
	ch, err := f.Watch(context.Background(), 7)
	require.NoError(t, err)
	var evs []Event
	for ev := range ch {
		evs = append(evs, ev)
	}
	require.Len(t, evs, 2, "malformed line skipped")
	assert.Equal(t, "Bearer tok", gotAuth.Load())
	assert.Equal(t, "7", gotRev.Load())
	assert.Equal(t, EventSnapshot, evs[0].Type)
	require.Len(t, evs[0].Services, 1)
	assert.Equal(t, "10.0.0.1", evs[0].Services[0].Instances[0].Address)
	assert.Equal(t, EventDelete, evs[1].Type)
	assert.EqualValues(t, 2, evs[1].Revision)

	_, err = NewHTTPFeed(ts.URL, "wrong", time.Second, logger).Watch(context.Background(), 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
	assert.NotContains(t, err.Error(), "wrong")

	_, err = NewHTTPFeed(ts.URL+"/boom", "tok", time.Second, logger).Watch(context.Background(), 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "500")

	_, err = NewHTTPFeed("http://127.0.0.1:1", "tok", time.Second, logger).Watch(context.Background(), 0)
	assert.Error(t, err)
}

func TestRaceLookupWhileApplying(t *testing.T) {
	p := seeded(t, svc("web", inst("w1", "10.0.0.1", 80, 1, true)))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = p.Lookup("web.svc."+zone, dns.TypeA)
					_, _ = p.Lookup("_http._tcp.web.svc."+zone, dns.TypeSRV)
				}
			}
		}()
	}
	for rev := int64(2); rev < 400; rev++ {
		s := svc("web", inst("w1", "10.0.0.1", 80, int(rev%5), rev%2 == 0), inst("w2", "10.0.0.2", 80, 1, true))
		require.NoError(t, p.st.apply(Event{Type: EventUpsert, Revision: rev, Service: &s}, p.cfg.Now()))
		if rev%50 == 0 {
			p.st.replace([]Service{s}, rev, p.cfg.Now())
		}
	}
	close(stop)
	wg.Wait()
}

func TestInstanceLabel(t *testing.T) {
	assert.Equal(t, "my-id-1", instanceLabel(Instance{ID: "My_ID.1"}))
	assert.Equal(t, "10-0-0-1", instanceLabel(Instance{Address: "10.0.0.1"}))
	assert.Len(t, instanceLabel(Instance{ID: strings.Repeat("a", 100)}), 63)
	_ = net.IP{}
	_ = addrs
}
