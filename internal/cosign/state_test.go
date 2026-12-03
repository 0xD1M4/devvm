package cosign

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// clone is a copy of s that shares no map with it.
func (s State) clone() State {
	c := s
	c.Release.Ledger, c.Base.Ledger = s.Release.clone(), s.Base.clone()
	c.Release.Done, c.Release.Kept = maps.Clone(s.Release.Done), maps.Clone(s.Release.Kept)
	c.Base.Checked, c.Base.Fragments, c.Base.Withdrawals = maps.Clone(s.Base.Checked), maps.Clone(s.Base.Fragments), maps.Clone(s.Base.Withdrawals)
	c.Release.Held, c.Release.Now = maps.Clone(s.Release.Held), maps.Clone(s.Release.Now)
	c.fill()
	return c
}

func (l Ledger) clone() Ledger {
	return Ledger{
		Signed: maps.Clone(l.Signed), Refused: maps.Clone(l.Refused), Drafts: maps.Clone(l.Drafts),
		Published: maps.Clone(l.Published), Alerts: maps.Clone(l.Alerts), Runs: maps.Clone(l.Runs),
	}
}

// A state saves and loads back whole, with mode 0600; a folder with none
// says so.
func TestStateSaveLoad(t *testing.T) {
	st := Store{Path: filepath.Join(t.TempDir(), "state.json")}
	if _, err := st.Load(); !errors.Is(err, errNoState) {
		t.Fatalf("Load of none: %v", err)
	}
	s := newState("0.2.0", 3)
	s.Release.Signed["0.2.0"] = sumA
	s.Base.Checked[sumB] = 3
	if err := st.Save(s); err != nil {
		t.Fatal(err)
	}
	got, err := st.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.Release.Signed["0.2.0"] != sumA || got.Base.Checked[sumB] != 3 || got.Base.Last != 3 {
		t.Errorf("Load: %+v", got)
	}
	fi, err := os.Stat(st.Path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("state.json's mode: %v %v", fi, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(st.Path), ".state.json.*")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

// A save never goes backwards from the file on disk: an older last
// release or serial, or a dropped or changed signature, refusal, publish
// or checked file, is refused, and the file stays as it was.
func TestStateNeverBackwards(t *testing.T) {
	st := Store{Path: filepath.Join(t.TempDir(), "state.json")}
	was := newState("0.3.0", 5)
	was.Release.Signed["0.3.0"] = sumA
	was.Release.refuse(sumB, "0.2.9", 7)
	was.Release.Drafts["0.3.0"] = []int64{11}
	was.Release.Published["0.3.0"] = true
	was.Release.Done["0.3.0"] = true
	was.Release.Kept["0.3.0/devvm.rb"] = sumA
	was.Release.alert("0.3.1", "x")
	was.Base.Signed["5"] = sumA
	was.Base.Runs["9"] = "5"
	was.Base.Checked[sumA] = 5
	was.Base.Fragments[sumA] = Fragment{Role: "base", Key: "0123456789ab", Builds: []Recipe{{Tag: "v0.2.1"}}}
	was.Base.Withdrawals["0123456789ab"] = 5
	was.Base.Snapshot, was.Base.Pruned, was.Base.Watermark = "20261201T000000Z", 100, 7
	was.Release.Held["0.3.1"] = 100
	if err := st.Save(was); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*State){
		"an older release":  func(s *State) { s.Release.Last = "0.2.0"; delete(s.Release.Signed, "0.3.0") },
		"an older serial":   func(s *State) { s.Base.Last = 4; delete(s.Base.Signed, "5") },
		"a dropped signed":  func(s *State) { delete(s.Release.Signed, "0.3.0") },
		"a changed signed":  func(s *State) { s.Release.Signed["0.3.0"] = sumB },
		"a dropped refusal": func(s *State) { delete(s.Release.Refused, sumB) },
		"a refusal counted back": func(s *State) {
			r := s.Release.Refused[sumB]
			r.Times = 0
			s.Release.Refused[sumB] = r
		},
		"a dropped draft":       func(s *State) { s.Release.Drafts["0.3.0"] = nil },
		"a changed draft":       func(s *State) { s.Release.Drafts["0.3.0"] = []int64{12} },
		"a dropped publish":     func(s *State) { delete(s.Release.Published, "0.3.0") },
		"a dropped done":        func(s *State) { delete(s.Release.Done, "0.3.0") },
		"a changed kept file":   func(s *State) { s.Release.Kept["0.3.0/devvm.rb"] = sumB },
		"a dropped alert":       func(s *State) { delete(s.Release.Alerts, "0.3.1") },
		"an alert counted back": func(s *State) { s.Release.Alerts["0.3.1"] = Alert{Reason: "x"} },
		"a dropped run":         func(s *State) { delete(s.Base.Runs, "9") },
		"a changed checked":     func(s *State) { s.Base.Checked[sumA]++ },
		"a changed fragment": func(s *State) {
			f := s.Base.Fragments[sumA]
			f.Key = "0000000000aa"
			s.Base.Fragments[sumA] = f
		},
		"a fragment's build dropped": func(s *State) {
			f := s.Base.Fragments[sumA]
			f.Builds = nil
			s.Base.Fragments[sumA] = f
		},
		"an older snapshot":    func(s *State) { s.Base.Snapshot = "20261101T000000Z" },
		"a withdrawal dropped": func(s *State) { delete(s.Base.Withdrawals, "0123456789ab") },
		"a withdrawal moved":   func(s *State) { s.Base.Withdrawals["0123456789ab"] = 6 },
		"a release's hold":     func(s *State) { delete(s.Release.Held, "0.3.1") },
		"pruned back in time":  func(s *State) { s.Base.Pruned-- },
		"the base's watermark": func(s *State) { s.Base.Watermark++ },
		"a dropped base sig":   func(s *State) { delete(s.Base.Signed, "5") },
		"another latest":       func(s *State) { s.InitLatest = 3 },
	} {
		s := was.clone()
		change(&s)
		if err := st.Save(s); err == nil {
			t.Errorf("%s: saved", name)
		}
	}
	got, err := st.Load()
	if err != nil || got.Release.Last != "0.3.0" || got.Base.Last != 5 || got.Release.Signed["0.3.0"] != sumA {
		t.Errorf("after the refusals: %+v %v", got, err)
	}
	// Pruning drops checked files and their fragments, which only builds
	// them again, and a fragment gains a recipe it was built from.
	pruned := was.clone()
	delete(pruned.Base.Checked, sumA)
	delete(pruned.Base.Fragments, sumA)
	if err := st.Save(pruned); err != nil {
		t.Errorf("pruned: %v", err)
	}
	more := pruned.clone()
	more.Base.Fragments[sumB] = Fragment{Builds: []Recipe{{Tag: "v0.2.1"}}}
	if err := st.Save(more); err != nil {
		t.Fatal(err)
	}
	more.Base.Fragments[sumB] = Fragment{Builds: []Recipe{{Tag: "v0.2.1"}, {Tag: "v0.2.2"}}}
	if err := st.Save(more); err != nil {
		t.Errorf("a fragment built from one more recipe: %v", err)
	}
	next := more.clone()
	next.Release.Last, next.Release.Signed["0.3.1"] = "0.3.1", sumB
	next.Release.Drafts["0.3.0"] = append(next.Release.Drafts["0.3.0"], 12)
	if !next.Release.ack("0.3.1") || next.Release.retry("0.2.9") != 1 {
		t.Fatal("ack or retry cleared nothing")
	}
	// A count of failed builds may go back, as a refusal clears it.
	next.Release.failed(sumB, "0.2.9", 7, "x")
	if err := st.Save(next); err != nil {
		t.Fatal(err)
	}
	next.Release.refuse(sumB, "0.2.9", 7)
	if next.Release.Refused[sumB].Failed != 0 {
		t.Error("a refusal kept its count of failed builds")
	}
	if err := st.Save(next); err != nil {
		t.Errorf("a newer state, its alert acked and its refusal retried: %v", err)
	}
}

// A state file that the co-signer couldn't have written is refused when
// it's read, and not written.
func TestStateRefused(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{
		"another format":       `{"format":2,"release":{"last":"0.2.0"},"base":{}}`,
		"no last release":      `{"format":1,"release":{},"base":{}}`,
		"signed past its last": `{"format":1,"release":{"last":"0.2.0","signed":{"0.3.0":"x"}},"base":{}}`,
		"a base past its last": `{"format":1,"release":{"last":"0.2.0"},"base":{"last":1,"signed":{"2":"x"}}}`,
		"a bad serial":         `{"format":1,"release":{"last":"0.2.0"},"base":{"signed":{"x":"x"}}}`,
		"an unknown field":     `{"format":1,"release":{"last":"0.2.0"},"base":{},"x":1}`,
		"not JSON":             `{`,
		"over the size":        strings.Repeat(" ", maxState+1),
	} {
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := (Store{Path: p}).Load(); err == nil {
			t.Errorf("%s: loaded", name)
		}
		if err := (Store{Path: p}).Save(newState("9.0.0", 0)); err == nil {
			t.Errorf("%s: saved over it", name)
		}
	}
	if err := (Store{Path: filepath.Join(dir, "x")}).Save(State{Format: 1}); err == nil {
		t.Error("saved a state with no last release")
	}
	if err := (Store{Path: filepath.Join(dir, "none", "state.json")}).Save(newState("0.1.0", 0)); err == nil {
		t.Error("saved into a folder that isn't there")
	}
}

// A ledger's refusal holds until it's retried, for the run it came from
// and for the next one of the same manifest, and counts each mismatch; an
// alert holds until it's acked, and is raised again after; the draft is
// the last one made.
func TestLedger(t *testing.T) {
	s := newState("0.2.0", 0)
	l := &s.Release.Ledger
	if l.draft("0.3.0") != 0 {
		t.Error("a draft before any was made")
	}
	l.Drafts["0.3.0"] = []int64{4, 9}
	if l.draft("0.3.0") != 9 {
		t.Errorf("draft: %d, want the last made", l.draft("0.3.0"))
	}
	l.refuse(sumA, "0.3.0", 7)
	if sum, ok := l.refusedRun(7); !ok || sum != sumA {
		t.Errorf("refusedRun(7): %s %v", sum, ok)
	}
	if _, ok := l.refusedRun(8); ok {
		t.Error("another run refused")
	}
	if l.retry("0.3.1") != 0 || l.retry("0.3.0") != 1 || l.Refused[sumA].active() {
		t.Errorf("retry: %+v", l.Refused[sumA])
	}
	if _, ok := l.refusedRun(7); ok {
		t.Error("refused after retry")
	}
	l.refuse(sumA, "0.3.0", 8)
	if r := l.Refused[sumA]; r.Times != 2 || r.Retried != 1 || !r.active() || r.Run != 8 {
		t.Errorf("refused again: %+v", r)
	}
	if l.ack("0.3.0") {
		t.Error("an ack with no alert")
	}
	l.alert("0.3.0", "x")
	if !l.Alerts["0.3.0"].active() || !l.ack("0.3.0") || l.Alerts["0.3.0"].active() || l.ack("0.3.0") {
		t.Errorf("ack: %+v", l.Alerts["0.3.0"])
	}
	l.alert("0.3.0", "y")
	if a := l.Alerts["0.3.0"]; !a.active() || a.Reason != "y" || a.Raised != 2 {
		t.Errorf("raised again: %+v", a)
	}
}
