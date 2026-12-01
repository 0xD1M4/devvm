package kernel

// Move is what a stopped slim VM's start does with its kernel (Decide):
// the kernel it boots, the one it falls back to when that one doesn't
// boot, and whether its owner is asked first.
type Move struct {
	// Boot is the kernel the start boots when nobody is asked, or when
	// the answer is yes.
	Boot Boot
	// From is the kernel the VM booted before, which it keeps when the
	// answer is no and falls back to when Boot doesn't boot: zero when
	// the VM doesn't move, or has never booted (a new VM).
	From Boot
	// Ask is why its owner is asked first: none, or the VM has DKMS
	// modules, or Boot didn't boot it before.
	Ask Ask
}

// Ask is why a VM's move to another kernel is asked about first.
type Ask int

// The reasons a move is asked about: a VM's DKMS modules, which may not
// build for another kernel, and a kernel that didn't boot it before.
const (
	AskNone Ask = iota
	AskDKMS
	AskFailed
)

// Moves reports whether m changes the VM's kernel.
func (m Move) Moves() bool { return !m.From.IsZero() }

// Decide is what a stopped slim VM with section k does with its kernel
// when want is the kernel it should boot: the current bundle, with the
// module set it asks for. A VM that has never booted boots want. One
// that boots it already stays. Any other moves to it at this start,
// asked first when it has DKMS modules, which are built again for the new
// kernel and may fail to, or when want didn't boot it before.
func Decide(k InVM, want Boot) Move {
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
	return Move{Boot: m.From}
}

// FallBack is m once Boot didn't boot: its From, which nothing falls back
// from; zero when there's none.
func (m Move) FallBack() (Move, bool) {
	if !m.Moves() {
		return Move{}, false
	}
	return Move{Boot: m.From}, true
}
