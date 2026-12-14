// Package proxy is the network tier's enforcement point for one devvm VM, run as devvm _proxy.
//
// devvm starts one per VM, listening on a loopback port. The VM's Lima hostagent runs under a
// Seatbelt profile, or a restricted QEMU network, that lets the VM reach nothing else, so every
// connection the VM makes goes through here. Other programs on the host can reach the port too, so
// requests must carry the VM's password (its config's, -config: see config.go), and the VM's
// placeholders end in its own key:
//
//   - CONNECT host:port and absolute-form requests (GET http://host/…) are checked against the
//     policy: devvm's built-in policies, read from its own files (IO.FS) once, and the user's
//     policy files (see policy.go); allowed ones are tunneled or forwarded, untouched.
//   - Names are resolved here, and connections to loopback, private, link-local and the host's own
//     addresses are refused unless a rule names the address (the "floor").
//   - A tunnel that starts with a TLS ClientHello must name the CONNECT host in its SNI.
//   - Hosts with a bound secret (Config.Secrets) are intercepted on :443 instead, to put the secret in
//     (see secrets.go). Everything else passes unread.
//   - Every decision goes to a JSON-lines log, and http://devvm.proxy/blocked lists recent blocks
//     (/blocked/new: those since the VM's last prompt; /ca.pem serves the CA).
//   - With Config.NixCache, http://devvm.proxy/nix/ is a Nix binary cache shared by VMs, which only the
//     host fills, from cache.nixos.org, checking what it keeps (see nixcache.go).
//   - With Config.Links, the VM's links (NAME:PORT, from the list devvm _links writes) go to their
//     sockets on the host before any rule, their bytes as they are (see links.go).
//
// It exits when the VM's hostagent does (Config.Lifeline). Standard library only, and internal/daemon,
// internal/landlock, internal/redact, internal/safefile and internal/vmname, which are too: it prints
// nothing itself, but writes to the streams devvm hands Main.
//
// Everything one proxy runs with and keeps between connections is in its server, which Main makes
// from the config (newServer): the package keeps no state of its own, so each test makes a server
// of its own, and none sees another's.
package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/devvmhq/devvm/internal/redact"
	"github.com/devvmhq/devvm/internal/vmname"
)

// newFlags defines devvm _proxy's one flag, -config, on a flag set of its own, writing into path. It
// takes one dash or two.
func newFlags(path *string) *flag.FlagSet {
	fs := flag.NewFlagSet("devvm _proxy", flag.ContinueOnError)
	fs.StringVar(path, "config", "", "the proxy's config (Config, JSON, mode 600): run the proxy with it (config.go)")
	return fs
}

// --- the server ---

// server is one proxy: what its config gave it, and what it keeps between connections, each part
// under a lock of its own. newServer makes it from a Config.
type server struct {
	vm       vmname.VM     // Config.VM, for the log
	password redact.Secret // the VM's password (Config.Password); empty: no check
	log      *log.Logger   // its own log lines (what it loaded, what failed), not events
	events   *events
	egress   *egress  // where a connection may go: the policy, the floor, the company proxy
	secrets  *secrets // Config.Secrets: the bindings and their values
	captures *captures
	ca       *ca // Config.CA, and its next (Config.CANext), for interception; nil: none
	// upstreamCAs is what the proxy's own TLS connections trust: nil, the system roots;
	// Config.UpstreamCAs, the user's CAs besides them.
	upstreamCAs *x509.CertPool
	// interceptPorts are the ports a host with a bound secret is intercepted on: HTTPS's alone, so
	// anything else to a bound host (SSH on :22, …) is tunneled.
	interceptPorts map[int]bool
	links          links
	nix            *nixCache
	// connects holds a slot for each CONNECT open (maxConnects); connectsFull is whether the
	// proxy's log has said the limit was reached since a tunnel last ended.
	connects     chan struct{}
	connectsFull atomic.Bool
	// helloWait bounds how long a tunnel's TLS ClientHello takes once it starts, and a transparent
	// connection's first bytes (helloTimeout; tests shorten it).
	helloWait time.Duration
	// goneWait is how long a plain-HTTP request goes on, its client gone, with nothing passed on
	// (goneWait; tests shorten it).
	goneWait    time.Duration
	transparent *transparent
	// requests are the slots of its requests upstream (maxRequests).
	requests *requests
	// conns are the connections its listener accepted and its handlers, which its close ends
	// and waits for (closeConns).
	conns conns
}

// closeWait is how long the proxy's close waits for its handlers once it has closed their
// connections: they end at once, but for a dial or a lookup still under way, which its own
// timeout ends.
const closeWait = 5 * time.Second

// closeConns ends every connection the proxy's listener accepted, tunnels and upgrades included,
// refuses requests to come, and waits for the handlers (conns.close), for at most closeWait: what
// the proxy does once it has stopped serving, as http.Server's Close leaves them.
func (s *server) closeConns() {
	if !s.conns.close(closeWait) {
		s.log.Printf("a handler was still running %s after the proxy closed", closeWait)
	}
}

// maxConnects is how many CONNECTs a VM's proxy carries at once, tunnels and interceptions alike:
// four times what a browser keeps open at most (Chrome's 256), and many times a package manager's
// (npm's 15 sockets, uv's 50 downloads), so several builds and installs at once fit, while a VM that opens tunnels without end can't take every descriptor
// the proxy has (two each).
const maxConnects = 1024

// --- who may use the proxy ---

// ProxyUser is the user every request names with its password, a VM's or a build's own, as devvm's
// backends put it in a guest's proxy settings.
const ProxyUser = "devvm"

// authorized: the request carries the VM's password (Basic, user ProxyUser). Lima's hostagent makes the
// VM's connections, so the port alone can't tell the VM apart from anything else on the host that
// reaches it: other VMs, other users. Inside an intercepted tunnel there's no proxy header: the
// CONNECT that opened it was checked.
func (s *server) authorized(r *http.Request) bool {
	if s.password.Empty() {
		return true
	}
	v := r.Header.Get("Proxy-Authorization")
	if len(v) < 6 || !strings.EqualFold(v[:6], "basic ") {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(v[6:]))
	return err == nil && subtle.ConstantTimeCompare(raw, []byte(ProxyUser+":"+s.password.Reveal())) == 1 //nolint:forbidigo // the password check itself
}

