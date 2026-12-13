// Package node is the Q2's Tailscale node (tsnet, userspace networking: the Q2's kernel has no TUN) and
// the view of it the rest of the app uses.
package node

import (
	"cmp"
	"context"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"tailscale.com/health"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/tsconst"
	"tailscale.com/tsnet"

	_ "tailscale.com/feature/taildrop" // receiving files: tsnet leaves it out

	"q2-tailscale/internal/taildrop"
)

// Peer is a machine on the tailnet: its MagicDNS name (the first label, lower case), its full name
// (no trailing dot) and its Tailscale IPv4.
type Peer struct {
	Name, FQDN string
	IP         netip.Addr
	Online     bool
}

// Status is the node as the pages and the reconciler see it. State is tsnet's backend state
// (NeedsLogin, Starting, Running, Stopped, …); AuthURL the sign-in link while NeedsLogin.
type Status struct {
	State, AuthURL, Self string
	SelfIP               netip.Addr
	Suffix               string
	Peers                []Peer // by name; machines without an IPv4 left out
	Services             []Peer // Tailscale Services (navidrome.<tailnet>.ts.net): names, not machines
	Warnings             []Warning
	LogsRequired         bool // the tailnet requires logs, which are off: Tailscale stopped the node
	CertDomain           string         // the node's HTTPS name (q2-pod.<tailnet>.ts.net), "" while HTTPS is off for the tailnet
	SelfUser             tailcfg.UserID // the owner: whose devices may reach the Q2's app pages
	KeyExpiry            time.Time      // when the sign-in expires; zero with key expiry off for the Q2
}

// soon is how long before the sign-in expires the app warns: time to renew it before a trip.
const soon = 7 * 24 * time.Hour

// ExpiresSoon is whether the sign-in expires within a week, and in how many days, rounded up (1 for
// later today). Never with key expiry off.
func (s Status) ExpiresSoon(now time.Time) (days int, ok bool) {
	if s.KeyExpiry.IsZero() {
		return 0, false
	}
	left := s.KeyExpiry.Sub(now)
	if left > soon {
		return 0, false
	}
	if left <= 0 {
		return 0, true
	}
	return int((left + 24*time.Hour - 1) / (24 * time.Hour)), true
}

// Warning is one of Tailscale's health warnings, as its apps show it.
type Warning struct{ Title, Text string }

// quiet are warnings the page shows as its state already.
var quiet = map[health.WarnableCode]bool{"warming-up": true, "wantrunning-false": true}

// LogsRequired is whether Tailscale stopped the node because its tailnet requires logs (network flow
// logs) and they are off: a low-severity local-log warning, which Warnings leaves out.
func LogsRequired(st *health.State) bool {
	if st == nil {
		return false
	}
	u, ok := st.Warnings[tsconst.HealthWarnableLocalLogConfigError]
	return ok && strings.Contains(u.Text, "tailnet requires logging")
}

// Warnings are Tailscale's health warnings of medium severity or more, the most severe first, then
// by title; nil when healthy.
func Warnings(st *health.State) []Warning {
	if st == nil {
		return nil
	}
	rank := map[health.Severity]int{health.SeverityHigh: 0, health.SeverityMedium: 1}
	var us []health.UnhealthyState
	for code, u := range st.Warnings {
		if _, ok := rank[u.Severity]; ok && !quiet[code] {
			us = append(us, u)
		}
	}
	slices.SortFunc(us, func(a, b health.UnhealthyState) int {
		if d := rank[a.Severity] - rank[b.Severity]; d != 0 {
			return d
		}
		return strings.Compare(a.Title, b.Title)
	})
	var out []Warning
	for _, u := range us {
		out = append(out, Warning{Title: u.Title, Text: u.Text})
	}
	return out
}

