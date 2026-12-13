---
title: Staying safe
explainer: How devvm keeps untrusted code off your machine
weight: 30
---

devvm runs installs, project code and coding agents in a VM, so code you didn't write can't, on its own, read your credentials, run git hooks on this machine or reach your other projects, and [Attack vectors](attack-vectors.md) lists the exceptions. On the allowlist tier, which new VMs get by default, that code can send data only to the hosts on the VM's allowlist, which are devvm's built-in hosts, such as package registries, GitHub and your agents' providers, your secrets' hosts and the hosts you add. A few habits close most of what devvm can't close on its own, so read this page before you trust a VM with a project.

Some of what devvm protects are your secrets. A secret is a credential devvm keeps on this machine for VMs to use: your GitHub token, Claude Code's token, an agent's login or an API key.

## The habits

- **Use [`--clone`](../using/clone.md) for a repo or an agent you don't trust.** The VM then works on a clone of its own instead of your folder, so nothing it writes reaches your folder or its `.git` until you fetch the VM's work and review it. It's the safest way to run a repo you don't know or an agent with its checks off.
- **Run installs, project code and agents in the VM.** Whatever the VM writes into the project folder runs as you when a program on this machine runs it, so `npm install`, `make`, tests and agents belong in the VM ([files the VM writes](attack-vectors.md#files-the-vm-writes)).
- **Keep VMs on the [allowlist or none tier](network.md#network-tiers), and keep allowlists short.** New VMs get allowlist by default. On the allowlist tier stolen data can go only to the hosts you allowed, on the internet tier to any public host, and on the open tier code in the VM reaches everything this machine can.
- **Review the VM's changes before you run them on this machine or merge them.** Treat its commits as an untrusted contributor's.
- **Use a fine-grained GitHub token, and bind only the secrets a VM needs.** A VM can do whatever its secrets allow, even when it never sees them ([secrets and keys the VM may use](attack-vectors.md#secrets-and-keys-the-vm-may-use)).
- **Keep credentials out of the project folder and the settings folders of devvm's agent store.** The VM sees every file in them, including a `.env` file, whatever the VM's tier ([mounts](../using/coding-agents.md#mounts)).
- **Leave SSH agent forwarding off,** or use [devvm's own agent](../using/ssh.md#devvms-own-agent) with only the keys the VM needs.

## What a VM can reach

The diagram sorts what's on this machine by what a VM can do with it, and the table below gives the details.

```mermaid
---
config:
  flowchart:
    minNodeWidth: 0
---
flowchart TB
  accTitle: What a VM can do with what's on this machine
  accDescr: The VM reaches the project folder, read-write, or its own clone with --clone, and what its network tier allows, through the proxy. It gets the shared tools and devvm's agent store's folders read-only, and copies of its settings files, minus your secrets. Out of its reach are the rest of your home folder, the .git hooks and config, which are locked, your SSH agent, unless you turn it on, and your secrets, which stay on this machine.
  %% Narrower nodes than other diagrams' and labels of at most 12 characters a line, so three
  %% columns fit the page. The columns are laid out from left to right in the order they're written.
  subgraph reach["The VM reaches"]
    direction TB
    folder["the project<br>folder,<br>read-write,<br>or its own<br>clone with<br>--clone"]
    hosts["what its<br>network tier<br>allows,<br>through the<br>proxy"]
    folder ~~~ hosts
  end
  subgraph copied["Read-only or copied"]
    direction TB
    tools["the shared<br>tools,<br>read-only"]
    folders["devvm's<br>agent store's<br>folders,<br>read-only"]
    files["copies of<br>its settings<br>files, minus<br>your secrets"]
    tools ~~~ folders ~~~ files
  end
  subgraph out["Out of reach"]
    direction TB
    home["the rest of<br>your home<br>folder"]
    git[".git hooks<br>and config,<br>locked"]
    agent["your SSH<br>agent,<br>unless you<br>turn it on"]
    secrets["your secrets<br>stay on this<br>machine"]
    home ~~~ git ~~~ agent ~~~ secrets
  end
```

| | |
| --- | --- |
| The project folder | The VM reads and writes it. With `--clone` the folder isn't mounted, and the VM has a clone of its own ([details](../using/clone.md)). |
| `.git` hooks and config | devvm locks them on macOS, and on Linux it makes them read-only in the VM where the kernel lets it, and watches them where it doesn't. It reports what a lock can't stop without preventing it ([details](git-protection.md)). With `--clone` they're out of reach. |
| Your agents' settings and logins (skills, settings, logins) | The VM mounts the folders of devvm's agent store read-only and gets copies of its files, but never your agents' history, and never the agents' own files in your home folder ([details](../using/coding-agents.md#devvms-agent-store)). |
| The rest of your home folder, other projects | The VM doesn't mount them. |
| Your SSH keys | Only with `devvm ssh-agent on`, and only while you're connected. With `devvm ssh-agent devvm`, the VM can use only the keys you added to devvm's own agent ([details](../using/ssh.md#agent-forwarding)). |
| The network | On every tier but open, the VM reaches only its proxy on this machine, which lets it reach what [its tier](network.md#network-tiers) allows. On the open tier it reaches everything this machine reaches, including this machine's own services on `localhost` ([details](network.md#network-tiers)). |
| Your secrets | Your GitHub token, Claude Code's token, the coding agents' logins and API keys and the MCP secrets Claude Code gets from this machine stay on this machine on every network tier, and the proxy puts them into requests, so code in the VM can still use each secret the VM may use ([details](network.md#secrets)). opencode's and pi's keys that the proxy can't put in, such as a local model server's, stay on this machine too, unless you pass one to VMs in `config.toml` ([opencode logins](../using/coding-agents.md#codex-and-opencode-logins), [pi logins](../using/coding-agents.md#pi-logins)). |

> [!NOTE]
> Everything here rests on the VM's boundary: the VM runs its own kernel, apart from this machine's.

## A downloaded base

When devvm downloads its published base rather than building one, the base runs only as your VMs' guest, never on this machine, so it can do no more than any VM's code can. What devvm trusts for it is two of its three base keys: GitHub's CI and a machine of the maintainer's each build base from your devvm's own recipe and sign it only when their builds match, and a third, offline key stands in for either. Before it uses a byte, devvm checks the signatures, that the base is newer than any it took before and not out of date, every file against the SHA-256 the signatures cover, and that Ubuntu's own signatures date the packages it was built from. Then it runs the checks it runs on a base built here, so no file can lead Lima to a file on this machine ([downloading the published base](../internals/images.md#downloading-the-published-base)).

If you'd rather trust only what this machine builds, set `base-download = false`:

```sh
echo 'base-download = false' >> ~/.config/devvm/config.toml   # build base on this machine from now on
```

### Checking a published base yourself

Every week, devvm's maintainers build the newest published base with devvm itself, on an arm64 Mac and an x86_64 Linux machine, and check that every file is the published one. To check it on your own machine, let devvm download base into a folder of its own in `/var/tmp`, which is on disk where `/tmp` may be in memory, from a subshell that leaves your own folders, Lima home and shell as they are, then build it here at the same snapshot and compare the root's and the template's SHA-256s (`sha256sum` in place of `shasum -a 256` on Linux):

```sh
check=$(mktemp -d /var/tmp/check.XXXXXX)                 # short, as Lima's sockets need, and on disk
(
  unset DEVVM_LIMA_HOME                                    # so its VMs stay out of your own Lima home
  export XDG_DATA_HOME=$check/data XDG_CONFIG_HOME=$check/config   # this subshell's alone
  devvm build base                                         # downloads the published base: keep every feature when it asks
  shasum -a 256 "$check"/data/devvm/images/*/root.erofs "$check"/data/devvm/images/*/template.raw
  devvm images rm --force base
  echo 'base-download = false' >> "$check/config/devvm/config.toml"
  devvm build base                                         # builds base here, at the snapshot the download pinned
  shasum -a 256 "$check"/data/devvm/images/*/root.erofs "$check"/data/devvm/images/*/template.raw   # the same two SHA-256s, line by line
)
chmod -R u+w "$check" && rm -rf "$check"                   # once you're done
```

The build here also builds the kernel, and it refuses to keep a kernel whose files differ from the downloaded one's, so a build that finishes has the published kernel's bytes ([downloading the published base](../internals/images.md#downloading-the-published-base)).

## More on staying safe

- [Network tiers](network.md): choosing a VM's tier, allowlists, logs and secrets.
- [.git protection](git-protection.md): what the lock stops, what still works and what it doesn't cover.
- [Attack vectors](attack-vectors.md): common attacks one by one, and what devvm does about each.
- [How it works › Security model](../internals/security.md): how devvm keeps each of these promises.
- [How it works › Processes](../internals/processes.md): what each of devvm's processes on this machine holds and how it's confined.
