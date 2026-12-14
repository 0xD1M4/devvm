package proxy

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devvmhq/devvm/internal/memnet"
)

// raceConn is a connection race made, with the address it connected to.
type raceConn struct {
	*memnet.Conn
	addr string
}

// raceNet is a network where each address behaves as its name in the test says: dead never answers
// until its attempt is cancelled or dialWait passes, refused fails at once, late connects after
// 400 ms whatever happens to its attempt, and the rest connect at once. Each failure but a
// cancelled attempt's starts with its address.
type raceNet struct {
	mu     sync.Mutex
	tried  []string
	closed []string
}

const (
	deadSix1    = "2001:db8::1"
	deadSix2    = "2001:db8::2"
	lateSix     = "2001:db8::3"
	refusedFour = "192.0.2.9"
	goodFour    = "192.0.2.1"
	goodSix     = "2001:db8::4"
)

func (n *raceNet) connect(ctx context.Context, _, address string) (net.Conn, error) {
	ap := netip.MustParseAddrPort(address)
	a := ap.Addr().String()
	n.mu.Lock()
	n.tried = append(n.tried, a)
	n.mu.Unlock()
	switch a {
	case deadSix1, deadSix2:
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(dialWait):
			return nil, fmt.Errorf("%s: i/o timeout", a)
		}
	case refusedFour:
		return nil, fmt.Errorf("%s: connection refused", a)
	case lateSix:
		time.Sleep(400 * time.Millisecond)
	}
	c, peer := memnet.Pipe()
	go func() {
		_, _ = peer.Read(make([]byte, 1))
		n.mu.Lock()
		n.closed = append(n.closed, a)
		n.mu.Unlock()
	}()
	return &raceConn{Conn: c, addr: a}, nil
}

// The proxy races a host's addresses, as RFC 8305 has it: one that never answers costs dialStagger,
// not dialWait, and one that fails lets the next start at once, in interleave's order. Every other
// attempt ends with race, one that connected meanwhile closed, and none starts once the caller has
// given up. When none connects, the error is the first address's.
func TestRace(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		addrs  []string
		want   string // the address connected to, or "" for none
		took   time.Duration
		tried  []string      // in the order race started them
		giveUp time.Duration // when the caller gives up, or 0 for never
	}{
		{"dead IPv6 first", []string{deadSix1, deadSix2, goodFour}, goodFour, dialStagger, []string{deadSix1, goodFour}, 0},
		{"refused fails over at once", []string{refusedFour, goodFour}, goodFour, 0, []string{refusedFour, goodFour}, 0},
		{"one family dead", []string{deadSix1, deadSix2, refusedFour, goodFour}, goodFour, 2 * dialStagger, []string{deadSix1, refusedFour, deadSix2, goodFour}, 0},
		{"first answers", []string{goodSix, goodFour}, goodSix, 0, []string{goodSix}, 0},
		{"a late one is closed", []string{lateSix, goodFour}, goodFour, 400 * time.Millisecond, []string{lateSix, goodFour}, 0},
		{"all dead", []string{deadSix1, deadSix2}, "", dialStagger + dialWait, []string{deadSix1, deadSix2}, 0},
		{"the caller gives up", []string{deadSix1, deadSix2, goodFour}, "", 100 * time.Millisecond, []string{deadSix1}, 100 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				n := &raceNet{}
				e := &egress{connect: n.connect}
				var addrs []netip.Addr
				for _, a := range c.addrs {
					addrs = append(addrs, netip.MustParseAddr(a))
				}
				ctx := t.Context()
				if c.giveUp > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, c.giveUp)
					defer cancel()
				}
				began := time.Now()
				conn, err := e.race(ctx, interleave(addrs), 80)
				took := time.Since(began)
				synctest.Wait()
				got := ""
				if rc, ok := conn.(*raceConn); ok && err == nil {
					got = rc.addr
					_ = rc.Close()
				}
				if got != c.want || took != c.took {
					t.Errorf("race = %q in %v, %v; want %q in %v", got, took, err, c.want, c.took)
				}
				if c.want == "" && (err == nil || c.giveUp == 0 && !strings.HasPrefix(err.Error(), c.addrs[0]+":")) {
					t.Errorf("race failed with %v, want the error of %s", err, c.addrs[0])
				}
				n.mu.Lock()
				defer n.mu.Unlock()
				if !slices.Equal(n.tried, c.tried) {
					t.Errorf("tried %v, want %v", n.tried, c.tried)
				}
				if c.addrs[0] == lateSix && !slices.Contains(n.closed, lateSix) {
					t.Errorf("the late connection wasn't closed: %v", n.closed)
				}
			})
		})
	}
}

// interleave alternates the families, the first address's first, each in the resolver's order,
// and the longer family's rest goes last.
func TestInterleave(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ in, want []string }{
		{[]string{deadSix1, deadSix2, lateSix, goodFour}, []string{deadSix1, goodFour, deadSix2, lateSix}},
		{[]string{refusedFour, goodFour, deadSix1, deadSix2}, []string{refusedFour, deadSix1, goodFour, deadSix2}},
		{[]string{deadSix1, deadSix2}, []string{deadSix1, deadSix2}},
	} {
		var in []netip.Addr
		for _, a := range c.in {
			in = append(in, netip.MustParseAddr(a))
		}
		var got []string
		for _, a := range interleave(in) {
			got = append(got, a.String())
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("interleave(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}
