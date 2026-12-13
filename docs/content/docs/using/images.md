---
title: Images and tools
explainer: The images VMs are made from, and their tools
weight: 6
---

Every VM is a copy of an image. An image is `base` with your choice of layers on it, and nothing else. A VM also gets the shared tools you chose for it, such as node or Claude Code, which are mounted into it and are never part of an image. This page covers what a new VM gets, what base brings, the layers and adding them to a VM or taking them out, how the shared tools work, rebuilding, bringing an outdated VM up to date, and how to list, delete and clean up images. [Images and caching](../internals/images.md) explains how devvm builds, pins and caches them, and [toolchains](toolchains.md) and [coding agents](coding-agents.md#supported-agents) list the shared tools.

```mermaid
flowchart TD
  accTitle: Images, VMs and the shared tools
  accDescr: Ubuntu's cloud image, or a --from image, is the start of base, with the features you chose, and docker is a layer on base. Each VM is a copy of one image, and the shared tools, such as node and claude, are mounted into each VM read-only.
  ubuntu["Ubuntu's cloud image,<br>or a --from image"] --> base["base, with<br>the features you chose"]
  base --> docker["docker, a layer<br>on base"]
  base -. "a copy" .-> vm1["VM of base,<br>with node"]
  docker -. "a copy" .-> vm2["VM of docker,<br>with node and claude"]
  tools[("shared tools:<br>node, claude…")] -- "mounted<br>read-only" --> vm1 & vm2
```

## What a new VM gets

```mermaid
flowchart TD
  accTitle: What a new VM gets
  accDescr: devvm starts from the defaults, the folder's toolchains and devvm setup's agents and layers, each flag given replaces its part, and the summary says what the VM gets. In a terminal, without --no-input and with something left to choose, devvm asks whether to customize it, and y opens the list, the tier, the CPUs, memory and disk. Then devvm builds the image if it isn't built and makes the VM as a copy of it, with its shared tools mounted.
  run["devvm in a folder<br>without a VM"] --> defaults["the defaults: the folder's toolchains,<br>devvm setup's agents and layers"]
  defaults --> flags["each flag given replaces its part:<br>--tools, --agents, --layers, --network, --cpus, --memory"]
  flags --> summary["the summary says what the VM gets"]
  summary --> term{{"a terminal, without --no-input,<br>and something left to choose?"}}
  term -- "no" --> copy
  term -- "yes" --> ask{{"Customize it? [y/N]"}}
  ask -- "Enter" --> copy
  ask -- "y" --> pick["the list, then the tier,<br>then the CPUs, memory and disk"] --> copy
  copy["its image built if it isn't,<br>and the VM is a copy of it,<br>with its shared tools mounted"]
```

Before devvm makes a new VM, it shows a summary of what the VM gets. The summary names each toolchain, coding agent and layer with why the VM gets it, such as `for package.json`, `from devvm setup` or `from --tools`, and then the VM's size, its network tier, its ports and the folder's `devcontainer.json`, when there is one:

```text
==> This folder's new VM, devvm-some-project-71a99b1076d92c, gets:
  toolchain node, for package.json
  agent claude, from devvm setup
  layers: none
  size: 4 CPUs, 8 GiB of memory and a 100 GiB disk
  network tier: allowlist
  ports: all
  devcontainer.json: .devcontainer/devcontainer.json, which devvm --no-devcontainer skips
Customize it? [y/N]
```

In a terminal, devvm then asks whether to customize the VM, with no as the default, so confirming makes it as shown. When you customize it, devvm shows the three parts in one list under three headings, Toolchains, Coding agents and Layers, with what the summary showed already chosen ([choosing in a list](#choosing-in-a-list)). The Layers heading says that a layer is extra software built into the VM's image:

```text
Choose what devvm-some-project-71a99b1076d92c gets. Use up and down to move, space to toggle and enter to confirm.
Toolchains
> [x] node       for package.json
  [ ] python
  [ ] rust
  [ ] go
Coding agents, which you start in the VM's shell
  [x] claude     from devvm setup
  [ ] codex
  [ ] opencode
  [ ] pi
Layers: extra software built into the VM's image, such as docker, nix or desktop
  [ ] desktop    an Xfce desktop, which devvm desktop opens
  [ ] docker     Docker's engine, CLI, BuildKit and Compose
  [ ] nix        Nix, direnv and nix-direnv
```

After the list, devvm asks three more questions, in this order:

1. Unless you gave `--network`, devvm lists the four network tiers, with `learn` after `internet` for a VM that [learns the hosts it needs](../safety/network.md#learning-the-hosts-a-vm-needs), each with what it reaches, and you choose one, starting from the tier the summary showed: allowlist, or the tier you saved for new VMs with `devvm network -g` ([choosing a tier](../safety/network.md#choosing-a-tier)).
2. Unless you gave `--ports`, devvm lists the ports the VM can forward: every port, none, which you add later with `devvm ports add`, or the ports you type, which devvm checks as `--ports` checks them and asks for again when they aren't a list. The list starts on what the summary showed, every port unless `config.toml` or `devvm ports -g` set another ([size and ports](ports-size.md#size-and-ports)), and the ports you choose are this VM's alone.
3. Last, it asks for the VM's CPUs, memory and disk, starting from the summary's, and confirming keeps each one. Each question is skipped when you gave its flag, `--cpus`, `--memory` or `--disk`. Before the disk's question, devvm says that the disk can grow later with `devvm size --disk` but never shrinks, and that it takes up only the space the VM writes. A disk smaller than the image's, 100 GiB for base, is refused as `--disk` refuses it, and devvm asks again, as it does for a value that isn't a size. The size you type is this VM's alone, and devvm saves it for no other VM.

Each part has a default:

- **Toolchains:** the ones the folder's files call for, each naming its file in the summary and the list, such as `package.json`.
- **Coding agents:** the ones you chose with [devvm setup](settings.md#coding-agents-for-new-vms), which the summary and the list say. The summary says `from config.toml` for the ones that `config.toml` sets. Until you choose some, there are none.
- **Layers:** the ones you chose with [devvm setup](settings.md#layers-for-new-vms), bottom first, which the summary and the list say in the same way. Until you choose some, there are none. A layer that a project file calls for, such as `nix` for a `flake.nix`, names the file in its row of the list but isn't chosen unless devvm setup chose it, so you choose it when you want it.

Three flags choose the parts on the command line. `--tools` takes the toolchains, as in `--tools node,python`, `--agents` takes the coding agents, as in `--agents claude,codex`, and `--layers` takes the layers bottom first, as in `--layers docker,mine`:

```sh
devvm --tools node,python --agents claude,codex --layers docker   # choose every part, without the list
devvm --agents none                                               # no agents, the rest as the summary shows
```

Each is the exact list for its part and replaces that part's default, and `none` chooses none of it, as in `--agents none`. A part whose flag you leave out takes its default. devvm checks each name before it does anything. For a name that belongs to another part, such as `--tools claude`, it names the flag that takes it, and for a name it doesn't know, it suggests the closest one.

A part, tier or size that a flag gives is taken as given, and the summary says so. devvm still asks whether to customize the VM while anything is left to choose, because a flag answers only its own part. When you customize it, the list shows a part that a flag gave greyed out, and the cursor skips it. Each question is skipped in its own case:

| Question | Skipped when |
| --- | --- |
| the list | `--tools`, `--agents` and `--layers` give all three parts |
| the tier | you give `--network` or saved a tier, or the backend's VMs can only be open |
| the ports | you give `--ports` |
| the CPUs, the memory or the disk | you give `--cpus`, `--memory` or `--disk` |
| whether to customize the VM | the flags give every part, the ports, the CPUs, the memory and the disk, and the tier is given or saved |

Without a terminal, or with `--no-input`, devvm asks nothing and doesn't fail. The VM gets what the summary shows, and the summary ends with the flags that choose others.

devvm looks at the folder's top level for the files that call for a toolchain, in this order:

| Toolchain | Files |
| --- | --- |
| node | `package.json`, `bun.lock`, `bun.lockb` |
| python | `pyproject.toml`, `requirements.txt`, `uv.lock`, `setup.py`, `Pipfile` |
| rust | `Cargo.toml` |
| go | `go.mod` |

The defaults combine this way:

- If more than one toolchain matches, the VM gets them all, so `package.json` and `pyproject.toml` give node and python. A Nix project's files call for the [`nix` layer](#nix), whose row names them. Those files are `flake.nix`, `shell.nix` and `devenv.nix`, and a `default.nix` that makes a shell with `mkShell`. In a folder with none of these files, the default is no toolchains, so a VM made without a terminal or flags gets devvm setup's layers and agents.
- A folder's `devcontainer.json` adds what its features map to, such as toolchains or the `docker` layer, to the defaults, each naming the file in the summary and the list ([`devcontainer.json`](devcontainer.md)). Its layers go on top of devvm setup's.
- The VM's image is base with its layers, in the order you give them, bottom first, so `--layers docker,mine` makes the image `docker+mine`. When you check layers in the list, devvm setup's stay in their order at the bottom, and the ones you add go on top in the list's order. Its shared tools are a list of their own, the toolchains first, then the agents.

If the image isn't built yet, devvm builds it first, then the shared tools the share lacks, and the VM is a copy of the image with its shared tools mounted. A VM keeps the image and tools it was made from, and the options for a new VM change nothing on a VM that exists, which ignores them with a warning. The warning names the command that changes the same on that VM:

| Option | The command the warning names |
| --- | --- |
| `--tools` | `devvm tools`, which [changes its shared tools](toolchains.md#adding-and-removing-tools) |
| `--layers` | `devvm layer add`, which [adds layers](#adding-layers-to-a-vm) |
| `--cpus` | `devvm size` |
| `--from`, `--no-devcontainer` | none |

Only `devvm` takes these options, and another command given one fails as it does for any flag it doesn't know ([flags and values](command-line.md#flags-and-values)).

### Choosing in a list

devvm's lists work the same way everywhere: the new VM's list, its network tiers and ports, `devvm tools`, base's features in `devvm setup`, and the hosts in `devvm network lock`.

| Key | What it does |
| --- | --- |
| Up and down, or `k` and `j` | move the cursor, and in a list where you choose one, such as the network tiers, moving chooses it |
| Space | in a list where you choose several, such as the toolchains, coding agents and layers, chooses or unchooses the row under the cursor |
| `a` | in a list where you choose several, chooses every row, or unchooses them all when they're all chosen already |
| Enter | confirms, and at a question with a value in brackets, such as a size, keeps that value |

A row that's greyed out, such as a part a flag gave or a VM's layers in `devvm tools`, can't change, and the cursor skips it. A list longer than the terminal scrolls with the cursor, with a line above and below that says how many more rows there are, and each row is cut to the terminal's width.

## Base

`base` is the image that every other image is built on. It is Ubuntu 26.04 with git, git-lfs, build-essential, ripgrep, jq, sqlite3 and mise added, followed by the optional [features](customizing.md#base-image-features) you chose, such as oh-my-bash and fzf. Docker comes as a [layer of devvm's](#built-in-layers), so you choose it when you customize a new VM, or give `devvm --layers docker`. With `--from`, base starts from a container image instead of Ubuntu's ([details](from.md)). A VM made from base gets 4 CPUs, 8 GiB of memory and a 100 GiB disk unless you give it another size, and on a small machine it gets fewer CPUs and less memory ([size and ports](ports-size.md#size-and-ports)).

Your VMs use Ubuntu's live archive, and base keeps no package lists, so run `sudo apt update` in a VM before you install a package, and `apt upgrade` then gets the current updates:

```sh
sudo apt update && sudo apt install PACKAGE   # in the VM: fetch the lists first, as base keeps none
sudo apt upgrade                              # the current updates
```

base is built in the slim layout, which [building the slim base](../internals/images.md#building-the-slim-base) explains:

- **One shared root.** Every VM on base shares one read-only root of about 380 MB and has a disk of its own that holds only what the VM writes, about 40 MB after a new VM's first boot, so ten VMs take little more room than one.
- **Ubuntu's own kernel, booted directly,** with an init of devvm's in place of cloud-init, so a stopped VM starts in a few seconds. A daily check says when Ubuntu has a newer kernel, and `devvm update` moves the VMs to it ([kernel updates](#kernel-updates)).
- **The everyday tools,** such as htop, tmux, lsof, strace, tcpdump, rsync and nano, and none of the server extras that Ubuntu's cloud image comes with, such as snapd and apt's background updates.

### Where base comes from

The first time devvm needs base on this machine, it downloads devvm's published base when it can. That's base's root and its kernel, which two builders of devvm's, GitHub's CI and a machine of the maintainer's, built from your devvm's own recipe, and which two of devvm's three base keys signed. That's about 385 MB, less than half of what a build downloads, and devvm checks every file before it uses any of it ([what a downloaded base trusts](../safety/_index.md#a-downloaded-base)). When devvm can't download it, it says why in one line and builds base on this machine instead:

| devvm says | Why |
| --- | --- |
| `base-download` is false | your `config.toml` turns downloads off ([downloading base](settings.md#downloading-base)) |
| the backend can't use it | the backend lacks the download, which Lima has |
| no published base to download | none is published for your devvm's version, or for the features you chose, as the published base has every feature; a devvm built without devvm's base keys, such as one built from its source, downloads none |
| no newer than this machine's | this machine's base is from a newer state of Ubuntu's archive than the published base, and devvm never goes back. `devvm rebuild base` also builds when they're from the same state, which would be the same base |
| couldn't reach it | the network, a company proxy or a firewall refused GitHub |
| refused it | a file or a signature failed devvm's checks, which names what failed |

A download that starts and then stalls builds nothing. devvm keeps what came and stops, and the next command that needs base goes on from where it stopped, because a network too slow for the download would be slower still for a build. `devvm rebuild base --local` builds base on this machine instead.

```sh
devvm images rm base         # base again later: the newest published base, or, when devvm can't download it, the same base built from devvm's copies of its packages
devvm rebuild base           # start again from the newest published base, or else build from the newest packages
devvm rebuild base --local   # build base on this machine, never downloading it
```

To build base, devvm uses a VM of the newest release of Ubuntu's cloud image, which it downloads first, 943 MB, and it pins base's packages, about 300 of them, to Ubuntu's archive as it was an hour before, through Ubuntu's snapshot service. The packages download from Ubuntu's archive, or first from a [mirror you set](settings.md#an-ubuntu-mirror), so a build takes a few minutes on a fast link. A package that the archive no longer lists, such as an older kernel's, comes from the snapshot service itself, which can be much slower. devvm keeps a copy of each package a build installed, so building the same base again installs exactly those packages from the copies ([rebuilding](#rebuilding)).

### VMs on the legacy layout

```sh
devvm update                  # in a legacy VM's folder: make it again on the slim layout, after asking
devvm update --force          # the same without asking, as a script must
devvm clone off; devvm clone on  # a --clone VM: clone off offers to fetch the clone's work first
devvm ls --json               # each VM's layout, legacy or slim
```

A VM that a devvm older than 0.2.1 made is on the legacy layout, which gives it a disk of its own copied from Ubuntu's cloud image with base's packages, booted through GRUB and cloud-init. It keeps working as it is until you move it, and the first launch of such a VM on this machine says once that new VMs get the slim layout and how to move it. Its image is outdated from then on, so `devvm update` asks to make it again on the slim layout, as for any [outdated VM](#outdated-vms):

- It keeps the VM's home folder, the project folder and its settings, and it keeps the old VM aside until the new one has started, so a step that fails puts the old one back ([what a VM made again keeps](#what-a-vm-made-again-keeps)).
- Everything else on the VM's disk is lost, such as the packages you installed with apt, programs installed outside your home, and Docker's images. A script that runs `devvm update --force` moves each legacy VM the first time it runs, so leave `--force` out until you're ready.
- `devvm layer add` and `devvm layer rm` make a legacy VM again on the slim layout in the same way.
- A `--clone` VM, whose clone of the repo is on its disk, is refused by `devvm update`, `devvm layer add` and `devvm layer rm`, so run `devvm clone off`, which offers to fetch the clone's work first, and then `devvm clone on`, which makes it a `--clone` VM on the slim layout ([switching a VM that exists](clone.md#switching-a-vm-that-exists)).
- A VM made with `--from` stays on the legacy layout, as its base does, and the slim layout doesn't make it outdated ([starting from a container image](from.md)).
- A legacy base drops the server extras of Ubuntu's cloud image, which saves 0.9 GB of disk and 100 MB of memory per legacy VM ([base's size](../internals/images.md#bases-size)), and `sudo apt upgrade` updates its kernel, as on any Ubuntu.

Once this devvm has run, an older devvm refuses devvm's folders, because it would start a VM on the slim layout without its disks, so you can't go back to an older release ([a newer devvm changed devvm's folders](troubleshooting.md#a-newer-devvm-changed-devvms-folders)).

## Layers

An image is base with layers on it, named bottom first and joined with `+`, so `foo+bar` is `bar` on `foo` on `base`. You can leave `base` itself out, which makes `base+foo` the same as `foo`. An image name never holds [shared tools](#shared-tools), which aren't layers, so `devvm build`, `devvm rebuild` and `devvm images rm` refuse a shared tool's name, such as `node`, and point you to `devvm tools`.

A layer is a script that bash runs in the image's VM as the VM's user, who has sudo. It is either one of devvm's [built-in layers](#built-in-layers) or one of yours, at `~/.config/devvm/layers/<name>.sh`, and `devvm layer new NAME` starts a layer of your own ([details](customizing.md#your-own-layers)). devvm refuses a layer whose script is missing, and it refuses any name in an image that breaks these rules:

- A layer's name is made of lowercase letters, digits and dashes.
- It starts with a letter or digit.
- It is neither `base`, a built-in layer's name nor a shared tool's name.

```sh
devvm build foo+bar   # builds base, foo and foo+bar, unless they're built
devvm rebuild foo     # builds foo again, and deletes the old foo and foo+bar
```

### Built-in layers

devvm ships three layers, `desktop`, `docker` and `nix`. You choose them like any other layer, in the list devvm shows for a new VM or as in `devvm --layers docker`, and you build one with `devvm build nix`. To give every new VM one, choose it with [`devvm setup --layers`](settings.md#layers-for-new-vms), and to give a VM you have one, run `devvm layer add` ([adding layers to a VM](#adding-layers-to-a-vm)). Their names are reserved, so devvm refuses `devvm layer new docker` and never reads a `desktop.sh`, `docker.sh` or `nix.sh` of yours. The hosts that each layer needs are in its own [allowlist](../safety/network.md#allowlists).

#### desktop

The `desktop` layer installs an Xfce desktop with TigerVNC's server, which [`devvm desktop`](desktop.md) opens in Screen Sharing, and adds about 370 MB to the image. Its packages come from the distribution's archive as it is when the layer builds, which on a base made `--from alpine` means Alpine's own packages, and they aren't pinned. It needs no hosts of its own on the allowlist tier, and a VM without the layer has no desktop.

#### docker

The `docker` layer installs Docker's engine, CLI, BuildKit and Compose from Docker's apt repository, adds the VM's user to the `docker` group, and starts the daemon at each boot. On a base made `--from alpine`, it installs Alpine's own packages instead. A VM without the layer has no Docker.

A VM with the layer can be on any network tier like any other, because its containers' connections go through the VM's network, which devvm confines from outside the VM ([network tiers](../safety/network.md#network-tiers)). devvm gives every container the VM's proxy settings, and on a confined tier, a container that ignores them, or was made without them through Docker's API, reaches the hosts the VM's rules allow by name through [transparent mode](../safety/network.md#tools-that-ignore-the-proxy), on Docker's default bridge and on networks that `docker network create` and Compose make. Such a container doesn't trust the VM's CA, so a blocked HTTPS host gives it a certificate error rather than the proxy's `403`, and the block is logged all the same. A container run with `--network none`, or on an `--internal` network, reaches nothing.

#### nix

The `nix` layer installs [Nix](https://nixos.org) with flakes and the `nix` command turned on, and [direnv](https://direnv.net) with [nix-direnv](https://github.com/nix-community/nix-direnv), so a project's `flake.nix`, `shell.nix` or `devenv.nix` can supply its toolchain. Each VM has a Nix store and daemon of its own, which no other VM and nothing on this machine shares. VMs share their downloads from Nix's binary cache through a cache on this machine that only devvm fills. [Nix projects](toolchains.md#nix-projects) explains that cache, and how a flake's dev shell and the shared tools work together.

The `nix` layer works on a base from Ubuntu, Debian or Alpine. On a base made `--from alpine`, it installs Alpine's `xz` package, which isn't pinned, and runs Nix's daemon as an OpenRC service.

## Adding layers to a VM

A VM keeps the layers devvm made it with, because a layer's script changes the VM's disk. `devvm layer add LAYER...` gives a VM more layers by making it again. devvm builds an image with the new layers on top of the VM's own, in the order you give them, and gives the VM a new disk, copied from that image. A VM of `docker` with `desktop` added is made again from `docker+desktop`, so the images it already uses stay as they are. devvm names the layers the VM has already and leaves them where they are, and when the VM has all of them, devvm says so and changes nothing.

```sh
devvm layer add desktop          # make this folder's VM again with the desktop layer on top
devvm layer add docker nix       # docker, then nix on top of it
devvm layer add desktop --force  # the same without asking, as a script must
```

Everything on the VM's disk that devvm doesn't keep is lost, so in a terminal devvm names the image and asks first, with no as the default. Without a terminal, it refuses unless you give `--force`. When the VM has a coding agent, devvm first exports the agents' history, as `devvm rm` does, unless you give `--no-export` ([history](coding-agents.md#history)). In a subfolder of a folder with a VM, devvm asks in a terminal whether to make that folder's VM again, and refuses without one.

devvm refuses before it changes anything in these cases:

- A name isn't a layer, or is a shared tool's name, which `devvm tools add` adds instead.
- The VM's backend can't run one of the layers.
- The VM's creation didn't finish.
- The VM is a `--clone` VM, whose clone of the repo is on its disk. To give a `--clone` VM more layers, run `devvm clone off`, which offers to fetch the clone's work first, then `devvm layer add` and `devvm clone on` ([switching a VM that exists](clone.md#switching-a-vm-that-exists)).

devvm then works in this order:

1. It builds the new image, so a build that fails leaves the VM as it was.
2. It exports the agents' history and saves the VM's home folder on this machine.
3. It stops the VM and sets its old disk aside under another name.
4. It makes the VM again from the new image, with the same name and settings, and starts it.
5. It copies the home folder onto the new disk and deletes the old disk, then opens a shell in the VM.

Until the new VM has started with its home folder, a step that fails, or Ctrl+C, deletes the new disk and puts the old one back as it was. While one devvm makes a VM again, another devvm that would make the same VM again refuses, and so does `devvm` in its folder, so wait for the first to finish. While devvm makes the VM again, the old disk, the new one and the saved home folder take room on this machine at the same time, and devvm checks for free space before it starts.

### What a VM made again keeps

devvm keeps the project folder, which is on this machine, the VM's home folder, and everything it keeps for the VM:

- The VM keeps its name, its shared tools, its size, its ports, its network tier and allowlist, its secrets' bindings, its SSH agent choice and its `.git` protection.
- It keeps its links, group and published ports, its desktop's password and port, and what its `devcontainer.json` gave it. The commands in its `devcontainer.json` that run once, such as `postCreateCommand`, run again on the new disk.
- It keeps its identity, so [links](links.md#which-vm-a-link-reaches) to it still reach it. It gets new SSH host keys, which devvm pins as it does for any new VM.

devvm reads the home folder as the VM's user before it stops the VM, and copies it onto the new disk before devvm's own setup runs there. `--clean-home` gives the VM the new image's home folder instead. Some of the home folder stays behind:

- What other shells in the VM write after devvm reads the folder is lost, so close them first.
- A file that the new image puts in your home itself, such as `~/.bashrc`, stays the image's, so put shell settings of your own in a file of yours in `~/.bashrc.d`.
- devvm leaves out what the new VM gets from devvm itself: `~/.config/devvm`, `~/.ssh/authorized_keys`, the agents' logins, and the agents' folders and files that devvm links or copies from this machine. It leaves out `~/.cache` too. It keeps opencode's `~/.local/state/opencode/machine`, which an export of the VM's history leaves out, so the machines that opencode paired still trust the VM.
- Claude Code's logins to MCP servers, which it keeps in its login file, don't come along, so you log in to those servers again in the new VM ([MCP servers' logins](coding-agents.md#mcp-servers-logins)).
- devvm keeps only files, folders and symlinks, without setuid bits, and nothing from a filesystem mounted inside your home.

Everything else on the VM's disk is lost:

- the packages you installed with apt
- programs installed outside your home
- Docker's images, containers and volumes
- the Nix store
- the processes that ran in it

When saving the home folder fails, devvm keeps the VM as it was, and `--clean-home` goes ahead without it. With `--clean-home`, opencode's worktrees go with the home folder, so devvm checks them for uncommitted changes first and asks before they go, as `devvm rm` does. `--no-worktree-check`, which works only with `--clean-home`, skips that check ([opencode's worktrees](coding-agents.md#opencodes-worktrees)).

### A remake that stops halfway

If devvm itself is killed while it makes a VM again, such as when this machine loses power, the VM's state records the remake. The next `devvm`, `devvm layer add`, `devvm layer rm`, `devvm update`, `devvm clone on` or `devvm clone off` in the folder finishes it without asking. When the new VM already has its home folder, devvm only deletes the old disk. When the old disk is still set aside otherwise, devvm puts it back and makes the VM again from the start, and when it's gone, devvm makes the new VM with the home folder it saved. Until then, other commands on the VM refuse and name `devvm`, and `devvm rm` deletes the VM together with its old disk.

## Taking layers out of a VM

`devvm layer rm LAYER...` takes layers out of a VM by making it again, in the same way that `devvm layer add` puts them in. devvm builds an image of the VM's other layers, in the order they had, and gives the VM a new disk, copied from that image. A VM of `docker+nix+desktop` without `nix` is made again from `docker+desktop`, and a VM without any of its layers is made again from `base`. devvm names the layers that the VM doesn't have and leaves them out, and when the VM has none of them, devvm says so and changes nothing.

```sh
devvm layer rm desktop          # make this folder's VM again without the desktop layer
devvm layer rm docker nix       # take out docker and nix
devvm layer rm desktop --force  # the same without asking, as a script must
```

The VM keeps what [a VM made again keeps](#what-a-vm-made-again-keeps), its home folder included, and everything else on its disk is lost, such as what the layers you took out installed and Docker's images. So devvm asks first in a terminal, with no as the default, and refuses without one unless you give `--force`. It takes the same flags as `devvm layer add` and works in the same steps. Before it changes anything, it refuses these:

- It refuses the same VMs as `devvm layer add`, which are a `--clone` VM, one whose creation didn't finish, and one whose backend can't run the layers left.
- It refuses `base`, and a shared tool's name, which `devvm tools rm` takes out instead.
- It refuses a name that isn't a layer.

You can still take out a layer of yours whose script you deleted, and that's the one way to make such a VM again with its home folder and settings, because `devvm layer add` and `devvm update` need every layer's script to build the VM's image.

## Shared tools

The toolchains and coding agents are shared tools, not image layers. A VM of any image can have them, in any mix, such as node and Claude Code on base, or go and Codex on `foo`. A VM's state lists its shared tools apart from its image. [Toolchains](toolchains.md) lists the toolchains, with what each brings, and [supported agents](coding-agents.md#supported-agents) lists the coding agents.

devvm builds each tool version once and mounts it read-only into every VM that has it, so any mix of tools works without building anything new, and ten VMs with node share one copy of it. The builds are in `~/.local/share/devvm/tools`. Each C library gets a build of its own, so when an Alpine VM and an Ubuntu VM both have node 24, `devvm images` lists two builds of that version ([what devvm keeps](space.md#shared-tools)). An Alpine VM's builds are only ever shared with VMs on the same container image, as [shared tools and glibc](from.md#shared-tools-and-glibc) explains. [mise](https://mise.jdx.dev) runs the tools:

- **They work as usual.** Each toolchain's commands, such as `npm i -g` (into `~/.npm-global`) or `go install` (into `~/go/bin`), work from any shell, including `bash -c` from agents and from editors over SSH. Global installs go into your home, as [each toolchain's section](toolchains.md) says.
- **A project's own version files win.** A toolchain's version files, such as `.nvmrc` for node, pick its version, which installs into the VM the first time it's used, and [each toolchain's section](toolchains.md) names its files. mise also reads a `mise.toml` in the project folder, and devvm trusts it without asking, because the folder is yours.
- **They're read-only.** A VM can't change the shared tools, even as root. The tools can't update themselves, and `rustup component add` can't change the shared toolchain.
- **They're mounted, or the launch stops.** When one of a VM's tools is missing or the VM can't mount it, devvm stops the launch and names the tool, and the VM never downloads its own copy in its place ([a shared tool doesn't mount](troubleshooting.md#a-shared-tool-doesnt-mount)). Only the versions that a project's own version files pick install into the VM.

devvm doesn't pin the tools' versions, because agents like Claude Code release several times a week. It follows the newest release of each tool, with Node 24 for node and opencode 2 for opencode. The first time a tool is needed, devvm looks up its newest release, which needs this machine to be online once. When it makes a new VM, devvm also checks for newer releases if its last check was more than a day ago, and `DEVVM_NO_TOOL_CHECK=1` turns that check off.

A new VM gets the tools chosen for it when devvm makes it, and keeps those versions. `devvm tools` shows them, and in a terminal lets you choose them. `devvm tools add`, `devvm tools rm` and `devvm tools update` change them too, as does the first step of `devvm update`, and changing them never changes the VM's disk ([adding and removing tools](toolchains.md#adding-and-removing-tools)).

## Rebuilding

When you edit a layer's script, devvm builds that layer again the next time it's used, together with every layer built on it, and it reuses the layers below. A new choice of base's features rebuilds base and everything on it in the same way. To build an image again yourself:

```sh
devvm rebuild base           # base again: the newest published base when it's newer, or else built from the newest packages
devvm rebuild base --local   # base built on this machine from the newest packages, never downloaded
devvm rebuild docker         # the docker layer again, on base as it is now
```

`devvm rebuild IMAGE` builds an image again from its parent as the parent is now, where IMAGE is base or a stack of layers, such as `docker` or `foo+bar`. That's how you get the newest packages that a script installs without a pin. devvm also builds the images on it again, on the new image, the next time they're needed. When there are such images, devvm lists them first and, in a terminal, asks before it goes on. After the build, devvm deletes the old images that no VM uses. Shared tools aren't images, so `devvm rebuild` refuses a shared tool's name, and `devvm update` and `devvm tools update` get their newer versions.

- **On the slim layout, `devvm rebuild base`** first looks for devvm's newest published base, and when it's from a newer state of Ubuntu's archive than base on this machine, devvm downloads it rather than building one, as on a [first run](#where-base-comes-from).
- **Otherwise, or with `--local`,** devvm builds base, and without `--local` it says why it didn't download. On Lima it pins the newest cloud image and Ubuntu's archive as it was an hour before, so a slim base rebuilt within that hour builds nothing new, and says so.

[Rebuilding](../internals/images.md#rebuilding) explains how devvm tells which images to build again.

## Outdated VMs

A VM keeps the image it was made from. When that image, or one it's built on, changes after an edited script, another choice of base's features or a [rebuild](#rebuilding), the VM is outdated, and so is every VM on the [legacy layout](#vms-on-the-legacy-layout) but one made with `--from`, as devvm builds images on the slim base now. devvm then warns on each launch, names the images that changed and `devvm update`, and leaves the VM as it is.

```sh
devvm update               # move the VM to the newest shared tools, and to its image's new build after asking
devvm update --force       # the same without asking, as a script must
devvm update --clean-home  # the same, with the new image's home folder
```

`devvm update` brings this folder's VM up to date in two steps:

1. It moves the VM to the newest shared tools, as `devvm tools update` does, and that needs no question, because the shared tools aren't part of the image and nothing on the VM's disk changes ([adding and removing tools](toolchains.md#adding-and-removing-tools)).
2. When the VM is outdated, devvm makes it again from its own image as it builds now, with the same layers, in the same way that `devvm layer add` makes a VM again with more layers. devvm builds the image first, then gives the VM a new disk copied from it, and keeps its home folder, the project folder and its settings ([what a VM made again keeps](#what-a-vm-made-again-keeps)). Everything else on its disk is lost, such as the packages you installed with apt and Docker's images, so in a terminal devvm names the images that changed and asks first, with no as the default.

When the folder's `devcontainer.json` changed since devvm made the VM, or is gone, or has appeared, devvm also makes the VM again, after asking, as the file says now ([updating a VM from the file](devcontainer.md#updating-a-vm-from-the-file)).

What `devvm update` does in each case:

- When only the shared tools are newer, devvm moves the VM to them and opens a shell in it without asking, because newer tools don't need the VM made again.
- When you answer no, devvm keeps the VM with any newer shared tools it moved to, and opens a shell in it if there were some.
- Without a terminal, devvm refuses an outdated VM unless you give `--force`, and it refuses before it changes anything, the VM's shared tools included.
- When the VM has the newest shared tools and nothing it was made from has changed, devvm says that the VM is current and changes nothing. To make a current VM again with the newest packages that a script installs without a pin, run `devvm rebuild` on its image first, which makes the VM outdated, then `devvm update` ([rebuilding](#rebuilding)).
- For a VM made with `--from`, devvm tells whether the VM is outdated from the digest it last recorded, without looking anything up, so a moved tag shows only once a build has looked it up. When devvm makes the VM again, a tag that has moved gives the VM the container image's newer version, and a pinned digest stays as it is ([tags and digests](from.md#tags-and-digests), [digests](../internals/images.md#digests)).

`devvm update` takes the same flags as `devvm layer add`, and it refuses the same VMs, before it changes anything: a `--clone` VM, one whose creation didn't finish, and one whose backend can't run its layers. It exports the agents' history first unless you give `--no-export`, and `--clean-home` gives the VM the new image's home folder instead of its own. In a subfolder of a folder with a VM, devvm asks in a terminal whether to make that folder's VM again, and refuses without one. The steps, and what happens when one fails, are those of [adding layers to a VM](#adding-layers-to-a-vm).

`devvm tools update` moves the VM to newer shared tools alone, and it never makes the VM again, even when the VM is outdated ([adding and removing tools](toolchains.md#adding-and-removing-tools)).

## Kernel updates

```sh
devvm update   # download or build Ubuntu's newer kernel, which every VM on the slim layout moves to at its next start
devvm restart  # move this folder's VM to it now
```

Every VM on the slim layout boots Ubuntu's own kernel, which devvm keeps on this machine, one current kernel for all of them, so a new kernel builds no image again. Unless `base-download = false` is in `config.toml`, devvm downloads the kernel from [its published base](#where-base-comes-from), and when it can't, it says why and builds the kernel on this machine. devvm never downloads or builds a kernel on its own, and `sudo apt upgrade` in a VM doesn't change the kernel it boots, so a kernel's fixes reach these VMs only through `devvm update` on this machine. `devvm update`, in any folder, downloads or builds the newer kernel before it does anything else, makes it current and says so, and each VM moves to it at its next start, while it's stopped:

- **A VM without DKMS modules** moves without a question, and devvm says so.
- **A VM with DKMS modules,** which devvm reads at each launch, is asked first, because its modules are built again for the new kernel as it boots, which can take minutes and can fail. A no keeps the VM on its kernel, with a warning at each start that it lacks the newer kernel's fixes, and the next start asks again. Without a terminal, devvm keeps the kernel and says to run it in one. A module that doesn't build is named in a warning, and `/var/lib/devvm/kmod-failed` in the VM says why. The build installs the kernel's headers from Ubuntu's archive, and from Ubuntu's snapshot service, `snapshot.ubuntu.com`, when the archive no longer has them, as for an older kernel. devvm's built-in hosts include both, so it works on the allowlist tier, but on the none tier the module isn't built.
- **A VM that doesn't start on the new kernel,** or doesn't mount its project folder on it, starts again on the kernel it had, and devvm says so. One that fails devvm's network check on it is stopped, as any VM is, and its next start boots the kernel it had. Either way, a later start asks before it tries the new kernel again.
- **A VM whose own kernel is damaged or gone** moves to the current one without a question, since staying would strand it, and a VM whose new kernel is damaged or gone stays on its own, with a warning that names the folder to delete or `devvm update`, which builds it again.

When `devvm update` can't move the VMs on, it says why, every VM keeps the kernel it has, and the command goes on with the folder's VM:

- When the kernel's download or build fails, run `devvm update` again once its cause is fixed.
- When the kernel's download stalls, devvm builds nothing and keeps what came, so run `devvm update` again to go on from there.
- When Ubuntu has a newer kernel that devvm's published base doesn't have yet, run `devvm update` again in a day or two.
- When the newer kernel isn't in Ubuntu's snapshot of the archive yet, run `devvm update` again in an hour.
- When this machine's clock would have it build from an older snapshot than the current kernel's, check the clock.
- When the current kernel's files are damaged, delete the folder devvm names, and `devvm update` builds it again.

At most once a day, a launch in a terminal checks Ubuntu's archive, or your [mirror](settings.md#an-ubuntu-mirror), and devvm's published base for a newer kernel. When the published base has a newer kernel, or Ubuntu's archive has one and devvm builds its kernels or knows of no published one, the launch says so and names `devvm update`. Each launch warns in two more cases:

- **The daily check is a week behind:** it hasn't read Ubuntu's archive for a week, so the VMs may lack a newer kernel's fixes. Check this machine's network, and the `ubuntu-mirror` you set.
- **The published base is a week behind:** Ubuntu has had a newer kernel for over a week, and devvm's published base still lacks it, so the VMs lack its fixes. `base-download = false` in `config.toml` has `devvm update` build it on this machine.

A layer's or a shared tool's build needs the current kernel too, and when this machine has none, such as after you deleted `~/.local/share/devvm/images/kernel.json`, the build says so, and `devvm rebuild base` makes base's kernel current again. A VM on the [legacy layout](#vms-on-the-legacy-layout) boots the kernel on its own disk, which `sudo apt upgrade` in the VM updates. [Kernel updates](../internals/images.md#kernel-updates) has how devvm finds, builds and checks each kernel.

### Kernel modules

```toml
kernel-modules = "full"  # in ~/.config/devvm/config.toml: every VM on the slim layout gets the kernel's full set
```

Ubuntu's kernel keeps most of its drivers and features as modules. A VM gets a subset of them by default, about 1,070 modules of networking, file systems, crypto, block devices, virtio, vhost, KVM and the devices that Lima presents, which takes 40 to 46 MB. Ubuntu's full set, about 250 MB, comes only when [`kernel-modules`](settings.md#kernel-modules) is `full`, or when a layer declares a kernel feature that only the full set has ([kernel features a layer needs](customizing.md#kernel-features-a-layer-needs)). devvm downloads it from its published base while that still has the kernel, and otherwise builds it. [The kernel's modules](../internals/images.md#the-kernels-modules) has the details.

- **A VM moves between the two sets** at its next start, as it moves to a new kernel, and it's asked first when it has DKMS modules. As it boots, the DKMS modules it had installed go into the new set from the copies DKMS already built for that kernel, and devvm names any module that doesn't go in.
- **A full set that fails to build,** such as offline, never stops a VM. It keeps the kernel it has, or starts with the subset, devvm says why, and its next start or `devvm update` builds the full set once that's fixed.
- **A damaged full set's file** is named for you to delete, and the next start that needs it builds it again.
- **After an upgrade of devvm that builds the kernel differently,** devvm can't build the older kernel's full set, so a VM starts with the subset, and `devvm update` builds the kernel again.

## Listing images

`devvm images` prints two tables, each with a header, and it shows what a row lacks as `-`. The first table lists the images by name, with unfinished builds last:

| Column | |
| --- | --- |
| `IMAGE` | its name, such as `base` or `foo+bar` |
| `FROM` | what its base started from: the `--from` image, or Ubuntu's cloud image with its release's date, `ubuntu 26.04 (20261001)` |
| `DIGEST` | the first 12 hex digits of that image's SHA-256 |
| `KEY` | its key, which `devvm images rm` also takes |
| `STATE` | `current`, `stale` when what it's built from has changed since it was built, `unfinished` for a build that didn't finish, or `building` while another devvm builds it |
| `SIZE` | the disk it takes, in powers of 1024 (`380M`): for a slim base, its root and the template of each VM's disk. On macOS an image is a clone of its parent's disk, and the blocks they share count for both |

The second table lists the [shared tools](#shared-tools) that devvm has built, by the name you choose them by, such as `node` for node, pnpm and bun. The toolchains come first, then the agents, with each tool's versions newest first:

| Column | |
| --- | --- |
| `NAME` | a [toolchain](toolchains.md)'s name, such as `node`, or an agent's, such as `claude` |
| `TOOL`, `VERSION` | the tool and its version |
| `LIBC` | the C library (`gnu`, or `musl` for an Alpine base) that this build is for, because each gets a build of its own, or `-` when devvm can't tell |
| `SIZE` | the disk it takes |
| `VMS` | how many VMs have it |
| `STATE` | `current` for the version new VMs get, `in use` for another version a VM has, `unused` for neither, `not built` for the current version of a tool devvm has other versions of, and `not installed` when devvm has no version of it |

After the tables, devvm says on stderr how many of the stale or unfinished images `devvm gc` would delete, which leaves out a stale image on the slim layout that a VM still boots, and how much disk the unused tools take, when there are any. It ends with the disk that the images and shared tools take together, and when the [shared Nix cache](toolchains.md#nix-projects) holds anything, the disk it takes of its cap. `devvm space` shows the rest of what devvm keeps ([what devvm keeps](space.md#devvm-space)).

### devvm images --json

`devvm images --json` prints the same as one JSON object, as [output for scripts](command-line.md#output-for-scripts) describes, and devvm still says the same on stderr. `images` and `tools` have the tables' columns as fields, with sizes in bytes, and a value an image lacks, such as an unfinished build's name, is `""`. These fields go beyond the tables:

| Field | What it holds |
| --- | --- |
| `backend` | the [backend](../backends/_index.md) that has the image or built the tool, `lima`. Only a built tool has it |
| `digest` | an image's full SHA-256 of what its base started from |
| `sized` | whether devvm knows an image's size |
| `layout` | how an image and the VMs made from it boot and keep their disks: `slim`, or `legacy` for a `--from` base's images and those a devvm older than 0.2.1 built ([VMs on the legacy layout](#vms-on-the-legacy-layout)). An unfinished build has none |
| `built` | whether devvm has built a tool image. Only a built one has `backend` and `libc` |
| `total` | the disk the images and shared tools take together |
| `unused_tools` | the part the unused tool images take |
| `nix_cache` | the shared Nix cache's files, the disk they take and its cap |

```json
{
  "version": 1,
  "images": [
    {
      "name": "base",
      "from": "ubuntu 26.04 (20261001)",
      "digest": "sha256:8eb876c2ccc4b6ff89e4a65d511815923b285e04503ba465809bf587f763da24",
      "key": "7a76021c46ef",
      "state": "current",
      "size": 398458880,
      "sized": true,
      "backend": "lima",
      "layout": "slim"
    }
  ],
  "tools": [
    {
      "name": "node",
      "tool": "node",
      "version": "24.11.0",
      "built": true,
      "backend": "lima",
      "libc": "gnu",
      "size": 125829120,
      "vms": 1,
      "state": "current"
    }
  ],
  "total": 524288000,
  "unused_tools": 0,
  "nix_cache": {
    "files": 0,
    "size": 0,
    "cap": 10737418240
  }
}
```

### Deleting images

`devvm images rm IMAGE|KEY...` deletes images. You name each one by its name or by the key that `devvm images` shows:

- A name means its image as it is now, on base from `--from` when you give it. A stale or unfinished image has only its key.
- Each image must be built, or devvm deletes nothing. Shared tools aren't images, so devvm refuses a name that has one, such as `node+foo`, and `devvm gc` deletes the shared tools no VM has.
- devvm also deletes nothing while another devvm is building one of the images, so run the command again once that build ends. `devvm gc` and `devvm rebuild` leave such an image alone too.
- A deleted image is built again the next time it's needed. VMs made from it keep working, because on macOS they're clones of its disk. On Linux hosts, devvm refuses to delete an image whose disk VMs are overlays of, and names those VMs.

### Cleaning up

```sh
devvm gc                              # stale and unfinished images, unused tools, old mise, the Nix cache over its cap
devvm gc --tool-images node           # also node's current builds that no VM has
devvm gc --history --older-than 30d   # also the history exports written 30 days ago or more
devvm gc --orphans                    # also what's left of VMs deleted outside devvm
devvm gc --caches                     # also devvm's share of Lima's caches
```

`devvm gc` deletes six things:

1. what `devvm images` lists as stale or unfinished, but a stale image on the slim layout that a VM still boots
2. the kernels that no VM on the slim layout boots or would start on again, once they're an hour old, which keeps the current kernel and each VM's kernel before its last move
3. the shared tools it lists as `unused`
4. the older versions of the mise that devvm runs on this machine to look up the tools' versions, which an upgrade of devvm leaves behind, except one that changed in the last hour, because another devvm may be downloading it
5. the [shared Nix cache](toolchains.md#nix-projects)'s least recently used files, while it takes more than its cap, the `nix-cache.size` [retention setting](settings.md#retention), which is 10 GiB when it's off
6. what downloads of [devvm's published base](#where-base-comes-from) left: a file or a stalled download's part that hasn't changed for a week, and the files of a download's record that a killed run left, but nothing that a devvm is downloading or reading

devvm's mise and the shared Nix cache are both in `cache/` in [devvm's data folder](space.md#devvms-data-folder), which holds only what devvm makes again when it needs it, so you can also delete that folder yourself at any time. gc lists them all first and, in a terminal, asks. Without a terminal, it deletes nothing unless you give `--force`, which deletes without asking, in a terminal too. Its flags do more:

- `devvm gc --tool-images` also deletes the current shared tools that no VM has, such as a toolchain you tried once, for every C library. `devvm gc --tool-images node claude` deletes only those tools' builds, by the names you choose them by, so `node` also covers pnpm and bun. A tool that a VM's state lists stays, including a stopped VM's, and a tool that no VM has goes however recently it was built.
- While devvm is making a VM, or giving one new shared tools through `devvm tools add` or `devvm tools update`, gc keeps every current shared tool that no VM has, names them, and deletes the rest of what it would, so run it again once that's done. A devvm that starts to make a VM meanwhile waits for gc and says so, and in a terminal, gc makes it wait while gc asks you, so answer it first ([listing and cleaning up](../internals/images.md#listing-and-cleaning-up)). A VM that has a deleted tool builds it again when it needs it.
- When a shared tool that a new VM's state lists is gone before the VM's first shell, for example because you deleted it by hand, devvm names the tools it couldn't mount and stops, and the VM stays. Run `devvm tools update` in the folder, which builds the missing tools again and opens the VM ([a shared tool doesn't mount](troubleshooting.md#a-shared-tool-doesnt-mount)).
- `devvm gc --history` also deletes the [exports](coding-agents.md#history) of agents' history that `devvm history export` and `devvm rm` saved, which are the only copy of a deleted VM's history, and `--older-than DURATION` keeps those newer than that [duration](command-line.md#flags-and-values), such as `12h`, `30d` or `2w`. gc never deletes exports without `--history`.
- `devvm gc --nix-cache` also deletes the rest of the shared Nix cache. VMs download its packages again when they need them.
- `devvm gc --orphans` also deletes what devvm keeps for VMs that their backend no longer has, such as one you deleted with `limactl delete` instead of `devvm rm`, and with it the hold their state has on their shared tools, and the root and modules disks of VMs on the slim layout that no VM names, which hold nothing of a VM's own ([leftovers](space.md#leftovers-of-a-vm-deleted-outside-devvm)).
- `devvm gc --caches` then frees devvm's share of Lima's own caches, such as its downloads of Ubuntu's cloud image, after asking, or without asking with `--force`, which it needs without a terminal ([Lima's caches](space.md#limas-caches)).
- `devvm gc --retention` then applies the [retention settings](settings.md#retention) at once, which devvm otherwise applies at most once a day. They're all off until you set them.
- When Lima can't list its images while one of your VMs uses it, for example because Lima isn't installed, gc warns and leaves Lima's images, shared tools, VM leftovers and caches alone. It also leaves the shared tools whose record doesn't name the backend that built them, because they may be Lima's. gc still succeeds, so run `devvm doctor` to see what's wrong with Lima, then run gc again once it answers. `devvm images` fails instead, because it lists all the images or none.
- gc never deletes your VMs, and it keeps current images, which `devvm images rm` deletes ([deleting images](#deleting-images)). It does delete, without asking, the build VMs that a killed or failed tools build left, which hold nothing of yours, and it names each one ([VMs devvm has no state for](space.md#vms-devvm-has-no-state-for)). Without `--tool-images` it keeps the current shared tools. It always keeps every shared tool that any VM has, including a stopped VM's and that of a VM deleted outside devvm whose state is left, until `--orphans` deletes that state.
- On Linux hosts, a stale image whose disk VMs are overlays of stays, and devvm says which VMs use it.
- After an Alpine VM is gone, the shared tools built for Alpine are unused, unless you give gc that `--from`.

[Images and caching](../internals/images.md#listing-and-cleaning-up) has the details of what counts as current and unused. To see what gc would free before you run it, and what takes the rest of the space, run `devvm space` ([what devvm keeps](space.md#devvm-space)).
