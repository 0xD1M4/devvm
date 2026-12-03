package build

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/minisign/minisigntest"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
)

// The published base the tests serve: its snapshot, its serial, which
// is a time on that day, and the tests' clock, that day's noon.
const (
	pubSnapshot = "20261209T000000Z"
	pubSerial   = 20261209031700
	pubKernel   = "7.0.0-44.44"
	pubBusybox  = "1:1.37.0-6ubuntu1"
)

func pubNow() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) }

// pubSetup is a devvm on arm64, with every feature, and a server of
// published bases signed by base keys of the test's own, which it trusts.
type pubSetup struct {
	t    *testing.T
	env  *Env
	srv  *buildtest.BaseServer
	keys buildtest.BaseSigners
	// root and bundle are the keys of the root and the kernel bundle
	// devvm-basebuild builds at pubSnapshot on arm64, which a published
	// index names them by.
	root, bundle string
}

func newPubSetup(t *testing.T) *pubSetup {
	t.Helper()
	dir := t.TempDir()
	d := paths.Dirs{Data: filepath.Join(dir, "data"), Config: filepath.Join(dir, "config")}
	srv := buildtest.NewBaseServer(t)
	write(t, filepath.Join(d.TrustedCAs(), "server.pem"), string(srv.CA()))
	keys := buildtest.NewBaseSigners()
	e := &Env{
		Dirs: d, Assets: assets.FS, Arch: "arm64", Reporter: &msg.Fake{},
		BaseURL: srv.URL, BaseKeys: keys.Public(), Now: pubNow,
	}
	// The publisher's own key for the root it builds, every feature at the
	// snapshot, which devvm must work out the same from its own recipe.
	root, err := BaseBuild{e}.RootKey(pubSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	b, err := image.NewBundle(assets.FS, pubKernel, "arm64", pubSnapshot, pubBusybox)
	if err != nil {
		t.Fatal(err)
	}
	return &pubSetup{t: t, env: e, srv: srv, keys: keys, root: root, bundle: b.Key()}
}

// pubFile is a published file of role for key on arch, in tag.
func pubFile(role, key, arch, tag string) baseindex.File {
	return baseindex.File{
		Role: role, Name: baseindex.FileName(role, key, arch), Tag: tag, SHA256: strings.Repeat("a", 64), Size: 100,
		Contents: []baseindex.Inner{{Name: "inner", SHA256: strings.Repeat("b", 64), Size: 50}},
	}
}

// index is a good index of serial: this devvm's root and kernel on arm64,
// and another root on amd64.
func (s *pubSetup) index(serial uint64) baseindex.Index {
	tag := baseindex.Tag(serial)
	other, otherKernel := "abcdefabcdef", "0123456789ab"
	return baseindex.Index{
		Format: 1, Serial: serial, Expires: "2027-01-08", Snapshot: pubSnapshot,
		Roots: []baseindex.Root{
			{
				Key: s.root, Arch: "arm64", Kernel: s.bundle, Tag: "v0.2.1", Commit: strings.Repeat("c", 40),
				Files: []baseindex.File{pubFile(baseindex.RoleBase, s.root, "arm64", tag), pubFile(baseindex.RoleRecord, s.root, "arm64", tag)},
			},
			{
				Key: other, Arch: "amd64", Kernel: otherKernel, Tag: "v0.2.1", Commit: strings.Repeat("c", 40),
				Files: []baseindex.File{pubFile(baseindex.RoleBase, other, "amd64", tag), pubFile(baseindex.RoleRecord, other, "amd64", tag)},
			},
		},
		Kernels: []baseindex.Kernel{
			{
				Key: s.bundle, Arch: "arm64", PackageVersion: pubKernel, Release: "7.0.0-44-generic", Busybox: pubBusybox,
				Files: []baseindex.File{pubFile(baseindex.RoleKernel, s.bundle, "arm64", tag)},
			},
			{
				Key: otherKernel, Arch: "amd64", PackageVersion: pubKernel, Release: "7.0.0-44-generic", Busybox: pubBusybox,
				Files: []baseindex.File{pubFile(baseindex.RoleKernel, otherKernel, "amd64", tag)},
			},
		},
	}
}

// encode is i's JSON.
func (s *pubSetup) encode(i baseindex.Index) []byte {
	s.t.Helper()
	data, _ := json.Marshal(i) // strings, numbers and slices of them: it can't fail
	return data
}

// publish serves i as its own release, the latest, signed by roles (CI's
// and the co-signer's when none are given), and returns its bytes.
func (s *pubSetup) publish(i baseindex.Index, roles ...minisign.Role) []byte {
	if len(roles) == 0 {
		roles = []minisign.Role{minisign.CI, minisign.Cosign}
	}
	data := s.encode(i)
	s.serve(baseindex.Tag(i.Serial), data, s.keys.Sign(data, i.Subject(), roles...))
	return data
}

// serve serves data as tag's index, with sigs, as the latest release.
func (s *pubSetup) serve(tag string, data []byte, sigs map[string][]byte) {
	files := map[string][]byte{baseindex.Name: data}
	for name, sig := range sigs {
		files[name] = sig
	}
	s.srv.Publish(tag, files)
}

// accepted is what this machine recorded it accepted.
func (s *pubSetup) accepted() (state.Published, error) { return state.ReadPublished(s.env.Dirs) }

// The newest published base, signed by two of three base keys, in date
// and naming the root and kernel this devvm works out, is taken: its
// entry is this devvm's, and its serial, snapshot and index are recorded,
// under a status line. The same index again is taken again.
func TestNewestPublished(t *testing.T) {
	s := newPubSetup(t)
	data := s.publish(s.index(pubSerial))
	var during []string
	s.env.Reporter.(*msg.Fake).OnStatus = func(m msg.M) { during = append(during, m.ID()) }
	for range 2 {
		p, err := PublishedBases{s.env}.Newest(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if p.Root.Key != s.root || p.Root.Arch != "arm64" || p.Kernel.Key != s.bundle || p.Index.Serial != pubSerial || p.SHA256 != sumOf(string(data)) {
			t.Errorf("NewestPublished: %+v", p)
		}
		got, err := s.accepted()
		if err != nil || got.Serial != pubSerial || got.Snapshot != pubSnapshot || got.Index != sumOf(string(data)) || !got.Read.Equal(pubNow()) {
			t.Errorf("published.json: %+v, %v", got, err)
		}
	}
	if len(during) == 0 || during[0] != "base_published_finding" {
		t.Errorf("status lines: %q", during)
	}
	// Two of any three roles do; a third that doesn't check out is left
	// out; a signature that's missing (404) is none.
	for _, roles := range [][]minisign.Role{{minisign.CI, minisign.Recovery}, {minisign.Cosign, minisign.Recovery}, {minisign.CI, minisign.Cosign, minisign.Recovery}} {
		s := newPubSetup(t)
		s.publish(s.index(pubSerial), roles...)
		if _, err := (PublishedBases{s.env}).Newest(t.Context()); err != nil {
			t.Errorf("signed by %v: %v", roles, err)
		}
	}
}

// Every check refuses what it should, with the reason a fallback names:
// an index two base keys didn't sign as it is, one that isn't what its
// tag and its signatures say, one out of date by this machine's clock
// (an hour of tolerance), one older than what this machine accepted, one
// older than its pin, and one with no entry for this devvm, whose own
// root's and kernel's keys it works out. An index that fails its own
// checks leaves what was accepted as it was; one that passes them is
// recorded (recorded) before its snapshot is held to the pin and its
// entry looked for, so an older one is refused from then on.
func TestNewestPublishedRefuses(t *testing.T) {
	for _, tc := range slices.Concat(signedRefusals(), checkedRefusals()) {
		t.Run(tc.name, func(t *testing.T) {
			s := newPubSetup(t)
			tc.edit(s)
			before, beforeErr := s.accepted()
			_, err := PublishedBases{s.env}.Newest(t.Context())
			var pe *PublishedError
			if !errors.As(err, &pe) || pe.Reason != tc.want {
				t.Fatalf("NewestPublished = %v, want reason %d", err, tc.want)
			}
			after, afterErr := s.accepted()
			switch {
			case tc.recorded && (afterErr != nil || after.Serial != pubSerial || after.Snapshot != pubSnapshot):
				t.Errorf("published.json: %+v, %v, want the index's serial and snapshot", after, afterErr)
			case !tc.recorded && (after != before || (beforeErr == nil) != (afterErr == nil)):
				t.Errorf("published.json went from %+v (%v) to %+v (%v)", before, beforeErr, after, afterErr)
			}
		})
	}
}

// A refusal is a case of TestNewestPublishedRefuses: what the setup
// serves or has, the reason it's refused with, and whether the index was
// recorded first.
type refusal struct {
	name     string
	edit     func(s *pubSetup)
	want     PublishedReason
	recorded bool
}

// signedRefusals are the indexes refused by their signatures, their
// release and their form.
func signedRefusals() []refusal {
	recovery := minisign.Recovery
	return []refusal{
		{"one signature", func(s *pubSetup) { s.publish(s.index(pubSerial), minisign.CI) }, PublishedRefused, false},
		{"one key in two roles", func(s *pubSetup) {
			data := s.encode(s.index(pubSerial))
			sig := s.keys[minisign.CI].Sign(data, minisign.Base.Comment(s.index(pubSerial).Subject()))
			s.serve(baseindex.Tag(pubSerial), data, map[string][]byte{
				minisign.SigName(baseindex.Name, minisign.CI): sig, minisign.SigName(baseindex.Name, minisign.Cosign): sig,
			})
		}, PublishedRefused, false},
		{"release keys' signatures", func(s *pubSetup) {
			i := s.index(pubSerial)
			data := s.encode(i)
			sigs := map[string][]byte{}
			for _, r := range []minisign.Role{minisign.CI, minisign.Cosign} {
				sigs[minisign.SigName(baseindex.Name, r)] = minisigntest.NewKey().Sign(data, minisign.Base.Comment(i.Subject()))
			}
			s.serve(baseindex.Tag(pubSerial), data, sigs)
		}, PublishedRefused, false},
		{"a release's comment", func(s *pubSetup) {
			i := s.index(pubSerial)
			data := s.encode(i)
			sigs := map[string][]byte{}
			for _, r := range []minisign.Role{minisign.CI, minisign.Cosign} {
				sigs[minisign.SigName(baseindex.Name, r)] = s.keys[r].Sign(data, minisign.Release.Comment(i.Subject()))
			}
			s.serve(baseindex.Tag(pubSerial), data, sigs)
		}, PublishedRefused, false},
		{"a comment one field off", func(s *pubSetup) {
			i := s.index(pubSerial)
			data := s.encode(i)
			off := i
			off.Expires = "2027-01-07"
			s.serve(baseindex.Tag(pubSerial), data, s.keys.Sign(data, off.Subject(), minisign.CI, minisign.Cosign))
		}, PublishedRefused, false},
		{"signatures with two comments", func(s *pubSetup) {
			i := s.index(pubSerial)
			data := s.encode(i)
			off := i
			off.Serial++
			sigs := s.keys.Sign(data, i.Subject(), minisign.CI, minisign.Cosign)
			sigs[minisign.SigName(baseindex.Name, recovery)] = s.keys[recovery].Sign(data, minisign.Base.Comment(off.Subject()))
			s.serve(baseindex.Tag(pubSerial), data, sigs)
		}, PublishedRefused, false},
		{"bytes after a signature", func(s *pubSetup) {
			i := s.index(pubSerial)
			data := s.encode(i)
			sigs := s.keys.Sign(data, i.Subject(), minisign.CI, minisign.Cosign)
			name := minisign.SigName(baseindex.Name, minisign.Cosign)
			sigs[name] = append(sigs[name], "more\n"...)
			s.serve(baseindex.Tag(pubSerial), data, sigs)
		}, PublishedRefused, false},
		{"bytes after the index", func(s *pubSetup) {
			i := s.index(pubSerial)
			data := append(s.encode(i), " {}"...)
			s.serve(baseindex.Tag(pubSerial), data, s.keys.Sign(data, i.Subject(), minisign.CI, minisign.Cosign))
		}, PublishedRefused, false},
		{"an index changed after signing", func(s *pubSetup) {
			i := s.index(pubSerial)
			data := s.encode(i)
			sigs := s.keys.Sign(data, i.Subject(), minisign.CI, minisign.Cosign)
			s.serve(baseindex.Tag(pubSerial), append(data, '\n'), sigs)
		}, PublishedRefused, false},
		{"a serial that isn't its tag's", func(s *pubSetup) {
			i := s.index(pubSerial)
			data := s.encode(i)
			s.serve(baseindex.Tag(pubSerial+1), data, s.keys.Sign(data, i.Subject(), minisign.CI, minisign.Cosign))
		}, PublishedRefused, false},
		{"a tag that isn't a base's", func(s *pubSetup) {
			data := s.encode(s.index(pubSerial))
			s.serve("v0.2.1", data, s.keys.Sign(data, s.index(pubSerial).Subject(), minisign.CI, minisign.Cosign))
		}, PublishedRefused, false},
		{"no index", func(s *pubSetup) { s.srv.Publish(baseindex.Tag(pubSerial), map[string][]byte{}) }, PublishedRefused, false},
		{"an index over its bound", func(s *pubSetup) {
			s.srv.Publish(baseindex.Tag(pubSerial), map[string][]byte{baseindex.Name: []byte(strings.Repeat(" ", baseindex.MaxSize+1))})
		}, PublishedRefused, false},
		{"an unknown format", func(s *pubSetup) {
			data := []byte(`{"format":2,"serial":20261209031700,"roots":{"new":true}}`)
			s.serve(baseindex.Tag(pubSerial), data, s.keys.Sign(data, "2 20261209031700 2027-01-08", minisign.CI, minisign.Cosign))
		}, PublishedNone, false},
	}
}

// checkedRefusals are the indexes refused by their names, their dates,
// what this machine accepted and pinned, and this devvm's entry in them.
func checkedRefusals() []refusal {
	return []refusal{
		{"a file named for another key", func(s *pubSetup) {
			i := s.index(pubSerial)
			i.Roots[0].Files[0].Name = baseindex.FileName(baseindex.RoleBase, "abcdefabcdef", "arm64")
			s.publish(i)
		}, PublishedRefused, false},
		{"a file named for another architecture", func(s *pubSetup) {
			i := s.index(pubSerial)
			i.Roots[0].Files[0].Name = baseindex.FileName(baseindex.RoleBase, s.root, "amd64")
			s.publish(i)
		}, PublishedRefused, false},
		{"an expired index", func(s *pubSetup) {
			s.env.Now = func() time.Time { return time.Date(2027, 1, 9, 1, 0, 0, 0, time.UTC) }
			s.publish(s.index(pubSerial))
		}, PublishedRefused, false},
		{"a serial over an hour ahead", func(s *pubSetup) {
			s.env.Now = func() time.Time { return time.Date(2026, 12, 9, 2, 16, 59, 0, time.UTC) }
			s.publish(s.index(pubSerial))
		}, PublishedRefused, false},
		{"a clock a day behind", func(s *pubSetup) {
			s.env.Now = func() time.Time { return pubNow().AddDate(0, 0, -1) }
			s.publish(s.index(pubSerial))
		}, PublishedRefused, false},
		{"a snapshot over 60 days old", func(s *pubSetup) {
			s.env.Now = func() time.Time { return time.Date(2027, 2, 7, 1, 1, 0, 0, time.UTC) }
			i := s.index(pubSerial)
			i.Serial, i.Expires = 20270207000000, "2027-03-01"
			for _, fs := range [][]baseindex.File{i.Roots[0].Files, i.Roots[1].Files, i.Kernels[0].Files, i.Kernels[1].Files} {
				for n := range fs {
					fs[n].Tag = baseindex.Tag(i.Serial)
				}
			}
			s.publish(i)
		}, PublishedRefused, false},
		{"an older serial than accepted", func(s *pubSetup) {
			s.accept(pubSerial+1, pubSnapshot)
			s.publish(s.index(pubSerial))
		}, PublishedRefused, false},
		{"an older format's serial under a newer one", func(s *pubSetup) {
			// A newer devvm took format 2's index of this serial.
			s.accept(pubSerial+100, pubSnapshot)
			s.publish(s.index(pubSerial))
		}, PublishedRefused, false},
		{"the same serial with another index", func(s *pubSetup) {
			s.accept(pubSerial, pubSnapshot)
			s.publish(s.index(pubSerial))
		}, PublishedRefused, false},
		{"a higher serial with an older snapshot", func(s *pubSetup) {
			s.accept(pubSerial-1, "20261209T010000Z")
			s.publish(s.index(pubSerial))
		}, PublishedRefused, false},
		{"an unreadable published.json", func(s *pubSetup) {
			write(s.t, s.env.Dirs.Published(), "{")
			s.publish(s.index(pubSerial))
		}, PublishedRefused, false},
		{"a snapshot older than the pin", func(s *pubSetup) {
			if err := state.WriteSnapshotPin(s.env.Dirs, state.SnapshotPin{Time: "20261209T010000Z", InRelease: map[string]string{"resolute": strings.Repeat("a", 64)}}); err != nil {
				s.t.Fatal(err)
			}
			s.publish(s.index(pubSerial))
		}, PublishedOlder, true},
		{"a pin that can't be read", func(s *pubSetup) {
			write(s.t, s.env.Dirs.SnapshotPin(), "{")
			s.publish(s.index(pubSerial))
		}, PublishedRefused, true},
		{"no root of this devvm's", func(s *pubSetup) {
			i := s.index(pubSerial)
			i.Roots, i.Kernels = i.Roots[1:], i.Kernels[1:]
			s.publish(i)
		}, PublishedNone, true},
		{"other features", func(s *pubSetup) {
			write(s.t, s.env.Dirs.Settings(), `{"features": []}`)
			s.publish(s.index(pubSerial))
		}, PublishedNone, true},
		{"another architecture's devvm", func(s *pubSetup) {
			s.env.Arch = "amd64"
			s.publish(s.index(pubSerial))
		}, PublishedNone, true},
		{"a kernel whose key isn't its fields'", func(s *pubSetup) {
			i := s.index(pubSerial)
			i.Kernels[0].PackageVersion = "7.0.0-45.45"
			s.publish(i)
		}, PublishedRefused, true},
		{"no base keys", func(s *pubSetup) {
			s.env.BaseKeys = nil
			s.publish(s.index(pubSerial))
		}, PublishedNone, false},
		{"nothing published", func(*pubSetup) {}, PublishedNone, false},
		{"the server gone", func(s *pubSetup) {
			s.publish(s.index(pubSerial))
			s.srv.Close()
		}, PublishedUnreachable, false},
	}
}

// accept records that this machine accepted serial, at snapshot, with an
// index that isn't the one the tests serve.
func (s *pubSetup) accept(serial uint64, snapshot string) {
	s.t.Helper()
	if err := state.WritePublished(s.env.Dirs, state.Published{Serial: serial, Snapshot: snapshot, Index: strings.Repeat("e", 64), Read: pubNow()}); err != nil {
		s.t.Fatal(err)
	}
}

// A clock an hour off either way, within the tolerance, still takes an
// index whose dates are at their bounds.
func TestNewestPublishedClock(t *testing.T) {
	for name, now := range map[string]time.Time{
		"a serial just under an hour ahead": time.Date(2026, 12, 9, 2, 17, 0, 0, time.UTC),
		"the expiry's end, an hour past":    time.Date(2027, 1, 9, 0, 59, 0, 0, time.UTC),
	} {
		s := newPubSetup(t)
		s.env.Now = func() time.Time { return now }
		s.publish(s.index(pubSerial))
		if _, err := (PublishedBases{s.env}).Newest(t.Context()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Two devvms reading two indexes at once never lower what's recorded:
// whichever takes its index last, the higher serial stays, and the lower
// is refused once the higher is in.
func TestNewestPublishedNeverLowered(t *testing.T) {
	s := newPubSetup(t)
	low, high := s.index(pubSerial), s.index(pubSerial+100) // a minute later
	lowSrv, highSrv := s.srv, buildtest.NewBaseServer(t)
	write(t, filepath.Join(s.env.Dirs.TrustedCAs(), "high.pem"), string(highSrv.CA()))
	s.publish(low)
	s.srv = highSrv
	s.publish(high)
	for range 20 {
		if err := state.WritePublished(s.env.Dirs, state.Published{Serial: 1, Snapshot: "20261201T000000Z", Index: strings.Repeat("e", 64), Read: pubNow()}); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for _, url := range []string{lowSrv.URL, highSrv.URL} {
			wg.Go(func() {
				// Another devvm, on this machine's folders.
				e := &Env{
					Dirs: s.env.Dirs, Assets: assets.FS, Arch: "arm64", Reporter: &msg.Fake{},
					BaseURL: url, BaseKeys: s.keys.Public(), Now: s.env.Now,
				}
				_, _ = PublishedBases{e}.Newest(t.Context()) // the lower one may be refused
			})
		}
		wg.Wait()
		if got, err := s.accepted(); err != nil || got.Serial != high.Serial {
			t.Fatalf("published.json after both: %+v, %v", got, err)
		}
	}
	s.env.BaseURL = lowSrv.URL
	if _, err := (PublishedBases{s.env}).Newest(t.Context()); err == nil {
		t.Error("the lower index, after the higher, was taken")
	}
}

// A run's look-up before its builds (lookUp, once a run) checks the
// newest published base only when a test build names where it is, and
// only for a slim base of Ubuntu's own: it writes what it took, or why
// not, to the run log, and records it, and asks the server nothing
// otherwise.
func TestTryPublished(t *testing.T) {
	s := newPubSetup(t)
	s.env.Layout = state.SlimLayout
	var log strings.Builder
	s.env.Reporter.(*msg.Fake).Log = &log
	s.publish(s.index(pubSerial))
	Builds{s.env}.tryPublished(t.Context())
	if !strings.Contains(log.String(), "has this devvm's root "+s.root) {
		t.Errorf("run log: %q", log.String())
	}
	if got, err := s.accepted(); err != nil || got.Serial != pubSerial {
		t.Errorf("published.json: %+v, %v", got, err)
	}
	log.Reset()
	s.env.Arch = "amd64"
	Builds{s.env}.tryPublished(t.Context())
	if !strings.Contains(log.String(), "not taken: ") {
		t.Errorf("run log: %q", log.String())
	}
	asked := s.srv.Requests()
	for name, change := range map[string]func(e *Env){
		"no base URL":   func(e *Env) { e.BaseURL = "" },
		"a --from base": func(e *Env) { e.From = "docker.io/library/debian:13" },
		"legacy layout": func(e *Env) { e.Layout = state.LegacyLayout },
	} {
		e := &Env{Dirs: s.env.Dirs, Assets: assets.FS, Reporter: &msg.Fake{}, BaseURL: s.srv.URL, BaseKeys: s.keys.Public(), Layout: state.SlimLayout}
		change(e)
		Builds{e}.tryPublished(t.Context())
		if s.srv.Requests() != asked {
			t.Errorf("%s: asked the server", name)
		}
	}
}
