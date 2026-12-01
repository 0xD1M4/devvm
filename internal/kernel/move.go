package kernel

// Move is what a stopped slim VM's start does with its kernel (Decide):
// the kernel it boots, the one it falls back to when that one doesn't
// start it, and whether its owner is asked first.
type Move struct {
	// Boot is the kernel the start boots when nobody is asked, or when
	// the answer is yes.
	Boot Boot
	// From is the kernel the VM booted before, which it keeps when the
	// answer is no and falls back to when Boot doesn't start it: zero
	// when the VM doesn't move, or has never booted (a new VM).
	From Boot
	// Ask is why its owner is asked first: none, or the VM has DKMS
	// modules, or Boot didn't start it before.
	Ask Ask
	// Switched is set when the VM's own kernel, which it boots or moves
	// from, is its subset of modules in place of the full set it booted,
	// which is gone and can't be made: its modules change as a move's do,
	// even when it keeps that kernel, and there's no full set to fall back
	// to.
	Switched bool
}

// Ask is why a VM's move to another kernel is asked about first.
type Ask int

// The reasons a move is asked about: a VM's DKMS modules, which may not
// build for another kernel, and a kernel that didn't start it before.
const (
	AskNone Ask = iota
	AskDKMS
	AskFailed
)

// Moves reports whether m changes the VM's kernel, with one to fall back
// to.
func (m Move) Moves() bool { return !m.From.IsZero() }

// Changes reports whether m boots other modules than the VM's last boot
// did: a move, or a switch to its kernel's subset (Switched). Its DKMS
// modules are built again for them.
func (m Move) Changes() bool { return m.Moves() || m.Switched }

// Decide is what a stopped slim VM with section k does with its kernel
// when want is the kernel it should boot: the current bundle, with the
// module set it asks for. The VM's kernel is its settled one (Settled):
// a move whose checks never passed didn't happen. A VM that has never
// booted boots want. One that boots it already stays. Any other moves to
// it at this start, asked first when it has DKMS modules, which are built
// again for the new kernel and may fail to, or when want didn't start it
// before.
func Decide(k InVM, want Boot) Move {
	k = k.Settled()
	switch {
	case k.Boot.IsZero():
		return Move{Boot: want}
	case k.Boot == want:
		return Move{Boot: want}
	case k.Failed == want:
		return Move{Boot: want, From: k.Boot, Ask: AskFailed}
	case k.DKMS:
		return Move{Boot: want, From: k.Boot, Ask: AskDKMS}
	}
	return Move{Boot: want, From: k.Boot}
}

// Stay is m when its owner says no: the VM keeps the kernel it has.
func (m Move) Stay() Move {
	if !m.Moves() {
		return m
	}
	return Move{Boot: m.From, Switched: m.Switched}
}

// FallBack is m once Boot didn't start the VM: its From, which nothing
// falls back from; zero when there's none.
func (m Move) FallBack() (Move, bool) {
	if !m.Moves() {
		return Move{}, false
	}
	return Move{Boot: m.From, Switched: m.Switched}, true
}