// cgnat is the range Tailscale gives out IPv4s in, machines' and Services' alike.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// Services are the tailnet names in the netmap's extra DNS records that aren't machines: Tailscale
// Services, whose name resolves to a virtual IP that Tailscale routes to the machine hosting it. They
// come by name, Online (a Service has no state of its own), IPv4 in 100.64/10 only, by name.
func Services(recs []tailcfg.DNSRecord, peers []Peer) []Peer {
	var out []Peer
	for _, r := range recs {
		if r.Type != "" && r.Type != "A" {
			continue
		}
		ip, err := netip.ParseAddr(r.Value)
		if err != nil || !ip.Is4() || !cgnat.Contains(ip) {
			continue
		}
		fqdn := strings.ToLower(strings.TrimSuffix(r.Name, "."))
		name, _, _ := strings.Cut(fqdn, ".")
		if name == "" || slices.ContainsFunc(peers, func(p Peer) bool { return p.FQDN == fqdn || p.IP == ip }) ||
			slices.ContainsFunc(out, func(p Peer) bool { return p.FQDN == fqdn }) {
			continue
		}
		out = append(out, Peer{Name: name, FQDN: fqdn, IP: ip, Online: true})
	}
	slices.SortFunc(out, func(a, b Peer) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Node is what the app needs of the Tailscale node.
type Node interface {
	Start(ctx context.Context) error
	Status() Status
	Updates() <-chan struct{} // a value after each change of Status
	Dial(ctx context.Context, network, addr string) (net.Conn, error)
	Logout(ctx context.Context) error              // signs out, then asks for a new sign-in link
	Reauth(ctx context.Context) error              // asks for a new sign-in link, signed in and connected meanwhile
	SetRunning(ctx context.Context, on bool) error // connects or disconnects, signed in either way
	Close() error
}

func ipv4(ips []netip.Addr) netip.Addr {
	for _, ip := range ips {
		if ip.Is4() {
			return ip
		}
	}
	return netip.Addr{}
}

// FromIPN converts tsnet's status; nil is Starting.
func FromIPN(st *ipnstate.Status) Status {
	if st == nil {
		return Status{State: "Starting"}
	}
	out := Status{State: st.BackendState, AuthURL: st.AuthURL}
	if st.Self != nil {
		// its name on the tailnet, as MagicDNS has it (a rename in the admin console shows here),
		// else, before it has one, its own
		out.Self, _, _ = strings.Cut(strings.ToLower(strings.TrimSuffix(st.Self.DNSName, ".")), ".")
		if out.Self == "" {
			out.Self = st.Self.HostName
		}
		out.SelfIP = ipv4(st.Self.TailscaleIPs)
		out.SelfUser = st.Self.UserID
		if st.Self.KeyExpiry != nil {
			out.KeyExpiry = *st.Self.KeyExpiry
		}
	}
	if len(st.CertDomains) > 0 {
		out.CertDomain = strings.ToLower(st.CertDomains[0])
	}
	if st.CurrentTailnet != nil {
		out.Suffix = strings.ToLower(st.CurrentTailnet.MagicDNSSuffix)
	}
	for _, p := range st.Peer {
		ip := ipv4(p.TailscaleIPs)
		if !ip.IsValid() {
			continue
		}
		fqdn := strings.ToLower(strings.TrimSuffix(p.DNSName, "."))
		name, _, _ := strings.Cut(fqdn, ".")
		if name == "" {
			continue
		}
		out.Peers = append(out.Peers, Peer{Name: name, FQDN: fqdn, IP: ip, Online: p.Online})
	}
	slices.SortFunc(out.Peers, func(a, b Peer) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// TSNet is the Node, on tsnet.
type TSNet struct {
	dir          string
	srv          *tsnet.Server
	updates      chan struct{}
	mu           sync.Mutex
	st           Status
	health       []Warning // from the bus's health messages
	logsRequired bool      // and whether they say the tailnet requires logs
}

// NewTSNet is a node keeping its identity in stateDir (on the card: the same device across restarts),
// named hostname, logging to logf.
func NewTSNet(stateDir, hostname string, keys ipn.StateStore, logf func(string, ...any)) *TSNet {
	return &TSNet{
		dir: stateDir,
		srv: &tsnet.Server{Dir: stateDir, Store: keys, Hostname: hostname, Ephemeral: false, Logf: logf,
			UserLogf: logf},
		updates: make(chan struct{}, 1),
		st:      Status{State: "Starting"},
	}
}

func (n *TSNet) Updates() <-chan struct{} { return n.updates }

func (n *TSNet) Status() Status {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.st
}

// Listen listens on the node's tailnet addresses (remote's forwarder: q2remote's port).
func (n *TSNet) Listen(network, addr string) (net.Listener, error) {
	return n.srv.Listen(network, addr)
}

// ListenTLS listens over HTTPS on the node's tailnet addresses, with Tailscale's certificate for its
// name (fetched at the first connection); an error while HTTPS is off for the tailnet.
func (n *TSNet) ListenTLS(network, addr string) (net.Listener, error) {
	return n.srv.ListenTLS(network, addr)
}

// Cert gets (or renews) the node's HTTPS certificate for domain, as ListenTLS would at its first
// connection; an error says why it can't.
func (n *TSNet) Cert(ctx context.Context, domain string) error {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return err
	}
	_, _, err = lc.CertPair(ctx, domain)
	return err
}

// Owner is whether a connection from remote (ip:port on the tailnet) comes from one of the owner's own
// devices: the same user, not a tagged machine or one shared in from another tailnet.
func (n *TSNet) Owner(ctx context.Context, remote string) bool {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return false
	}
	who, err := lc.WhoIs(ctx, remote)
	if err != nil || who == nil || who.Node == nil || who.UserProfile == nil || who.Node.IsTagged() {
		return false
	}
	self := n.Status().SelfUser
	return !self.IsZero() && who.UserProfile.ID == self
}

func (n *TSNet) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	return n.srv.Dial(ctx, network, addr)
}

// Start starts tsnet (which, without a saved login, asks for a sign-in link itself) and follows its
// state: its changes refresh Status and signal Updates, at most once every 2 s (throttle), and the
// engine's statistics alone not at all.
func (n *TSNet) Start(ctx context.Context) error {
	if err := n.srv.Start(); err != nil {
		return err
	}
	lc, err := n.srv.LocalClient()
	if err != nil {
		return err
	}
	th := newThrottle(2*time.Second, func() { n.refresh(ctx) })
	go func() {
		for ctx.Err() == nil {
			w, err := lc.WatchIPNBus(ctx, ipn.NotifyInitialState|ipn.NotifyInitialHealthState)
			if err != nil {
				time.Sleep(time.Second)
				continue
			}
			for {
				msg, err := w.Next()
				if err != nil {
					break
				}
				if msg.Health != nil {
					n.mu.Lock()
					n.health = Warnings(msg.Health)
					n.logsRequired = LogsRequired(msg.Health)
					n.mu.Unlock()
				}
				if !statsOnly(msg) {
					th.kick()
				}
			}
			w.Close()
		}
	}()
	go func() { // the peers' online state changes without a bus message: a slow poll keeps it fresh
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				n.refresh(ctx)
			}
		}
	}()
	n.refresh(ctx)
	return nil
}

