package cloudstack

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
	"github.com/sirupsen/logrus"

	"github.com/geekychris/godns/pkg/api"
)

// ErrStale is returned by Lookup when the registry mirror is older than
// MaxStaleness (or has never been loaded); the server answers SERVFAIL.
var ErrStale = errors.New("cloudstack: registry data is stale")

// Config configures the plugin.
type Config struct {
	Zone           string        // e.g. "lab.hitorro.com"
	MaxStaleness   time.Duration // serve last known data this long after losing the feed
	TTL            time.Duration // TTL of answers
	ResyncInterval time.Duration // periodic forced full resync; 0 disables

	// Optional knobs, mainly for tests.
	Now        func() time.Time
	MinBackoff time.Duration
	MaxBackoff time.Duration
	Logger     *logrus.Logger
}

// Plugin is a api.RecordProvider backed by cloud-stack's registry feed.
type Plugin struct {
	zone   string // lowercase, no trailing dot
	suffix string // ".svc." + zone
	cfg    Config
	feed   Feed
	st     *state
	log    *logrus.Logger

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

var _ api.RecordProvider = (*Plugin)(nil)

// New creates a plugin reading from feed. Call Start to begin syncing.
func New(cfg Config, feed Feed) (*Plugin, error) {
	zone := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(cfg.Zone), "."))
	if zone == "" {
		return nil, errors.New("cloudstack: zone is required")
	}
	if feed == nil {
		return nil, errors.New("cloudstack: feed is required")
	}
	if cfg.MaxStaleness <= 0 {
		cfg.MaxStaleness = 5 * time.Minute
	}
	if cfg.TTL <= 0 {
		cfg.TTL = 5 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = time.Second
	}
	if cfg.MaxBackoff < cfg.MinBackoff {
		cfg.MaxBackoff = 30 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = logrus.New()
	}
	return &Plugin{
		zone: zone, suffix: ".svc." + zone, cfg: cfg, feed: feed,
		st: newState(), log: cfg.Logger,
	}, nil
}

// Name implements api.RecordProvider.
func (p *Plugin) Name() string { return "cloudstack" }

// Handles reports whether qname is inside <zone> under the svc label.
func (p *Plugin) Handles(qname string) bool {
	q := normalize(qname)
	return q == p.zone || q == "svc."+p.zone || strings.HasSuffix(q, p.suffix)
}

func normalize(n string) string { return strings.ToLower(strings.TrimSuffix(n, ".")) }

// Start launches the background sync loop. It is stopped by Stop or when ctx
// is cancelled.
func (p *Plugin) Start(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel != nil {
		return
	}
	ctx, p.cancel = context.WithCancel(ctx)
	p.done = make(chan struct{})
	go func() {
		defer close(p.done)
		p.run(ctx)
	}()
}

// Stop stops the sync loop and waits for it to exit.
func (p *Plugin) Stop() {
	p.mu.Lock()
	cancel, done := p.cancel, p.done
	p.cancel = nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

func (p *Plugin) run(ctx context.Context) {
	backoff := p.cfg.MinBackoff
	forceResync := false
	for ctx.Err() == nil {
		since := int64(0)
		if !forceResync {
			since = p.st.rev()
		}
		opened, err := p.session(ctx, since, &forceResync)
		p.st.setConnected(false, p.cfg.Now())
		if ctx.Err() != nil {
			return
		}
		switch {
		case errors.Is(err, errGap), errors.Is(err, errResync):
			p.log.Infof("cloudstack: %v; performing full resync", err)
			forceResync = true
			backoff = p.cfg.MinBackoff
		default:
			p.log.Warnf("cloudstack: registry feed unavailable: %v (serving last known data for up to %s)", err, p.cfg.MaxStaleness)
			if opened {
				backoff = p.cfg.MinBackoff
			}
		}
		// Jittered sleep in [backoff/2, backoff).
		d := backoff/2 + time.Duration(rand.Int63n(int64(backoff/2)+1))
		select {
		case <-ctx.Done():
			return
		case <-time.After(d):
		}
		if backoff *= 2; backoff > p.cfg.MaxBackoff {
			backoff = p.cfg.MaxBackoff
		}
	}
}

// session runs one watch stream. It returns whether the stream was opened and
// why it ended (always non-nil unless ctx was cancelled).
func (p *Plugin) session(ctx context.Context, since int64, forceResync *bool) (bool, error) {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()

	ch, err := p.feed.Watch(sctx, since)
	if err != nil {
		return false, err
	}
	p.st.setConnected(true, p.cfg.Now())

	idle := time.NewTimer(p.cfg.MaxStaleness / 2)
	defer idle.Stop()
	var resync <-chan time.Time
	if p.cfg.ResyncInterval > 0 {
		t := time.NewTimer(p.cfg.ResyncInterval)
		defer t.Stop()
		resync = t.C
	}

	for {
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-resync:
			return true, errResync
		case <-idle.C:
			// No traffic at all (not even pings): the connection may be
			// half-open. Reconnect; the revision lets the server resume.
			return true, errors.New("feed idle")
		case ev, ok := <-ch:
			if !ok {
				return true, errors.New("feed disconnected")
			}
			if err := p.st.apply(ev, p.cfg.Now()); err != nil {
				return true, err
			}
			if ev.Type == EventSnapshot {
				*forceResync = false
			}
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(p.cfg.MaxStaleness / 2)
		}
	}
}

