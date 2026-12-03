package vm

import (
	"errors"
	"io/fs"

	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// rootInVM is a slim VM's root section: the SHA-256 of its base's root
// (root.erofs) when it was made, from its base's record. Its own disk is
// made over those bytes, and a base of the same key may come back with
// others (built again after it was deleted, or downloaded), so a start
// checks it (onItsRoot). A VM made before devvm kept it has none.
type rootInVM struct {
	SHA256 string `json:"sha256,omitempty"`
}

// baseRoot is the SHA-256 of the root of the slim base under chain, as
// its record has it: "" for any other chain, or a base whose record
// keeps none.
func baseRoot(d paths.Dirs, chain string) (string, error) {
	c := image.ParseChain(chain)
	if len(c) == 0 {
		return "", nil
	}
	rec, err := state.ReadImage(d, c[0].Key)
	if err != nil || rec.Layout != state.SlimLayout {
		return "", err
	}
	return rec.RootSHA256, nil
}

// setRoot records in st, a slim VM made or remade on chain, its base's
// root as it is now: inside st.Update or before its creation. Nothing for
// another layout.
func setRoot(d paths.Dirs, st *state.VM, chain string) error {
	if st.Layout != state.SlimLayout {
		return nil
	}
	sum, err := baseRoot(d, chain)
	if err != nil {
		return err
	}
	return state.SetSection(st, rootSection, rootInVM{SHA256: sum})
}

// onItsRoot refuses vm, a slim VM with state st, whose base's root has
// other bytes than it was made on (slim_vm_root_changed): its own disk,
// made over those, can't go on another root. A VM or base that keeps no
// SHA-256 isn't checked, and nor is one whose base's record is missing or
// damaged: the start's checks of base's files go on, and name what's
// wrong with them, as the record's error alone wouldn't say what to do.
func onItsRoot(d paths.Dirs, vm vmname.VM, st *state.VM) error {
	if st.Layout != state.SlimLayout {
		return nil
	}
	made, err := state.Section[rootInVM](st, rootSection)
	if err != nil || made.SHA256 == "" {
		return err
	}
	now, err := baseRoot(d, st.Chain)
	if _, corrupt := errors.AsType[*state.CorruptError](err); corrupt || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || now == "" || now == made.SHA256 {
		return err
	}
	return msg.SlimVMRootChanged(vm)
}
