package cli

import (
	"github.com/spf13/cobra"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/vm"
)

// newUpdateCmd is devvm update [--force] [--no-export] [--clean-home
// [--no-worktree-check]].
func newUpdateCmd(a *app) *cobra.Command {
	var o vm.RemakeOptions
	cmd := &cobra.Command{
		Use: "update",
		Annotations: about{
			docs: "using/images#outdated-vms", group: groupVM,
			noJSON: "it makes a VM again, then opens a shell",
		}.annotations(),
		Short: "Bring this folder's VM up to date, then open a shell in it",
		Long: "First, when Ubuntu has a newer kernel for the VMs on the slim layout, devvm builds it, and every such VM on this machine, in any folder, moves to it at its next start. " +
			"Then devvm moves this folder's VM to the newest shared tools, as devvm tools update does. " +
			"When its image or the folder's devcontainer.json changed since devvm made the VM, or the VM is on the legacy layout and wasn't made --from a container image, devvm asks to make it again on the slim layout, keeping its home folder, the project folder and its settings but nothing else on its disk, such as the packages you installed with apt, and exports the agents' history first unless you give --no-export, then opens a shell in it.",
		Example: examples(
			"devvm update", "move the VM to the newest tools, and to its image's new build or the slim layout after asking",
			"devvm update --force", "the same without asking, as a script must",
			"devvm update --clean-home", "start from the image's home folder too",
		),
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o.DefaultFrom = fromRef("")
			return a.env(func(env *vm.Env) error {
				return vm.Lifecycle{Env: env}.Update(cmd.Context(), "devvm update", o)
			}, msg.RemakeFailed)
		},
	}
	addRemakeFlags(cmd, &o)
	addFolderFlags(cmd, a)
	return cmd
}