func (n *TSNet) refresh(ctx context.Context) {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return
	}
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	st, err := lc.Status(c)
	if err != nil {
		return
	}
	s := FromIPN(st)
	if s.State == "Running" {
		if dns, err := lc.DNSConfig(c); err == nil && dns != nil {
			s.Services = Services(dns.ExtraRecords, s.Peers)
		}
	}
	n.mu.Lock()
	s.Warnings = n.health
	s.LogsRequired = n.logsRequired
	n.st = s
	n.mu.Unlock()
	select {
	case n.updates <- struct{}{}:
	default:
	}
}

func (n *TSNet) Logout(ctx context.Context) error {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return err
	}
	if err := lc.Logout(ctx); err != nil {
		return err
	}
	err = lc.StartLoginInteractive(ctx)
	n.refresh(ctx)
	return err
}

// PathOf is how a machine is reached now, as tailscale status shows it: "direct", "via relay (fra)"
// (Tailscale's relay servers, by region) or "via peer relay"; "" without recent traffic to it, when
// the path isn't known. " · post-quantum" follows when the session used Tailscale 1.106's hybrid
// post-quantum handshake (ML-KEM-768), as tailscale status's hybrid-pq. Read from the status tsnet
// keeps anyway: nothing is sent to find it.
func PathOf(p *ipnstate.PeerStatus) string {
	path := ""
	switch {
	case !p.Active:
		return ""
	case p.CurAddr != "":
		path = "direct"
	case p.PeerRelay != "":
		path = "via peer relay"
	case p.Relay != "":
		path = "via relay (" + p.Relay + ")"
	default:
		return ""
	}
	if cmp.Or(p.LastProtocol, p.Protocol) == ipnstate.ProtocolWireGuardV1TSPQHybridV1 {
		path += " · post-quantum"
	}
	return path
}