// fresh reports whether the registry may be served.
func (p *Plugin) fresh() bool {
	p.st.mu.RLock()
	defer p.st.mu.RUnlock()
	if !p.st.synced {
		return false
	}
	return p.st.connected || p.cfg.Now().Sub(p.st.lastSync) <= p.cfg.MaxStaleness
}

// target is a parsed query name.
type query struct {
	service  string // service label
	instance string // instance label for SRV targets, else ""
	app      string // SRV application label without underscore
	srvTrans string // "tcp"/"udp"; set only for SRV owner names
	bare     bool   // zone apex or svc.<zone> itself
}

func (p *Plugin) parse(qname string) (query, bool) {
	q := normalize(qname)
	if q == p.zone || q == "svc."+p.zone {
		return query{bare: true}, true
	}
	if !strings.HasSuffix(q, p.suffix) {
		return query{}, false
	}
	labels := strings.Split(strings.TrimSuffix(q, p.suffix), ".")
	for _, l := range labels {
		if l == "" {
			return query{}, false
		}
	}
	switch {
	case len(labels) == 1:
		return query{service: labels[0]}, true
	case len(labels) == 2 && !strings.HasPrefix(labels[0], "_"):
		return query{instance: labels[0], service: labels[1]}, true
	case len(labels) == 3 && strings.HasPrefix(labels[0], "_") && strings.HasPrefix(labels[1], "_"):
		return query{app: labels[0][1:], srvTrans: labels[1][1:], service: labels[2]}, true
	}
	// Inside the zone but not a shape we serve: the name does not exist.
	return query{service: "\x00"}, true
}

func (p *Plugin) ttl() uint32 {
	s := int64(p.cfg.TTL / time.Second)
	if s < 1 {
		s = 1
	}
	return uint32(s)
}

// Lookup implements api.RecordProvider.
func (p *Plugin) Lookup(qname string, qtype uint16) (api.Result, error) {
	if !p.fresh() {
		return api.Result{}, ErrStale
	}
	q, ok := p.parse(qname)
	if !ok {
		return api.Result{Rcode: api.RcodeNameErr, TTL: p.ttl()}, nil
	}
	res := api.Result{Rcode: api.RcodeSuccess, TTL: p.ttl()}
	if q.bare {
		return res, nil
	}

	p.st.mu.RLock()
	ss := p.st.services[key(q.service)]
	var svc Service
	if ss != nil {
		svc = ss.svc
	}
	p.st.mu.RUnlock()
	if ss == nil {
		res.Rcode = api.RcodeNameErr
		return res, nil
	}
	owner := normalize(qname)

	healthy := make([]Instance, 0, len(svc.Instances))
	for _, in := range svc.Instances {
		if in.Healthy && net.ParseIP(in.Address) != nil {
			healthy = append(healthy, in)
		}
	}

	switch {
	case q.instance != "": // SRV target name
		for _, in := range healthy {
			if instanceLabel(in) == q.instance {
				res.Answers = addrRecords(owner, qtype, []Instance{in})
			}
		}
		if len(res.Answers) == 0 && !hasInstanceLabel(svc, q.instance) {
			res.Rcode = api.RcodeNameErr
		}
	case q.srvTrans != "":
		if qtype != dns.TypeSRV {
			return res, nil
		}
		var match []Instance
		for _, in := range healthy {
			if matchesSRV(in, q.app, q.srvTrans) {
				match = append(match, in)
			}
		}
		res.Answers, res.Extra = p.srvRecords(ss, owner, svc.Name, match)
	default:
		switch qtype {
		case dns.TypeA, dns.TypeAAAA:
			res.Answers = p.orderedAddrs(ss, owner, qtype, healthy)
		case dns.TypeTXT:
			var txt []string
			if svc.URL != "" {
				txt = append(txt, "url="+svc.URL)
			}
			if svc.Kind != "" {
				txt = append(txt, "kind="+svc.Kind)
			}
			if len(txt) > 0 {
				res.Answers = []api.Record{{Name: owner, Type: dns.TypeTXT, Text: txt}}
			}
		}
	}
	return res, nil
}

