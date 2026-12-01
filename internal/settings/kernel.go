package settings

import (
	"slices"

	"github.com/devvmhq/devvm/internal/paths"
)

// KeyKernelModules is config.toml's set of kernel modules slim VMs get.
const KeyKernelModules = "kernel-modules"

// The sets of kernel modules a slim VM can get (KernelModules): the
// subset, which every VM gets by default, and Ubuntu's full set, which
// devvm builds only on request.
const (
	ModulesSubset = "subset"
	ModulesFull   = "full"
)

// KernelModules is config.toml's kernel-modules, ModulesSubset when it
// sets none: the set of the kernel's modules every slim VM boots with,
// which moves a VM to the other set at its next start.
func KernelModules(d paths.Dirs) (string, error) {
	cf, err := decodeConfig(d.ConfigFile())
	if err != nil {
		return "", err
	}
	if cf.KernelModules.v == "" {
		return ModulesSubset, nil
	}
	return cf.KernelModules.v, nil
}

type kernelModulesKind struct{}

func (kernelModulesKind) parse(v any) (string, error) {
	return checked(text(v))(func(s string) error {
		if choices := []string{ModulesSubset, ModulesFull}; !slices.Contains(choices, s) {
			return errNotChoice(s, choices)
		}
		return nil
	})
}