// --- events ---

// Event is one line of the event log, as JSON: a decision about a
// connection or a request. devvm network log reads them.
type Event struct {
	Time    string    `json:"time"`
	VM      vmname.VM `json:"vm"`
	Event   string    `json:"event"` // tunnel, intercept, forward, login, blocked
	Host    string    `json:"host"`
	Port    int       `json:"port"`
	Method  string    `json:"method,omitempty"`
	Path    string    `json:"path,omitempty"`
	Rule    string    `json:"rule,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	Agent   string    `json:"agent,omitempty"`
	Secrets []string  `json:"secrets,omitempty"` // names of secrets put in, never values
	// Login is the agent whose login a token endpoint's reply held (a login event): saved on the
	// host, the VM given placeholders. Never a value.
	Login   string `json:"login,omitempty"`
	Refused bool   `json:"refused,omitempty"` // blocked whatever the allowlist says: no rule allows it, or a rule does and its name didn't resolve
	// Quiet is a block of a host a built-in policy marks quiet (rule.quiet), such as a tool's
	// telemetry: the VM gets no notice of it and no command to allow it.
	Quiet bool `json:"quiet,omitempty"`
	// The company proxy it went through (Config.Upstream), as host:port: never its credentials.
	Upstream string `json:"upstream,omitempty"`
	// The VM a link's connection went to (devvm _links's events, Host the link's name): never the proxy's.
	Target vmname.VM `json:"target,omitempty"`
	// Via is how the connection reached the proxy when it isn't a client's own proxy request: ViaDNS
	// for a tool that skipped the proxy settings, which the VM's names sent to the proxy
	// (transparent.go).
	Via string `json:"via,omitempty"`
}

// A block and its number (the first is 1), for /blocked/new.
type numbered struct {
	n int
	e Event
}

// events is a proxy's event log (Config.Log, else IO.Stdout) and the blocks it keeps for
// /blocked, all under its lock.
type events struct {
	vm     vmname.VM // Config.VM: every event's
	mu     sync.Mutex
	out    io.Writer
	recent []numbered // the last blocks, for /blocked
	blocks int        // blocks so far
}

// maxHeaderBytes bounds the headers of a request to the proxy: 64 KiB, many times a real client's,
// so the VM can't make it hold a megabyte for each.
const maxHeaderBytes = 64 << 10

// eventFieldMax bounds what the VM chose that an event records, its request's path and User-Agent,
// so a VM can't fill the log with a few requests.
const eventFieldMax = 512

// capField is s cut to eventFieldMax bytes, at a rune's start.
func capField(s string) string {
	if len(s) <= eventFieldMax {
		return s
	}
	i := eventFieldMax
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

// record writes e to the log, as the VM's, now, its path and User-Agent capped (capField), and
// keeps it among the recent blocks when it's one. A block whose client went away while its name
// resolved (reasonClientLeft) is none, so it's dropped.
func (ev *events) record(e Event) {
	if e.Event == "blocked" && e.Reason == reasonClientLeft {
		return
	}
	e.Time, e.VM = time.Now().UTC().Format(time.RFC3339), ev.vm
	e.Path, e.Agent = capField(e.Path), capField(e.Agent)
	b, _ := json.Marshal(e)
	ev.mu.Lock()
	defer ev.mu.Unlock()
	fmt.Fprintln(ev.out, string(b))
	// A quiet block (Event.Quiet) is in the log alone: the VM's prompt and devvm-why never see it.
	if e.Event == "blocked" && !e.Quiet {
		ev.blocks++
		ev.recent = append(ev.recent, numbered{ev.blocks, e})
		if len(ev.recent) > 50 {
			ev.recent = ev.recent[len(ev.recent)-50:]
		}
	}
}

// blocked is a copy of the recent blocks, and how many blocks there have been, for /blocked and
// /blocked/new.
func (ev *events) blocked() ([]numbered, int) {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	return slices.Clone(ev.recent), ev.blocks
}

// newBlocks answers /blocked/new?after=N for the VM's prompt: the number of blocks so far on the first
// line, then the blocks after the Nth, each rule once, and the command that allows them. No N (a new
// shell) means none; an N past the count means the proxy restarted, so every block since counts.
func newBlocks(rs []numbered, count int, after string) string {
	var b strings.Builder
	fmt.Fprintln(&b, count)
	n, err := strconv.Atoi(after)
	if err != nil {
		return b.String()
	}
	if n > count {
		n = 0
	}
	var rules []string
	seen := map[string]bool{}
	for _, r := range rs {
		if r.n <= n {
			continue
		}
		if r.e.Refused {
			fmt.Fprintf(&b, "devvm: refused %s %s%s (%s)%s\n", r.e.Method, r.e.Host, r.e.Path, r.e.Reason, viaSuffix(r.e))
			continue
		}
		rule := ruleFor(r.e.Host, r.e.Port)
		if seen[rule] {
			continue
		}
		seen[rule] = true
		rules = append(rules, rule)
		fmt.Fprintf(&b, "devvm: blocked %s:%d (%s)%s\n", r.e.Host, r.e.Port, r.e.Reason, viaSuffix(r.e))
	}
	if len(rules) > 0 {
		fmt.Fprintf(&b, "To allow, run this on the host:\ndevvm network allow %s\n", strings.Join(rules, " "))
	}
	return b.String()
}

// --- destinations ---

// hostAddrs is the host's own addresses, read again every 30 seconds: they change (a new network,
// IPv6 temporary addresses). A read that fails, or finds none, keeps the last good one, as the
// floor refuses none of the host's addresses without them.
type hostAddrs struct {
	mu    sync.Mutex
	addrs map[netip.Addr]bool
	at    time.Time
	// read reads the host's addresses: net.InterfaceAddrs, which tests replace.
	read func() ([]net.Addr, error)
}

func (h *hostAddrs) load() { _ = h.check() }

// check reads the host's addresses now, as load does, and returns an error when the read fails or
// finds none: the child's check once it's confined, as a confinement that refused the read would
// leave the floor without them.
func (h *hostAddrs) check() error {
	read := h.read
	if read == nil {
		read = net.InterfaceAddrs
	}
	addrs, err := read()
	own := map[netip.Addr]bool{}
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			own[p.Addr().Unmap()] = true
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.at = time.Now()
	if err == nil && len(own) > 0 || h.addrs == nil {
		h.addrs = own
	}
	switch {
	case err != nil:
		return fmt.Errorf("this machine's own addresses can't be read: %w", err)
	case len(own) == 0:
		return errors.New("this machine's own addresses can't be read")
	}
	return nil
}

// own is the host's addresses, read again when they're older than 30 seconds. load replaces the map
// whole, so the one returned never changes.
func (h *hostAddrs) own() map[netip.Addr]bool {
	h.mu.Lock()
	stale := time.Since(h.at) > 30*time.Second
	h.mu.Unlock()
	if stale {
		h.load()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.addrs
}

// Ranges that aren't the public internet beyond what netip's predicates cover: CGNAT, "this network",
// IETF protocol assignments, IPv4's documentation ranges, the old 6to4 relays' anycast range,
// benchmarking, reserved, local-use NAT64, IPv4-compatible IPv6 (::a.b.c.d, deprecated),
// IPv4-translated IPv6 (::ffff:0:a.b.c.d), site-local IPv6 (deprecated, still routed by some
// systems), Teredo, IPv6's documentation (both), discard-only and benchmarking ranges, ORCHID (v1
// and v2) and SRv6's SIDs.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("::/96"), netip.MustParsePrefix("::ffff:0:0:0/96"), netip.MustParsePrefix("fec0::/10"),
	netip.MustParsePrefix("2001::/32"), netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("100::/64"), netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("2001:10::/28"), netip.MustParsePrefix("2001:20::/28"), netip.MustParsePrefix("5f00::/16"),
}

// withIPv4 is the IPv6 ranges that carry an IPv4 address, which an address in them is judged by:
// NAT64's (64:ff9b::a.b.c.d, on IPv6-only networks), in its last 4 bytes, and 6to4's
// (2002:aabb:ccdd::/48, the site behind a.b.c.d), after its first 2.
var withIPv4 = []struct {
	prefix netip.Prefix
	at     int // the IPv4 address's first byte
	// site is a 6to4 site's prefix length, 0 for NAT64. A 6to4 site is reached through relays anyone
	// may run, not this network's own translator, so an allow for its IPv4 address doesn't cover it
	// (rule.matchAddr), and this machine's own one is its LAN's (hostAddrs.internal).
	site int
}{{netip.MustParsePrefix("64:ff9b::/96"), 12, 0}, {netip.MustParsePrefix("2002::/16"), 2, 48}}

// embeddedIPv4: the IPv4 address in a NAT64 or 6to4 address (withIPv4), and its site's prefix
// length (withIPv4's site).
func embeddedIPv4(a netip.Addr) (netip.Addr, int, bool) {
	for _, w := range withIPv4 {
		if w.prefix.Contains(a) {
			b := a.As16()
			return netip.AddrFrom4([4]byte(b[w.at : w.at+4])), w.site, true
		}
	}
	return netip.Addr{}, 0, false
}

// internal: addresses a VM must not reach without an explicit rule: the host itself (h) and its
// networks. A NAT64 or 6to4 address is judged by the IPv4 address in it (embeddedIPv4), and the
// 6to4 site of one of the host's own addresses is the host's network.
func (h *hostAddrs) internal(a netip.Addr) bool {
	a = a.Unmap()
	own := h.own()
	if own[a] {
		return true
	}
	if v4, site, ok := embeddedIPv4(a); ok {
		if p, err := a.Prefix(site); err == nil && site > 0 {
			for o := range own {
				if p.Contains(o) {
					return true
				}
			}
		}
		return h.internal(v4)
	}
	return !Public(a)
}

// Public reports whether a is an address of the public internet: none of the ranges the floor
// refuses (loopback, private, link-local, multicast and the rest of notPublic), a NAT64 or 6to4
// address judged by the IPv4 address in it, and never an address with an IPv6 zone. This machine's
// own public addresses are the floor's too (hostAddrs), which Public doesn't know. devvm network
// lock leaves out what isn't.
func Public(a netip.Addr) bool {
	if a.Zone() != "" { // a zone scopes an address to one link, and no prefix contains it
		return false
	}
	a = a.Unmap()
	if v4, _, ok := embeddedIPv4(a); ok {
		a = v4
	}
	for _, p := range notPublic {
		if p.Contains(a) {
			return false
		}
	}
	return !a.IsLoopback() && !a.IsPrivate() && !a.IsLinkLocalUnicast() && !a.IsLinkLocalMulticast() &&
		!a.IsMulticast() && !a.IsUnspecified() && !a.IsInterfaceLocalMulticast()
}

// egress decides where a connection may go, and makes it: the policy, the floor of internal
// addresses (the host's own among them), and the company proxy.
type egress struct {
	pol *policy
	own *hostAddrs
	up  upstreams
	log *log.Logger // the proxy's own log: why a name didn't resolve
	// lookup resolves a name, absolute (lookupName): net.DefaultResolver.LookupNetIP, which tests
	// replace.
	lookup func(ctx context.Context, network, host string) ([]netip.Addr, error)
	// connect connects to an address the policy allowed (dial): a net.Dialer's, which tests
	// replace with one in memory.
	connect func(ctx context.Context, network, address string) (net.Conn, error)

	abandons perMinute // the lookups abandoned, abandonedLogMax of them logged a minute (abandoned)
}

// The reasons the VM gets when a name doesn't resolve or a connection fails. The error itself goes
// to the proxy's own log alone: the resolver's can name the host's DNS server, and the company
// proxy's its address. reasonClientLeft is a lookup that ended because the client went away, which
// is no block (events.record drops it) but goes in the proxy's own log (abandoned). A name's rule
// allows it already, so these blocks are Refused: no allow command would help.
const (
	reasonNotFound      = "this machine's DNS has no address for it"
	reasonShortName     = "this machine's DNS has no address for it, and names resolve without its search domain; use the full name, such as jenkins.corp.example.com"
	reasonDNSTimeout    = "this machine's DNS didn't answer in time; see proxy.log on the host"
	reasonUnresolvable  = "can't resolve it; see proxy.log on the host"
	reasonConnectFailed = "connect failed; see proxy.log on the host"
	reasonClientLeft    = "the client went away while its name resolved"
)

// abandonedLogMax is how many abandoned lookups the proxy's own log names a minute; abandonedCapped
// is its line once it stops.
const (
	abandonedLogMax = 20
	abandonedCapped = "more lookups whose client went away this minute aren't logged"
)

// abandoned logs a lookup of host:port whose client went away: no block, but a lookup the VM made,
// which can carry data out in the name, so the proxy's own log names it, at most abandonedLogMax a
// minute.
func (e *egress) abandoned(host string, port int) {
	switch log, capped := e.abandons.next(time.Now(), abandonedLogMax); {
	case log:
		e.log.Printf("%s:%d: %s", host, port, reasonClientLeft)
	case capped:
		e.log.Printf("%s", abandonedCapped)
	}
}

// lookupName resolves host to its addresses, of both families, asking once more after a temporary
// failure (a timeout, or a DNS server that failed to answer) while ctx lasts. host, a name in
// NormHost's form, is looked up absolute, with its trailing dot back: the host's DNS search domain
// (macOS's network settings, resolv.conf's search) would otherwise try api as api.corp.example,
// a name the policy never judged, which a deny of it never stopped.
func (e *egress) lookupName(ctx context.Context, host string) ([]netip.Addr, error) {
	abs := host + "."
	ips, err := e.lookup(ctx, "ip", abs)
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsTemporary && !dnsErr.IsNotFound && ctx.Err() == nil {
		ips, err = e.lookup(ctx, "ip", abs)
	}
	return ips, err
}

// unresolvedReason is the reason the VM gets for err, host's lookup's error. A name without a dot
// that has no address gets reasonShortName: the proxy looks it up as it's written (lookupName), so
// a tool that counted on this machine's search domain is told to name the host in full.
func unresolvedReason(host string, err error) string {
	var dnsErr *net.DNSError
	switch {
	case errors.As(err, &dnsErr) && dnsErr.IsNotFound && !strings.Contains(host, "."):
		return reasonShortName
	case errors.As(err, &dnsErr) && dnsErr.IsNotFound:
		return reasonNotFound
	case errors.As(err, &dnsErr) && dnsErr.IsTimeout:
		return reasonDNSTimeout
	}
	return reasonUnresolvable
}

var errFloor = errors.New("resolves to an internal address")

// resolve host to the addresses that may be dialed for port. Callers dial these, not the name, so
// a second DNS answer can't swap in an internal address.
func (e *egress) resolve(ctx context.Context, host string, port int) ([]netip.Addr, error) {
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		addrs = []netip.Addr{a.Unmap()}
	} else {
		ips, err := e.lookupName(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, a := range ips {
			addrs = append(addrs, a.Unmap())
		}
	}
	var ok []netip.Addr
	for _, a := range addrs {
		if e.addrOK(a, port) {
			ok = append(ok, a)
		}
	}
	if len(ok) == 0 {
		return nil, errFloor
	}
	return ok, nil
}

// addrOK is the floor's check of a, an address to dial on port: no deny names it, and it's
// neither internal nor this machine's own, or a rule names it (or the VM is open). The child
// checks each address it resolves with it, and the broker each one it connects to for the child.
func (e *egress) addrOK(a netip.Addr, port int) bool {
	return !e.pol.addrDenied(a, port) && (!e.own.internal(a) || e.pol.addrAllowed(a, port))
}

func (e *egress) dial(ctx context.Context, host string, port int) (net.Conn, error) {
	addrs, err := e.resolve(ctx, host, port)
	if err != nil {
		return nil, err
	}
	if port < 1 || port > 65535 { // the policy allows none of these; never dial one wrapped around
		return nil, fmt.Errorf("port %d", port)
	}
	return e.race(ctx, interleave(addrs), uint16(port))
}

// dialStagger is how long a connection attempt has before the next address's starts alongside it
// (RFC 8305's Happy Eyeballs), so an address that never answers costs this, not dialWait.
const dialStagger = 250 * time.Millisecond

// race connects to the first of addrs that answers: each attempt starts dialStagger after the last,
// or at once when the last failed, and none starts once ctx has ended. The rest are cancelled, and
// race waits for each, closing any that connected meanwhile, so none outlives it. When none
// connects, the error is the first address's, as Go's dialer reports.
func (e *egress) race(ctx context.Context, addrs []netip.Addr, port uint16) (net.Conn, error) {
	if len(addrs) == 0 {
		return nil, errors.New("no address to connect to")
	}
	ctx, cancel := context.WithCancel(ctx)
	results := make(chan net.Conn, len(addrs))
	errs := make([]error, len(addrs))
	stagger := time.NewTimer(dialStagger)
	defer stagger.Stop()
	next, pending := 0, 0
	more := func() bool { return next < len(addrs) && ctx.Err() == nil }
	start := func() {
		i := next
		next, pending = next+1, pending+1
		stagger.Reset(dialStagger)
		go func() {
			c, err := e.connect(ctx, "tcp", netip.AddrPortFrom(addrs[i], port).String())
			errs[i] = err
			results <- c
		}()
	}
	start()
	var won net.Conn
	for won == nil && pending > 0 {
		var tick <-chan time.Time
		if more() {
			tick = stagger.C
		}
		select {
		case won = <-results:
			pending--
			if won == nil && more() {
				start()
			}
		case <-tick:
			start()
		}
	}
	cancel()
	for ; pending > 0; pending-- {
		if c := <-results; c != nil {
			_ = c.Close()
		}
	}
	if won != nil {
		return won, nil
	}
	return nil, errs[0]
}

// interleave is addrs, in the resolver's order, alternating between the first address's family and
// the other, so a family whose addresses never answer delays the other by one dialStagger at most.
func interleave(addrs []netip.Addr) []netip.Addr {
	var first, other []netip.Addr
	for _, a := range addrs {
		if a.Is4() == addrs[0].Is4() {
			first = append(first, a)
		} else {
			other = append(other, a)
		}
	}
	out := make([]netip.Addr, 0, len(addrs))
	for i := range max(len(first), len(other)) {
		if i < len(first) {
			out = append(out, first[i])
		}
		if i < len(other) {
			out = append(out, other[i])
		}
	}
	return out
}

// --- the proxy ---

// block records e as a block and answers the request with blockPage.
func (s *server) block(w http.ResponseWriter, e Event) {
	e = s.blocked(e)
	s.events.record(e)
	blockPage(w, e)
}

// blocked is e, a block, marked so, and marked quiet when it's blocked only because no rule allows
// it (notAllowed) and a built-in policy marks its host quiet with no rule covering it
// (policy.quiet): never a block for another reason, such as its address or a failed connection.
func (s *server) blocked(e Event) Event {
	e.Event = "blocked"
	e.Quiet = !e.Refused && e.Reason == notAllowed && s.egress != nil && s.egress.pol.quiet(e.Host, e.Port)
	return e
}

// blockPage answers a request that e, a block, refused: 403, with the reason and, unless no rule
// would lift it (Refused) or devvm leaves the host out on purpose (Quiet), the command that allows
// it on the host. The transparent path's TLS page writes it too.
func blockPage(w http.ResponseWriter, e Event) {
	w.Header().Set("X-Devvm-Blocked", e.Host)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	switch {
	case e.Refused: // no rule would allow it: no allow command
		fmt.Fprintf(w, "devvm: %s:%d is refused (%s).\n", e.Host, e.Port, e.Reason)
		return
	case e.Quiet:
		fmt.Fprintf(w, "devvm: %s:%d is blocked (%s): devvm leaves it out on purpose.\n", e.Host, e.Port, e.Reason)
		return
	}
	fmt.Fprintf(w, "devvm: %s:%d is blocked (%s). Allow it on the host with: devvm network allow %s\n",
		e.Host, e.Port, e.Reason, ruleFor(e.Host, e.Port))
}

func ruleFor(host string, port int) string {
	if port == 443 || port == 80 {
		return host
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// AllowRule is the rule that allows host:port, for a devvm network allow
// command; false for a host the policy doesn't take, which a logged event
// can't have, or a log that was edited.
func AllowRule(host string, port int) (string, bool) {
	if !HostOK(host) || port < 1 || port > 65535 {
		return "", false
	}
	return ruleFor(host, port), true
}

// check runs the policy and the floor; on success it returns the rule that allowed host:port. plain
// is a plain HTTP request, which goes through HTTP_PROXY's upstream rather than HTTPS_PROXY's.
func (e *egress) check(ctx context.Context, host string, port int, plain bool) (string, string) {
	rule, why, _ := e.checkRefused(ctx, host, port, plain)
	return rule, why
}

// checkRefused is check, and whether a refusal is one no allow rule would lift (a broken deny's, or
// an allowed name's that didn't resolve), which its event marks Refused.
func (e *egress) checkRefused(ctx context.Context, host string, port int, plain bool) (string, string, bool) {
	rule, why, refused, _ := e.checkHost(ctx, host, port, plain)
	return rule, why, refused
}

// checkHost is checkRefused, and the rules that cover host:port, read once, so the caller asks
// them whether its requests are judged one by one from the same read as the verdict.
func (e *egress) checkHost(ctx context.Context, host string, port int, plain bool) (string, string, bool, hostRules) {
	hr := e.pol.rulesFor(host, port)
	ok, rule, refused := hr.verdict() // rule: the allowing rule, or why not
	if !ok {
		return "", rule, refused, hr
	}
	if why, refused := e.floorCheck(ctx, host, port, plain); why != "" {
		return "", why, refused, hr
	}
	return rule, "", false, hr
}

// floorCheck is check past the rules for an allowed host: the address floor, or the company
// proxy's. It returns why not, or "", and whether no allow rule would lift it: a name that didn't
// resolve, which a rule allows already, so its block suggests no devvm network allow command.
func (e *egress) floorCheck(ctx context.Context, host string, port int, plain bool) (string, bool) {
	floor := func() error { _, err := e.resolve(ctx, host, port); return err }
	if e.up.route(host, port, plain) != nil {
		floor = func() error { return e.floorUpstream(ctx, host, port) }
	}
	err := floor()
	switch {
	case err == nil:
		return "", false
	case errors.Is(err, errFloor):
		return "it " + err.Error() + "; allow the address itself to reach it", false
	case errors.Is(err, errUnresolved):
		return err.Error(), false
	case ctx.Err() != nil:
		e.abandoned(host, port)
		return reasonClientLeft, false
	default:
		e.log.Printf("%s:%d: can't resolve it: %v", host, port, err)
		return unresolvedReason(host, err), true
	}
}

func (s *server) handleConnect(w http.ResponseWriter, r *http.Request) {
	host, port := splitHostPort(r.Host, 443)
	if !HostOK(host) {
		http.Error(w, "devvm proxy: not a host name", http.StatusBadRequest)
		return
	}
	// The reserved target names its port: it's the port the connection is judged and dialed on.
	if host == TransparentHost && !explicitPort(r.Host) {
		http.Error(w, "devvm proxy: "+TransparentHost+" needs a port from 1 to 65535", http.StatusBadRequest)
		return
	}
	select {
	case s.connects <- struct{}{}:
		defer func() { <-s.connects; s.connectsFull.Store(false) }()
	default:
		s.refuseConnect(w, host, port)
		return
	}
	// A tool that skipped the proxy settings, sent here by the VM's names (transparent.go): its host
	// is in its first bytes. Before anything else, so no link, rule or company proxy sees the name.
	if host == TransparentHost {
		s.transparent.serve(r.Context(), w, port)
		return
	}
	e := Event{Host: host, Port: port, Method: "CONNECT", Agent: r.UserAgent()}
	if why := reservedRefusal(host); why != "" {
		e.Reason, e.Refused = why, true
		s.block(w, e)
		return
	}
	rt := s.routeFor(r.Context(), host, port, e)
	switch rt.kind {
	case routeLink:
		s.links.connect(w, r, host, port, rt.link)
	case routeNotLink:
		s.links.refuse(w, rt.e)
	case routeBlocked:
		s.block(w, rt.e)
	case routeCAEnded:
		s.caEndedRefusal(w, rt.e)
	case routeIntercept:
		client, err := hijack(w)
		if err != nil {
			return
		}
		s.intercept(r.Context(), client, host, port, rt.e)
	case routeTunnel:
		s.tunnel(w, r, host, port, rt.e)
	}
}

// routeKind is what a connection to a host and port gets (routeFor).
type routeKind int

const (
	routeTunnel    routeKind = iota // carried as it is (tunnel, carry)
	routeIntercept                  // decrypted to put a secret in or capture a login (intercept)
	routeLink                       // one of the VM's links: its socket (links.go)
	routeNotLink                    // a name under the links' domain that's none of them: refused
	routeBlocked                    // refused by the policy or the floor, its reason in e
	routeCAEnded                    // to be intercepted, but the CA has ended: refused
)

// route is a connection's routeKind, its link for routeLink, and its event, with the rule and the
// company proxy that allowed it, or why not.
type route struct {
	kind routeKind
	link LinkEntry
	e    Event
}

// routeFor is what a connection to host:port gets, e its event so far, in the order every one is
// judged, CONNECT's and the transparent path's alike: one of the VM's links (links.find), a name
// under the links' domain that's none of them, the policy and the floor (egress.checkHost), the
// company proxy's name for the event (upstreams.route), a host whose rules narrow it by method or
// path refused when it can't be decrypted, then interception for such a host, a bound host or a
// token endpoint's on an intercept port (captures.has, secrets.forHost), refused once the CA has
// ended (ca.ended).
func (s *server) routeFor(ctx context.Context, host string, port int, e Event) route {
	if l, ok := s.links.find(host, port); ok {
		return route{kind: routeLink, link: l, e: e}
	}
	if isLinkDomain(host) {
		e.Event, e.Reason, e.Refused = "blocked", reasonNotLink, true
		return route{kind: routeNotLink, e: e}
	}
	rule, why, refused, hr := s.egress.checkHost(ctx, host, port, false)
	if why != "" {
		e.Reason, e.Refused = why, refused
		return route{kind: routeBlocked, e: e}
	}
	e.Rule = rule
	if up := s.egress.up.route(host, port, false); up != nil {
		e.Upstream = up.addr
	}
	// Rules that narrow the host to some methods or paths need its requests, which only a
	// decrypted tunnel shows: one the proxy can't decrypt is refused, never tunneled unjudged.
	byRequest := hr.byRequest()
	if byRequest && (!s.interceptPorts[port] || s.ca == nil) {
		e.Reason, e.Refused = reasonNotDecrypted, true
		return route{kind: routeBlocked, e: e}
	}
	if s.interceptPorts[port] && s.ca != nil && (byRequest || s.captures.has(host) || len(s.secrets.forHost(host)) > 0) {
		if s.ca.ended(time.Now()) {
			e.Event, e.Reason, e.Refused = "blocked", caEndedReason, true
			return route{kind: routeCAEnded, e: e}
		}
		return route{kind: routeIntercept, e: e}
	}
	return route{kind: routeTunnel, e: e}
}

// explicitPort reports whether hp, a CONNECT's target, ends in a port of 1 to 65535 in digits.
func explicitPort(hp string) bool {
	_, p, err := net.SplitHostPort(hp)
	n, err2 := strconv.Atoi(p)
	return err == nil && err2 == nil && strings.Trim(p, "0123456789") == "" && n >= 1 && n <= 65535
}

// refuseConnect refuses a CONNECT past the VM's limit (connects): 503, which a client may try
// again, with the reason, logged as a refused block, as no rule would help. The proxy's own log
// says so the first time the limit is reached since a tunnel last ended, so a VM that keeps
// trying doesn't fill it.
func (s *server) refuseConnect(w http.ResponseWriter, host string, port int) {
	why := strconv.Itoa(cap(s.connects)) + " tunnels open already"
	e := Event{Event: "blocked", Host: host, Port: port, Method: "CONNECT", Refused: true, Reason: why}
	if !s.connectsFull.Swap(true) {
		s.log.Printf("%s:%d: %d tunnels open at once, the VM's limit: refusing more until one ends", host, port, cap(s.connects))
	}
	s.events.record(e)
	w.Header().Set("X-Devvm-Blocked", host)
	http.Error(w, "devvm proxy: "+net.JoinHostPort(host, strconv.Itoa(port))+" is refused: "+e.Reason, http.StatusServiceUnavailable)
}

// tunnel carries a CONNECT to host:port that the policy allows, e its event: it dials the far end
// (egress.dialOut), refusing with reasonConnectFailed when that fails, then carries the client's
// connection to it (carry).
func (s *server) tunnel(w http.ResponseWriter, r *http.Request, host string, port int, e Event) {
	up, err := s.egress.dialOut(r.Context(), host, port)
	if err != nil {
		s.log.Printf("%s:%d: connect failed: %v", host, port, err)
		e.Reason = reasonConnectFailed
		s.block(w, e)
		return
	}
	defer func() { _ = up.Close() }()
	client, err := hijack(w)
	if err != nil {
		return
	}
	defer func() { _ = client.Close() }()
	s.carry(r.Context(), client, up, host, e)
}

// carry passes client's bytes to up, the far end of an allowed connection to host, and up's to
// client, e its event. The far end's bytes go to the client at once, so a protocol whose server
// speaks first (SMTP) gets its greeting before the client sends anything. The client's go on only
// once they're checked: when they start a TLS ClientHello, it must arrive whole within helloWait,
// in one record, and its SNI must be host (which blunts domain fronting), and nothing of the
// client's reaches the far end before that. A client may wait as long as it likes before its first
// byte, as on any tunnel. Other protocols (SSH on :22, …) pass as they are.
func (s *server) carry(ctx context.Context, client bufConn, up net.Conn, host string, e Event) {
	splice(client, up, func() bool {
		if _, err := client.r.Peek(1); err != nil {
			return false
		}
		_ = client.SetReadDeadline(time.Now().Add(s.helloWait))
		first, sni, isTLS := peekClientHello(ctx, client.r)
		_ = client.SetReadDeadline(time.Time{})
		switch {
		case isTLS && first == nil: // no rule could allow it
			e.Event, e.Reason, e.Refused = "blocked", reasonHelloBroken, true
			s.events.record(e)
			return false
		case isTLS && !sniMatches(sni, NormHost(host)):
			e.Event, e.Reason = "blocked", fmt.Sprintf("TLS name %q doesn't match %s", sni, host)
			s.events.record(e)
			return false
		}
		e.Event = "tunnel"
		s.events.record(e)
		_, err := up.Write(first)
		return err == nil
	})
}

// helloTimeout is how long a tunnel's TLS ClientHello may take once its first byte is in, and a
// transparent connection's first bytes (server.helloWait): a real client sends them at once, so a VM
// that trickles them can't hold one of its tunnels' slots for long.
const helloTimeout = 10 * time.Second

// reasonHelloBroken is why a tunnel whose TLS ClientHello didn't arrive whole, in one record, in
// time, or didn't parse, is refused.
const reasonHelloBroken = "its TLS ClientHello didn't arrive whole in one record in time, or doesn't parse"

// sniMatches reports whether sni, a tunnel's TLS server name, names host, which was checked: as
// NormHost reads it, so no Unicode fold makes another name match. An address's tunnel may have
// none, and its name, if any, is the address in ASCII, letters' case aside (asciiEqualFold), with
// no trailing dot.
func sniMatches(sni string, host Host) bool {
	if _, err := netip.ParseAddr(host.String()); err == nil {
		return sni == "" || asciiEqualFold(sni, host.String())
	}
	return NormHost(sni) == host
}

// helloRecordMax bounds the TLS record peekClientHello reads: a plaintext record holds 16 KiB at
// most, which crypto/tls reads with 256 bytes to spare. A longer one isn't read, so a VM can't make
// its proxy hold 64 KiB for each of its tunnels.
const helloRecordMax = 16<<10 + 256

// peekClientHello reads the first TLS record if the stream starts with one, and returns the bytes
// read (to replay upstream), the SNI, and whether it was TLS. It looks at one byte first: only a
// TLS record starts with 0x16, so a client that sends fewer than a record header's five bytes of
// anything else isn't held. A stream whose first byte is 0x16 is TLS from then on, so a record
// header that doesn't come whole (its read fails, as at a deadline) or isn't TLS's (a version byte
// but 3), a record that's longer than helloRecordMax, one that ends before its length, or one that
// doesn't hold a whole ClientHello that parses (sniOf: one split across records), gives no bytes,
// which its callers refuse: never a stream passed on unchecked, whose ClientHello could follow
// later, or in its next record, and name another host, an address's tunnel's included, which may
// have no name.
func peekClientHello(ctx context.Context, r *bufio.Reader) ([]byte, string, bool) {
	if b, err := r.Peek(1); err != nil || b[0] != 0x16 {
		return nil, "", false
	}
	hdr, err := r.Peek(5)
	if err != nil || hdr[1] != 3 {
		return nil, "", true
	}
	n := int(hdr[3])<<8 | int(hdr[4])
	if 5+n > helloRecordMax {
		return nil, "", true
	}
	rec := make([]byte, 5+n)
	if _, err := io.ReadFull(r, rec); err != nil {
		return nil, "", true
	}
	sni, parsed := sniOf(ctx, rec)
	if !parsed {
		return nil, "", true
	}
	return rec, sni, true
}

// handleHTTP serves absolute-form requests (plain HTTP, or "GET https://…" from clients like
// busybox wget) and the reserved http://devvm.proxy/ endpoints.
func (s *server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Host == "" {
		http.Error(w, "devvm proxy: not a proxy request", http.StatusBadRequest)
		return
	}
	scheme := "http"
	if r.URL.Scheme == "https" {
		scheme = "https"
	}
	def := 80
	if scheme == "https" {
		def = 443
	}
	host, port := splitHostPort(r.URL.Host, def)
	if !HostOK(host) {
		http.Error(w, "devvm proxy: not a host name", http.StatusBadRequest)
		return
	}
	if host == ProxyDomain {
		s.serveReserved(w, r)
		return
	}
	e := Event{Host: host, Port: port, Method: r.Method, Path: r.URL.Path, Agent: r.UserAgent(), Via: viaOf(r.Context())}
	if why := reservedRefusal(host); why != "" {
		e.Reason, e.Refused = why, true
		s.block(w, e)
		return
	}
	// One of the VM's links: its socket, before any rule (links.go). HTTPS to a link goes through
	// CONNECT, so its TLS stays the client's: the proxy makes none of its own to a link.
	if l, ok := s.links.find(host, port); ok {
		if scheme == "https" {
			http.Error(w, "devvm proxy: reach a link over HTTPS through CONNECT", http.StatusBadRequest)
			return
		}
		s.links.forward(w, r, host, port, l)
		return
	}
	if isLinkDomain(host) {
		s.links.refuse(w, e)
		return
	}
	if _, why, refused := s.egress.checkRefused(r.Context(), host, port, scheme == "http"); why != "" {
		e.Reason, e.Refused = why, refused
		s.block(w, e)
		return
	}
	r, ok := s.judgeRequest(w, r, host, port)
	if !ok {
		return
	}
	release, ok := s.requests.take(w)
	if !ok {
		return
	}
	defer release()
	fwd, done := s.forwarder(scheme, r.URL.Host, host, port) //nolint:contextcheck // its Rewrite takes each request's own context (pr.In), which contextcheck can't follow
	defer done()
	hw := &heardWriter{ResponseWriter: w}
	ctx, cancel := whileHeard(r.Context(), hw, s.goneWait)
	defer cancel()
	fwd.ServeHTTP(hw, r.WithContext(ctx)) //nolint:contextcheck // derived from the request's context by whileHeard, its values kept; contextcheck doesn't count WithoutCancel as deriving one
}

// goneWait is how long a plain-HTTP request goes on once its client has stopped sending, with
// nothing passed on to it (whileHeard).
const goneWait = time.Minute

// whileHeard is ctx, a plain-HTTP request's, to forward it with: its values, but not its end, as
// some clients half-close after sending, which ends it as a client that went away would. It ends
// once ctx has ended and w has passed nothing on for wait since, so a client that half-closed still
// gets an answer that keeps coming, and one that went away, whose next write would fail, frees
// what its request holds, an upstream that never answers included. cancel ends it.
func whileHeard(ctx context.Context, w *heardWriter, wait time.Duration) (context.Context, context.CancelFunc) {
	heard, cancel := context.WithCancel(context.WithoutCancel(ctx))
	go func() {
		select {
		case <-heard.Done():
			return
		case <-ctx.Done():
		}
		since := time.Now()
		t := time.NewTimer(wait)
		defer t.Stop()
		for {
			select {
			case <-heard.Done():
				return
			case <-t.C:
			}
			if last := time.Unix(0, w.last.Load()); last.After(since) {
				since = last
			}
			if left := wait - time.Since(since); left > 0 {
				t.Reset(left)
				continue
			}
			cancel()
			return
		}
	}()
	return heard, cancel
}

// heardWriter is a plain-HTTP request's ResponseWriter, which keeps when it last passed anything on
// (whileHeard) and, by not having CloseNotify, keeps the reverse proxy from ending the request when
// the client only half-closes.
type heardWriter struct {
	http.ResponseWriter
	last atomic.Int64 // when it last wrote, in Unix nanoseconds
}

func (w *heardWriter) WriteHeader(code int) {
	w.last.Store(time.Now().UnixNano())
	w.ResponseWriter.WriteHeader(code)
}

func (w *heardWriter) Write(b []byte) (int, error) {
	w.last.Store(time.Now().UnixNano())
	return w.ResponseWriter.Write(b)
}

func (w *heardWriter) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

// Unwrap is the ResponseWriter it wraps, which the reverse proxy takes a WebSocket's connection
// from (http.ResponseController's Hijack).
func (w *heardWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// nothingBlocked is devvm-why's answer when the proxy blocked nothing: a
// connection refused, or a DNS error, then comes from a tool that skipped
// the proxy where devvm can't send it there.
const nothingBlocked = "devvm: nothing blocked recently\n" +
	"A connection refused for a host the tier allows, or a DNS error, means the tool skipped the proxy on a port or in a way devvm can't send to it: turn on its own proxy setting, or give it $HTTPS_PROXY.\n" +
	"https://devvm.dev/docs/using/troubleshooting/#a-tool-that-skips-the-proxy-fails\n"

// viaNote is what /blocked adds to a block of a tool that skipped the proxy settings (ViaDNS).
const viaNote = " (without proxy settings)"

// viaSuffix is viaNote for e when it came that way, else "".
func viaSuffix(e Event) string {
	if e.Via == ViaDNS {
		return viaNote
	}
	return ""
}

func (s *server) serveReserved(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/nix/") {
		s.nix.serve(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	switch r.URL.Path {
	case "/blocked":
		rs, _ := s.events.blocked()
		if len(rs) == 0 {
			fmt.Fprint(w, nothingBlocked)
			return
		}
		var b bytes.Buffer
		for _, r := range rs {
			e := r.e
			if e.Refused {
				fmt.Fprintf(&b, "%s  %s %s%s  refused: %s%s\n", e.Time, e.Method, e.Host, e.Path, e.Reason, viaSuffix(e))
				continue
			}
			fmt.Fprintf(&b, "%s  %s:%d  %s%s\n    allow on the host: devvm network allow %s\n", e.Time, e.Host, e.Port, e.Reason, viaSuffix(e), ruleFor(e.Host, e.Port))
		}
		_, _ = w.Write(b.Bytes())
	case "/transparent/ports":
		for _, p := range s.transparent.ports() {
			fmt.Fprintln(w, p)
		}
	case "/blocked/new":
		rs, count := s.events.blocked()
		fmt.Fprint(w, newBlocks(rs, count, r.URL.Query().Get("after")))
	case "/ca.pem":
		if p := s.ca.pem(); p != nil {
			_, _ = w.Write(p)
			return
		}
		http.Error(w, "devvm proxy: no CA", http.StatusNotFound)
	default:
		http.Error(w, "devvm proxy: unknown endpoint", http.StatusNotFound)
	}
}

func (s *server) handler(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		// Closed after it: whatever lacks the password gets no connection kept open for more.
		w.Header().Set("Connection", "close")
		w.Header().Set("Proxy-Authenticate", `Basic realm="devvm"`)
		http.Error(w, "devvm proxy: this proxy belongs to another VM", http.StatusProxyAuthRequired)
		return
	}
	// The connection counts toward the VM's room from its first request with the password.
	if c, ok := r.Context().Value(connKey{}).(net.Conn); ok && !s.conns.admit(c) {
		w.Header().Set("Connection", "close")
		http.Error(w, "devvm proxy: "+strconv.Itoa(s.conns.max)+" connections open already; try again", http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodConnect {
		s.handleConnect(w, r)
		return
	}
	s.handleHTTP(w, r)
}

// httpServer is the HTTP server that serves s, its handlers counted by its conns, as the child serves it
// and the tests do: a request's headers get 30 seconds and maxHeaderBytes, and a connection
// idleTimeout between requests. Nothing bounds a request's whole time, so an upload, a download or
// a stream takes as long as it does. Its errors, a handler's panic among them, go to s's own log,
// held to its limit (rotating), not to the process's stderr, outside it.
func httpServer(s *server) *http.Server {
	return &http.Server{
		Handler:           s.conns.handle(s.handler),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          s.log,
		// Each request knows its connection, which its first request with the password admits.
		ConnContext: func(ctx context.Context, c net.Conn) context.Context { return context.WithValue(ctx, connKey{}, c) },
	}
}

// idleTimeout is how long a connection to the proxy, or an intercepted tunnel's or a transparent
// connection's HTTP, waits for its next request before it's closed: longer than any client keeps
// one idle (Chrome's 5 minutes).
const idleTimeout = 10 * time.Minute