// matchesSRV decides whether an instance serves _<app>._<trans>.<svc>.
// An instance's Proto is either a transport ("tcp"/"udp"), matching any app
// label on that transport, or an application protocol such as "http", which
// matches that app label over TCP. Empty means TCP, any app.
func matchesSRV(in Instance, app, trans string) bool {
	switch pr := strings.ToLower(in.Proto); pr {
	case "":
		return trans == "tcp"
	case "tcp", "udp":
		return trans == pr
	default:
		return trans == "tcp" && app == pr
	}
}

func hasInstanceLabel(svc Service, label string) bool {
	for _, in := range svc.Instances {
		if instanceLabel(in) == label {
			return true
		}
	}
	return false
}

// instanceLabel is the DNS label naming an instance (used as the SRV target
// <label>.<svc>.svc.<zone>): the instance ID lowercased with characters
// outside [a-z0-9-] replaced by '-', or the address when there is no ID.
func instanceLabel(in Instance) string {
	id := in.ID
	if id == "" {
		id = in.Address
	}
	b := []byte(strings.ToLower(id))
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			b[i] = '-'
		}
	}
	l := string(b)
	if len(l) > 63 {
		l = l[:63]
	}
	return l
}

func addrRecords(owner string, qtype uint16, ins []Instance) []api.Record {
	var out []api.Record
	for _, in := range ins {
		ip := net.ParseIP(in.Address)
		if ip == nil {
			continue
		}
		if v4 := ip.To4(); v4 != nil {
			if qtype == dns.TypeA {
				out = append(out, api.Record{Name: owner, Type: dns.TypeA, IP: v4})
			}
		} else if qtype == dns.TypeAAAA {
			out = append(out, api.Record{Name: owner, Type: dns.TypeAAAA, IP: ip})
		}
	}
	return out
}

// orderedAddrs returns up to maxAnswers addresses of the right family in
// weighted round-robin order. Instances are sorted by ID first so the order
// does not depend on the feed's ordering.
func (p *Plugin) orderedAddrs(ss *svcState, owner string, qtype uint16, healthy []Instance) []api.Record {
	var fam []Instance
	for _, in := range healthy {
		if (net.ParseIP(in.Address).To4() != nil) == (qtype == dns.TypeA) {
			fam = append(fam, in)
		}
	}
	// A and AAAA are rotated by separate selectors so they do not skew each other.
	ordered := wrrOrder(&ss.rr, qtype, fam)
	recs := addrRecords(owner, qtype, ordered)
	if len(recs) > maxAnswers {
		recs = recs[:maxAnswers]
	}
	return recs
}

func wrrOrder(r *wrr, qtype uint16, ins []Instance) []Instance {
	sort.SliceStable(ins, func(i, j int) bool { return instanceLabel(ins[i]) < instanceLabel(ins[j]) })
	ids := make([]string, len(ins))
	w := make([]int, len(ins))
	for i, in := range ins {
		ids[i] = fmt.Sprintf("%d/%s", qtype, instanceLabel(in))
		w[i] = in.Weight
	}
	out := make([]Instance, 0, len(ins))
	for _, i := range r.order(ids, w) {
		out = append(out, ins[i])
	}
	return out
}

func (p *Plugin) srvRecords(ss *svcState, owner, svcName string, match []Instance) (answers, extra []api.Record) {
	ordered := wrrOrder(&ss.rr, dns.TypeSRV, match)
	for _, in := range ordered {
		if in.Port <= 0 || in.Port > 65535 {
			continue
		}
		w := weightOf(in.Weight)
		if w > 65535 {
			w = 65535
		}
		target := instanceLabel(in) + "." + strings.ToLower(svcName) + p.suffix
		answers = append(answers, api.Record{
			Name: owner, Type: dns.TypeSRV, Target: target,
			Port: uint16(in.Port), Weight: uint16(w),
		})
		qt := uint16(dns.TypeA)
		if net.ParseIP(in.Address).To4() == nil {
			qt = dns.TypeAAAA
		}
		extra = append(extra, addrRecords(target, qt, []Instance{in})...)
	}
	return answers, extra
}
