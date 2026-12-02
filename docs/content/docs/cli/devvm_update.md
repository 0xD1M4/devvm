---
title: devvm update
explainer: "Bring this folder's VM up to date, then open a shell in it"
---

Bring this folder's VM up to date, then open a shell in it

## Synopsis

First, when Ubuntu has a newer kernel for the VMs on the slim layout, devvm builds it, and every such VM on this machine, in any folder, moves to it at its next start. Then devvm moves this folder's VM to the newest shared tools, as devvm tools update does. When its image or the folder's devcontainer.json changed since devvm made the VM, or the VM is on the legacy layout and wasn't made --from a container image, devvm asks to make it again on the slim layout, keeping its home folder, the project folder and its settings but nothing else on its disk, such as the packages you installed with apt, and exports the agents' history first unless you give --no-export, then opens a shell in it.

```text
devvm update [flags]
```

## Examples

```text
  devvm update               # move the VM to the newest tools, and to its image's new build or the slim layout after asking
  devvm update --force       # the same without asking, as a script must
  devvm update --clean-home  # start from the image's home folder too
```

## Options

```text
      --clean-home          give the VM the image's home folder instead of keeping its own
  -f, --force               don't ask to confirm, which devvm needs without a terminal or with --no-input
  -h, --help                help for update
      --here                use this folder's own VM, never that of a folder it's inside
      --no-export           don't export the agents' history first
      --no-worktree-check   with --clean-home, don't check the agents' worktrees in the VM for uncommitted changes first, which are lost
      --parent              use the VM of the nearest folder this one is inside, even across a git repo of its own
```

## Options inherited from parent commands

```text
      --no-input   never ask, and fail where devvm would ask, naming the flag that answers it
  -v, --verbose    show the output of the commands devvm runs instead of a status line
```

## Docs

[The docs page for devvm update](../using/images.md#outdated-vms) explains it in full.

## See also

- [devvm](devvm.md): Open a shell in this folder's VM, creating it first