// Paths is each machine's path now (PathOf), by its Tailscale IPv4 address; read on demand, as the
// cached Status leaves the engine's statistics out.
func (n *TSNet) Paths(ctx context.Context) map[netip.Addr]string {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return nil
	}
	st, err := lc.Status(ctx)
	if err != nil {
		return nil
	}
	out := map[netip.Addr]string{}
	for _, p := range st.Peer {
		if ip := ipv4(p.TailscaleIPs); ip.IsValid() {
			if path := PathOf(p); path != "" {
				out[ip] = path
			}
		}
	}
	return out
}

// Reauth is tailscale up --force-reauth: a new sign-in link while the node stays connected, so a sign-in
// about to expire is renewed and the Q2 keeps its name and Tailscale IP.
func (n *TSNet) Reauth(ctx context.Context) error {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return err
	}
	err = lc.StartLoginInteractive(ctx)
	n.refresh(ctx)
	return err
}

// SetRunning is tailscale up and down: WantRunning, the login kept.
func (n *TSNet) SetRunning(ctx context.Context, on bool) error {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return err
	}
	_, err = lc.EditPrefs(ctx, &ipn.MaskedPrefs{Prefs: ipn.Prefs{WantRunning: on}, WantRunningSet: true})
	n.refresh(ctx)
	return err
}

func (n *TSNet) Close() error { return n.srv.Close() }

// Await waits up to d for whole Taildrop files (taildrop.Source).
func (n *TSNet) Await(ctx context.Context, d time.Duration) ([]taildrop.File, error) {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return nil, err
	}
	ws, err := lc.AwaitWaitingFiles(ctx, d)
	if err != nil {
		return nil, err
	}
	out := make([]taildrop.File, len(ws))
	for i, w := range ws {
		out[i] = taildrop.File{Name: w.Name, Size: w.Size}
	}
	return out, nil
}

// Open reads a waiting Taildrop file.
func (n *TSNet) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return nil, err
	}
	rc, _, err := lc.GetWaitingFile(ctx, name)
	return rc, err
}

// Delete lets Tailscale forget a waiting Taildrop file.
func (n *TSNet) Delete(ctx context.Context, name string) error {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return err
	}
	return lc.DeleteWaitingFile(ctx, name)
}

// Staged is where Tailscale keeps the waiting file name: <state>/files/<login>-uid-<n>/name, "" when not
// exactly one matches.
func (n *TSNet) Staged(name string) string {
	m, _ := filepath.Glob(filepath.Join(n.dir, "files", "*", name))
	if len(m) != 1 || filepath.Base(m[0]) != name {
		return ""
	}
	return m[0]
}
