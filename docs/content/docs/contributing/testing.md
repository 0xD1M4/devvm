---
title: Testing on other hosts
explainer: Run devvm's tests on Linux, x86_64 and other hosts
weight: 1
---

For contributors. The everyday tests, CLI tests and end-to-end tests are in [Contributing](tests.md#end-to-end-tests), and how to raise a package's coverage baseline is in [Coverage](tests.md#coverage); this page is about running them on a host other than your Mac.

## What's platform-specific

The same code and tests run on macOS and Linux; what differs is behind build tags in `internal/platform` and the backend's own checks:

| | macOS | Linux |
| --- | --- | --- |
| VMs | Lima on Apple's Virtualization framework (`vz`) | Lima on QEMU with KVM |
| Mounts | virtiofs | 9p, one mount per share per guest |
| Project VM disks | APFS copy-on-write clones of the image's | qcow2 overlays of the image's |
| Confined tiers | the VM's Lima process under a macOS sandbox | QEMU's `restrict=on` and a `guestfwd` to the proxy |
| `.git` protection | locked with `chflags` | read-only in QEMU's namespace, or, where the kernel refuses it, watched, and devvm says so ([details](../safety/git-protection.md#linux-hosts)) |
| Set-id files | dropped by virtiofs | reach the host: new VMs check for them |
| Tokens | the Keychain | files only you can read, in `~/.local/share/devvm/secrets/` |
| The CA | kept out of Time Machine | no backup to keep it out of |

The end-to-end tests check each side where they run: on Linux, the `.git` protection checks look at QEMU's namespace and what root in the VM can do, or, on a host whose kernel refuses the namespace, that it's off and devvm says so, and the Keychain check is left out. The CLI tests run as on a Linux host that can't pin (`DEVVM_PINS`), whatever the host's kernel allows, and the unit tests that pin for real (`TestRunPinned`, `TestProbePin`) run only on a Linux host that allows it.

On macOS, the end-to-end tests also need OpenSSL as `openssl`, because its CA checks serve HTTPS with `openssl s_server`, and the LibreSSL that macOS ships as `/usr/bin/openssl` cuts the VM's OpenSSL client off mid-request. Install it with `brew install openssl@3`, then put `$(brew --prefix openssl@3)/bin` first on your `PATH`, because Homebrew doesn't link it into its own `bin`. On Linux, `openssl` is OpenSSL, and Ubuntu's images have it installed, as `ca-certificates` needs it.

Before it builds anything, the runner checks every command of this machine's that the chosen sections use. It always checks `limactl` and `pkill`, and each section lists the others it needs in `tests/e2e/sections_test.go`, such as `git`, `openssl`, which must be OpenSSL and not LibreSSL, OpenSSH's `ssh`, `ssh-agent`, `ssh-add` and `ssh-keygen`, `tar`, `ps`, `lsof` on macOS or `ss` on Linux, and `python3`. When any of them is missing, e2e lists each one with the command that installs it, through Homebrew on macOS or `apt-get` or `dnf` on Linux, and stops. It needs Go too, or mise, which installs the repo's pinned Go.

## Linux hosts

Test in a Lima VM with nested virtualization, which needs an M3 or newer and macOS 15 or newer. Give it a Lima home of its own, so its VMs stay apart from yours:

1. Make it from Lima's Ubuntu template, with nested virtualization, room for nested VMs, its user at uid 1000, and only the repo mounted, read-only:

   ```sh
   REPO=$(pwd) && cd /tmp
   export LIMA_HOME=~/.lt-linux-go
   limactl create --name=linuxhost --tty=false --vm-type=vz --cpus=8 --memory=16 --disk=150 \
     --containerd=none --set '.nestedVirtualization=true | .user.uid=1000' --mount "$REPO" template:ubuntu-24.04
   limactl edit --tty=false --set '.mounts=[{"location":"'"$REPO"'","writable":false}]' linuxhost
   limactl start --tty=false linuxhost
   ```

   Run it from the main checkout of the repo, which the VM mounts at the same path, and not from a git worktree. A worktree's `.git` is a file that points into the main checkout's `.git` folder, outside the mount, so git in the VM can't read it, and the VM's only mount goes when the worktree does. `--mount` alone keeps the template's home mount, hence the edit. Lima gives the VM's user your Mac's uid unless `user.uid` sets another, and a Mac's first user has uid 501. Most Linux hosts' first user has uid 1000, and so does the user that some container images ship, such as the `ubuntu` user of Ubuntu's images. With the VM's user at uid 1000, the end-to-end tests' `from` section meets that clash, as devvm does on most Linux hosts.

2. Inside it, install the packages, then Lima and mise from their release tarballs, each checked against its release's checksums (`SHA256SUMS`, `SHASUMS256.txt`) with `sha256sum -c`, and add yourself to the `kvm` group:

   ```sh
   sudo apt-get install -y qemu-system-arm qemu-utils qemu-efi-aarch64 virtiofsd build-essential git curl jq rsync
   sudo usermod -aG kvm "$USER"
   ```

   Then restart the VM, so a fresh login has the group.

3. Copy the repo into the VM's home, so the read-only mount stays untouched, install the pinned tools and run the gate, then the end-to-end tests:

   ```sh
   rsync -a --delete /path/to/your/checkout/ ~/devvm/ && cd ~/devvm
   mise trust && mise install
   mise run fmt && mise run lint && mise run test
   mise run e2e -- --from
   ```

   The copy keeps the checkout's `.git` folder, which the gate needs, because `mise run lint` finds the shell scripts it checks with `git ls-files`, and the docs' build reads each page's git information (`enableGitInfo`). A copy without `.git`, such as one that `git archive` makes, fails the lint. To test a branch that a worktree has checked out, commit it, and clone that branch from the main checkout instead of copying the checkout, because a worktree's branches are the main checkout's too:

   ```sh
   rm -rf ~/devvm && git clone --branch BRANCH /path/to/your/checkout ~/devvm && cd ~/devvm
   ```

   A clone has only what's committed, so commit a change before you test it this way.

The first `--from` run builds every image and takes about half an hour on an M3 Max. Later ones reuse them, because every section but `tools` uses the pinned shared tools' versions and `--from` images, and those images stay valid until `scripts/bump.sh e2e-tools` or `scripts/bump.sh e2e-from` moves a pin ([end-to-end tests](tests.md#end-to-end-tests)). Stop the VM when done (`limactl stop linuxhost`); it keeps its images for the next run.

Gotchas of this setup:

- The Linux host's home and its VMs' homes are both `/home/<user>.guest`, so a file under `$HOME` in a VM isn't proof of a mount: the end-to-end tests check the VM's mounts list instead.
- A VM booting while another one works boots degraded and its downloads time out: the end-to-end tests stop a VM it's done with before starting the next.
- minisign, for signing releases, has no linux/arm64 build, so mise skips it there.

## x86_64 hosts

These need real x86_64 hardware, or an x86_64 VM on such hardware with nested virtualization. An emulated x86_64 VM on a Mac (`--arch=x86_64`, QEMU TCG; Lima needs its `lima-additional-guestagents`) runs the unit tests, but VMs nested in it crash in their firmware.

A bare-metal x86_64 Linux host, such as Fedora 43 with SELinux enforcing, runs the gate and `mise run e2e -- --from` as the [Linux host above](#linux-hosts) does, from a clone of the repo, and it can run `--slots 3` ([slots for each host](#slots-for-each-host)). Those runs check the x86_64 side of what devvm builds: the `_amd64` pins of base, every layer and feature, the shared tools' `linux-x64` lock entries and their checksums, `--from`'s conversion, whose VM reads its scripts over 9p, and the confined tiers through `devvm _qemu` and `qemu-system-x86_64`.

The tests don't cover the release itself, so check it by hand on that host. Build the archives with `scripts/release.sh --head`, with `DEVVM_MINISIGN_KEY` and `DEVVM_MINISIGN_PUB` naming a test key so the signature is checked too, and install `devvm-<version>-linux-amd64.tar.gz` from them in a throwaway `HOME`, as [maintaining](maintaining.md) shows, with `main --yes` in place of `main --no-deps`. With only the system's folders on `PATH`, the script finds no Lima, so it installs Lima's latest release into that `HOME`'s `~/.local`. When the host already has QEMU and access to `/dev/kvm`, nothing it runs needs sudo. Then run the installed `devvm --version` and `devvm doctor`, and check with `file` that the binary is statically linked.

devvm hasn't been tested on an Intel Mac. Its release has a `darwin-amd64` archive, and that binary runs under Rosetta on Apple silicon, but nobody has run the tests or a VM on Intel hardware.

GitHub's Linux runners are x86_64 with KVM, and the E2E workflow (`.github/workflows/e2e.yml`) runs `mise run e2e -- --only project` on one as a trial. Start it from the repo's Actions tab, with Run workflow on the E2E workflow, because it has no other trigger yet. It installs QEMU, gives the runner's user `/dev/kvm` as Lima's own CI does, installs Lima at a pinned version checked against its checksum, and runs the section up to three times. It caches Ubuntu's cloud image under the release that the end-to-end tests pin, and the built images under a hash of `assets/`, `tests/e2e-mise.lock`, that release and Lima's version, because devvm's image keys are only known once it builds. When the run fails, it uploads the e2e logs, devvm's run logs and each Lima instance's serial logs as the `e2e-logs` artifact.

## Slots for each host

`mise run e2e -- --slots N` runs the end-to-end sections in N sandboxes at once ([slots](tests.md#slots)), and each slot runs its own VMs, up to three at a time in the link section. How many slots a host can run depends on its cores and memory:

| Host | Slots |
| --- | --- |
| A bare-metal Linux host with 32 cores and 124 GB of memory | 3 or 4 |
| A Mac | 2 |
| A Linux host nested in a VM, such as [the Linux host above](#linux-hosts) | 1, the default: a VM booting while another one works boots degraded there |

A Mac clones the images it gives each slot, because `/tmp` and your home folder are on the same APFS volume. A Linux host reflinks the Lima instances in your home folder when its file system can, as XFS made with `reflink=1` and Btrfs can, but a `/tmp` on tmpfs can't reflink, so there each slot other than slot 0 builds its own tool images. Every slot keeps its images between runs, so only its first run builds them.

## End-to-end tests in Go

The end-to-end tests are in Go, in `tests/e2e`, a file for each section. That package builds only with the `e2e` build tag, and its `TestE2E` is the run.

### Running the runner

`mise run e2e` runs `TestE2E` from `tests/e2e`, with the run's flags after `--`. You can also run `go test` yourself from that folder:

```sh
mise run e2e -- --only gc
cd tests/e2e && CGO_ENABLED=0 go test -tags e2e -count=1 -timeout 0 -run '^TestE2E$' -args --only gc
```

Run `go test` from `tests/e2e` without naming a package, because only then does `go test` show the run's lines as they come, and in a package list it holds them until the package ends. `TestE2E` refuses any `-timeout` but `0`, because `go test`'s default of 10 minutes would end a long section in the middle of a check, and `-count=1` keeps `go test` from showing a cached result. The run's flags, which [Contributing](tests.md#end-to-end-tests) lists, come after `-args`. `--reuse` keeps the VMs that a section makes with `Reuse` for the next run, which takes each one as it finds it when it's still running, so iterating on one check doesn't launch its VM again.

The runner uses a sandbox for each slot, with its own fixed ports, it refuses your real Lima home, and it builds devvm from the checkout into `src-go` in the sandbox's state folder, as a test build with its files embedded. It writes a `config.toml` that chooses base's features, so nothing asks, and puts the pinned tool lock in place, after checking the lock's first line. Base starts from the dated Ubuntu release in `e2eUbuntuRelease` (`tests/e2e/sandbox_test.go`), which `scripts/bump.sh e2e-ubuntu` moves. The runner takes the slot's lock, a symlink to its pid, and it deletes only the VMs, files and project folders that it made, which include any VM whose folder is in one of the run's project folders, even one that a failed check made without registering it. Before the first section, it stops with a setup failure when the slot's Lima home has a project VM that an earlier run left, unless `--reuse` keeps them, and it prints the commands that delete each one and its state folder. Before anything else, it names each host command that the chosen sections need and this machine lacks, with what installs it. Its lines are each section's `== name` heading, then `PASS`, `FAIL`, `SKIP` or `RETRY` with `[n/N]`, the check's title, its time, the run's time and the time left. A heartbeat every minute shows the newest line of the check's output or devvm's run log, and the run ends with a summary line. It keeps each section's times in slot 0's timings folder, under its tier, and beside them a checksum of `tests/e2e`'s Go files, so a section's check count is compared only with a run of the same Go files. With `--slots`, it plans, seeds and runs the slots, each slot a run of the same test binary, and it adds up their results. On macOS it seeds each slot with APFS clones (`clonefile`), and on Linux with reflinks. With `--newest-base`, its last lines name the release Ubuntu lists as its newest and the one devvm pinned, and a failure is named as upstream drift.

Each check's time limit is three times its longest time in its section's last complete run, and the steps between two checks get an hour. Each command a check runs is in a process group of its own, and when the check's time runs out, the group gets TERM, then KILL 30 seconds later. The check then fails with the heartbeat's last line, and the run goes on to the next check. The runner's own tests, the `TestHarness` tests, need no VM, and `mise run test` runs them with the `e2e` tag.

### Writing a check

A section is a function that takes the running section, `*S`, and calls `s.Check` once for each check:

```go
s.Check("gc deletes a tool image no VM uses, with its record", func() error {
    if Exists(old) || Exists(old+".json") {
        return errors.New("the old tool image or its record is still there")
    }
    return nil
})
```

The check passes when its function returns nil. Its title is its key in the timings, so a changed title starts its times again: give a new check a title that says what it proves. When a check fails, the runner prints its error, each line led by `failed:`, and then the last 5 lines that its commands printed, or as many as `Tail(n)` asks for. It also copies every proxy log in the sandbox that has lines, each VM's and each build's, into `proxy-logs/` in the sandbox's state folder, because the run deletes the VMs and builds that wrote them, and it prints that folder and the last 5 lines of each log written since the check began. The next run empties `proxy-logs/` before its first check. A check that the run has nothing for is `s.Skip(title, why)`, which counts it, so that runs compare their counts.

The commands a check runs go through the section, so that they run in the sandbox's environment and within the check's time limit, and their output goes into the check's log:

| Helper | What it runs or reads |
| --- | --- |
| `s.Devvm(dir, args…)`, `s.DevvmNames(dir, args…)` | the run's devvm in `dir`, with no input; `DevvmNames` in names mode (`DEVVM_MESSAGES=names`) |
| `s.Msg(name, "k=v"…)` | a message's text, from `devvm _msg`, so a check never repeats its wording |
| `s.Limactl(args…)`, `s.InVM(vm, script)`, `s.Status(vm)` | `limactl` in the sandbox's Lima home, a script in the VM's login shell with no input, and a VM's status |
| `s.Run(Cmd{…})` | any command, with its own folder, input or variables |
| `s.NewProject(name)`, `s.Launch(dir, input, args…)`, `s.Reuse(name, input, args…)` | a new project folder, deleted at the end, and devvm launched in a folder, its VM recorded for the cleanup |
| `s.Paths.State(vm)`, `s.Paths.VMOf(dir)`, `s.Paths.VMDir(vm)` | a VM's `vm.json`, flattened as the CLI tests' `vm_state` does, the VM a folder has, and its folder |
| `s.Paths.KeysOf(image)`, `s.Paths.Record(key, field)`, `s.Own(image)` | an image's keys and records, and its images made the run's to delete |
| `s.Layer(name, script)`, `s.Paths` | a layer of the run's (`e2e*`), deleted at the end, and the sandbox's folders |
| `s.Golden(name, args…)` | with `--golden`, a [golden fixture](#golden-fixtures) captured from what `args` printed |
| `s.GoE2E(test, pkg, "VAR=value"…)` | a Go test in `internal/pkg` that needs a real VM, such as `TestE2EExecQuoting`, with its variables in its environment and never in a process's arguments |
| `s.Until(timeout, fn)`, `Settle` | a wait for what the check looks for, trying each second, and the one fixed wait, before looking for something that must not have happened |
| `s.Port(p)`, `s.Defer(fn)` | one of slot 0's fixed ports as this slot has it, and a cleanup of the section's own |

Three options change how a check runs. `Flaky(reason)` marks a check that's known to flake: when it fails, the runner shows its output and runs it once more, and only a second failure fails it. Its result says `retried once`, and its timings line and the summary say so too, and every other check fails on its first failure. `Builds()` marks a check whose own command can build base or a `--from` base, so it gets at least an hour. `Needs(backend.FeatureLink)` names the backend features that a check proves: on a backend that has one of them neither natively nor emulated and reviewed, as `devvm doctor --json` shows its features, the check is skipped and counted, so a check is written once for every backend that has its features. A section whose every check proves a feature takes it once with `s.Needing(...)`, as link takes `FeatureLink`, nix `FeatureNixLayer` and `--from` `FeatureFrom`, and a section's own checks of the docker or nix layer and of ports name theirs with `Needs`.

### Adding a section

Each section is a file of its own in `tests/e2e`, such as `gc_test.go`, so sections can change at the same time without touching each other's files. A new check goes in its section's function, where its setup steps run, because a check's time counts from the end of the one before it. To add a section:

1. Write `<section>Section(s *S)` in `tests/e2e/<section>_test.go`.
2. Add it to `sections` (`tests/e2e/sections_test.go`), in the order the run runs it, with a guess of its time for `--slots` to place it before it has run, and the host commands it needs beyond `limactl` and `pkill`, each with what installs it.
3. Run it with `mise run e2e -- --only <section>` on a Mac and on a Linux host, and check that each check passes.

A helper that more than one section needs goes in the harness's files, beside those above, so that every section shares one copy, and a fixture that two sections share, such as an image, stays in the sandbox's cache. These are the ones the sections share so far, each with what it does in a shell's terms:

| Helper | What it does | In a shell |
| --- | --- | --- |
| `s.Start(Cmd{…})`, `Proc` | runs a command in the background, past the check that starts it, in a process group of its own, until `Stop` or the run's end, with its output in `Out` and never in the check's log | `cmd &` |
| `StartCorp(s)`, `Corp` | starts a company proxy, a `devvm _proxy` on `127.0.0.1` at slot 0's port 18766 as the slot has it, with a password of its own, allowing any host, and waits for it to listen; `Env` gives a command `HTTPS_PROXY` and `HTTP_PROXY` with its password, `Saw` looks for one of its events, and `Addr` is its address without the password | `corp_start`, `corp_stop` |
| `WriteProxyConfig(s, file, proxy.Config{…})` | writes a config for `devvm _proxy -config`, mode 600, with the proxy's own `Config` type | `proxy_config` |
| `NewCA(s)`, `CA` | makes the run's throwaway CA once, with a server certificate for `host.lima.internal`, `localhost` and `127.0.0.1`; `Trust` and `Untrust` put it in devvm's CA folder and take the folder away, `Serve(port)` serves HTTPS with it on every address until `StopServing`, `Sign` makes another server certificate, and `GoneFrom(s, vm)` checks that a VM keeps none of devvm's CA files | `e2e_ca`, `ca_serve`, `ca_stop`, `ca_gone` |
| `NoLeak(secrets, paths…)` | fails when a regular file under the paths holds one of the secrets, or can't be read, reading only where each file has data, as `SEEK_DATA` and `SEEK_HOLE` find it, so a VM's sparse disk takes seconds, and naming the file but never the secret; every check that a secret is in no file on this machine uses it | `no_leak` |
| `GuestHasNone(s, vm, secrets, dirs…)` | fails when a file under the folders in the VM holds one of the secrets, searched as root, the secrets on `grep`'s input | `sudo grep -rqsFf /dev/stdin` |
| `WatchProcs(s)`, `ProcWatch`, `ProcsHave(s, secret)` | samples every host process's command line every 0.1 s until `Stop`, into a file of the sandbox's, and `Saw` looks for a secret in the samples, while `ProcsHave` looks in one sample taken now; a check that reads either is `ProcsFlaky()`, as a listing can catch a short-lived process mid-start | `ps_watch`, `ps_unwatch` |
| `s.Paths.ToolVersion(tool)` | the tool's version in the shared tools' lock | `lockv` |
| `s.Paths.RunLogs()`, `s.Paths.RunLogHas(line)` | devvm's run logs by name, the one reader of that folder, and whether one of them has the line, whole: what a build's script printed | `logs/runs/*.log`, `grep -qx` |
| `MountLine(s, vm)`, `MountsOf(s, vm)` | the host folders a VM's Lima config mounts, each with a space after it, or one a line | `limactl list --format '{{range .Config.Mounts}}…'` |
| `HasLine`, `CaptureLine`, `ExitStatus` | whether text has a line, whole; the first group of the first line a regular expression matches; the exit status a command's error says | `grep -qx`, `sed -n 's/…/\1/p'`, `$?` |
| `launchWith(s, dir, env, args…)`, `devvmCmd(s, dir, input, env, args…)` | `Launch` and devvm with variables of their own in devvm's environment, such as a fake token, a `HOME` of the section's or `NoDocker`'s `PATH`, never in its arguments | `HOME=… "$D"` |
| `vmHas(s, vm, login, script, secrets…)`, `vmGrep(s, vm, script, re)` | whether what a script prints in the VM holds one of the secrets, or matches `re`, looked for in the VM with the secrets on its shell's input, so neither they nor what the script printed reach the check's log | `in_vm … \| grep -qF` |
| `limaListens(s, proto, port)`, `loopbackOnly(s, port)` | whether Lima's own processes listen on a port of this machine, and whether what listens on one listens on loopback alone, with `lsof` on macOS and `ss` on Linux | `lima_listens`, `loopback_only` |
| `DevvmIn(s, dir, input, env, args…)`, `OwnVM(s, vm)` | runs `devvmCmd`'s command, and makes a VM that a step launched the run's, so that the cleanup deletes it | `(cd DIR && VAR=… "$D" …)` |
| `SaidLine(out, msg)`, `FirstLine`, `LastLine`, `tailLines(text, n)`, `Trim` | whether one of output's lines is one of a message's, a message's first or last line, text's last lines, and output without its trailing newlines | `grep -qxF "$(m …)"`, `head -1`, `tail -n`, `$(…)` |
| `Listed(s, vm)`, `Locked(s, file)`, `Procs(s)`, `Forwarders(s, vm)` | whether `limactl` lists a VM, whether a file has macOS's user immutable flag, every host process's command line, which stays out of the check's log as `WatchProcs`'s samples do, and a VM's port forwarders here | `limactl list -q`, `ls -lOd`, `ps -axww`, `pgrep -f '[_]ports -vm VM '` |
| `Reaches(s, addr)`, `ReachesWithin`, `Answer(s, addr)`, `Local(port)`, `Local6(port)` | whether something takes a TCP connection on an address, at once or within a time, and what a connection reads before it closes, within 2 seconds | `nc -z`, `nc -w 2` |
| `transparentRuns(s, vm, dir, title)`, `fromTransparent(s, vm, dir, title, env)` | the checks of [transparent mode](../internals/network.md#tools-that-skip-the-proxy) in a confined VM on any base: its service and listeners, names, curl without proxy settings to an allowed host and a blocked one, another port refused; `fromTransparent` puts a `--from` VM on the allowlist tier for one start first | `in_vm 'curl --noproxy …'` |
| `withoutTransparent(s, vm, fn)`, `dnsAnswers(sentinel, servers…)` | runs `fn` with the VM's transparent mode stopped, as root could stop it, checked first, then starts it again; a script that asks each server for `example.com` over UDP and TCP and passes when none answers, or, with `sentinel`, when the answer is the stand-in address with TTL 0 | `systemctl stop devvm-transparent`, `python3` |
| `HostProgram(s, addr, answer)` | a program on this machine that holds a port, every IPv4 address with `:port`, and answers each connection with `host-program` or accepts none | `perl -MIO::Socket::INET` |
| `LimaServe(s, vm, ports…)`, `VMSay(s, vm, addr, port, word)`, `LimaBoot(s, vm)` | starts servers in a VM, on every address or on one address with a word of their own, and reads the VM's boot's ID | `lima_serve`, `vm_say`, `lima_boot` |
| `PortsLive(s, dir, vm, port, serve, boot)`, `HostPortKept(s, dir, vm, port, control, serve)` | checks that `devvm ports add` and `rm` apply to a running VM at once without a restart, and that a listed port a program here holds stays its own until it's freed | `ports_live`, `host_port_kept` |
| `TTYRun(s, dir, input, args…)` | runs a command on a terminal of its own, `script` on macOS and Python's pty on Linux, and types the input once a `[y/N]` or `[Y/n]` question shows | `tty_run` |
| `WatchSees(s, vm, dir, by, nested)`, `WatchMisses(s, vm, dir)` | runs a file watcher in the VM and checks which changes, made in the VM or on this machine, it sees | `watch_sees`, `watch_misses` |
| `SSHAgent(s, sock)`, `KeyComments(out)`, `RfwdLinks(s, host, sock, ssh…)` | starts a throwaway `ssh-agent`, reads the keys' comments from `ssh-add -l`, and checks that a VM's sshd binds remote forwards only on links' addresses | `ssh-agent -a`, `awk '{ print $3 }'`, `rfwd_links` |
| `ExecQuoting(s, vm)`, `ServeDesktop(s, dir, args…)`, `Desktop` | runs `TestE2EExecQuoting` on a VM, and runs `devvm desktop --no-open` in the background until it says where the desktop is, which `View` checks with `TestE2EDesktop` and `End` ends with Ctrl+C | `go_e2e`, `desktop_serve`, `desktop_view`, `desktop_end` |
| `Note(s, format, …)` | adds a line of the check's own to its log, which a failure shows among its last lines | a check's `echo` |
| `SetState(s.Paths, vm, key, json)` | sets a dotted key of a VM's `vm.json` to a JSON value by hand, as nothing devvm runs would, keeping the rest | `vm_set` |
| `NoDocker(s)`, `DockerCalls(s)` | a `PATH` with a docker first on it that's installed but not running, which logs what devvm asked it to the file `DockerCalls` names | `nd` |
| `NewestLog(s.Paths)` | devvm's newest run log, the last devvm's | `newest_log` |

A secret that a check looks for is never in a process's arguments, where other users can see it. The company proxy's password is in its config file and in the environment of the commands that `Env` is given to, and each helper above takes a secret as a Go value, so it reaches `grep` on its input and is never on a command line.

## Test builds

The tests run a test build of devvm, which is one made with `-ldflags "-X github.com/devvmhq/devvm/internal/testbuild.testBuild=yes"`, as the end-to-end tests and the CLI tests make theirs. Only a test build reads the environment variables that stand in for what devvm would find on this machine. Releases (GoReleaser, the Homebrew formula) don't set the flag, so a release ignores every one of these variables, whatever its environment says. devvm reads them in one place, `readOverrides` in `internal/cli/overrides.go`, into an `Overrides` struct, and passes each one to the package that uses it:

| Variable | Stands in for |
| --- | --- |
| `DEVVM_HOST_MISE` | devvm's pinned and checked mise on the host |
| `DEVVM_TOOL_SLOTS` | `backend.MaxToolSlots`, the most tool images that build side by side, which the host's memory, CPUs and free space lower further |
| `DEVVM_KVM` | Linux's `/dev/kvm` |
| `DEVVM_UBUNTU_URL` | `https://cloud-images.ubuntu.com/releases/resolute`, where devvm finds Ubuntu's dated releases and downloads the cloud image from. A `file://` address is read from disk, and devvm copies the image into its own folder as it does a download |
| `DEVVM_LIMA_TEMPLATES` | the folder of Lima's own templates beside `limactl`, whose cloud images `devvm gc --caches` never frees from Lima's cache: the CLI tests' stub `limactl` has none |
| `DEVVM_UBUNTU_RELEASE` | the newest dated release, which devvm pins base to: the end-to-end tests pin their own, `e2eUbuntuRelease`, so its images stay cached between runs, and devvm checks it as it does the newest |
| `DEVVM_UNREVIEWED` | the refusal of unreviewed emulations ([unreviewed emulations](#unreviewed-emulations)) |
| `DEVVM_SSH_PORTS` | the 17 ports every browser refuses, which VMs' ssh comes from (`ports.SSHPorts`). It's a comma-separated list of the CLI test sandbox's own ports, so sandboxes running at once never share them |
| `DEVVM_TEST_CPUS`, `DEVVM_TEST_MEMORY_GIB`, `DEVVM_TEST_FREE_GIB`, `DEVVM_TEST_LIST_TIMEOUT` | this machine's size and how long devvm waits for a backend's listings ([a host of any size](#a-host-of-any-size)) |
| `DEVVM_PIPED_ANSWERS` | a terminal to answer questions in: with `1`, each question reads its answer as a line of input that isn't a terminal, without its prompt, where devvm would refuse it |
| `DEVVM_VOLUME` | the volume of every folder, such as `uuid:…`, in place of `diskutil`'s on macOS and the file system's ID on Linux, as devvm records and matches it when it makes, launches, adopts, moves, deletes or lists a VM, so a script needn't depend on the real one, and `fail` makes each lookup fail |
| `DEVVM_HISTORY_MAX` | the 2 GiB that an export of agents' history holds at most, in bytes, so a script whose VM writes an export without end reaches the cap at once |
| `DEVVM_CLIP_TOOLS` | where devvm paste finds the clipboard tools: macOS's `/usr/bin/osascript` and `/usr/bin/pbcopy`, and `wl-paste`, `wl-copy` and `xclip` in Linux's system folders, so the tests' stand-ins run in their place |
| `DEVVM_PASTE_WAIT` | how long devvm paste waits for its script in the VM, in seconds, in place of 10 minutes for a write and 2 for a count or a delete, so a script whose VM never answers reaches the limit at once |

The settings that the [environment table](../using/settings.md#environment) lists, such as `DEVVM_LIMA_HOME`, `DEVVM_SECRET_SERVICE` and `DEVVM_NO_TOOL_CHECK`, are yours to set, so every build reads them. Sandboxes for manual runs that have data folders of their own but share one `DEVVM_LIMA_HOME` lock only their own shared tools, so don't build shared tools or run `devvm gc` in two of them at once: either can delete a build VM that the other is still using ([building tools](../internals/images.md#building-tools)).

## Tests on real Lima

Most Go tests run the `limactl` stub, which can't tell whether real Lima accepts what devvm gives it. The tests in `internal/backend/lima/real_test.go` run the real `limactl` instead, on dummy instances, as Lima's own tests do. A dummy instance's image is a small local file, so it can't boot, but `limactl` still creates, clones, edits, lists and deletes it. The tests run in a sandbox of their own, with a Lima home under `/tmp` and a `HOME` of their own, so they never touch your VMs or your Lima home, and they never start a VM. They run in `mise run test` wherever `limactl` is on `PATH`, and where it isn't, they skip and say why.

Each test walks through `scenario`, which makes every kind of Lima config devvm makes, through the same code devvm runs. It makes base from Ubuntu's image and from a `--from` conversion, a layer, the shared tools' build VM, the conversion's VM, and a project VM with its mounts, ports, size and environment. Then it makes the edits that a build's start makes, and those of the project VM's starts: its first start, a confined start with the proxy's password that changes its agents' folders, agent forwarding and size in the same edit, and an open start and one with no network. In the end it deletes everything. `TestLimaConfigsValid` runs `limactl validate` on every instance's `lima.yaml` after each step. That covers the proxy's password too, which devvm writes into `lima.yaml` itself, so `limactl edit` never checks it.

`TestLimactlStubContract` in `contract_test.go` keeps the `limactl` stub in `internal/stubtest/stub` honest, because the CLI tests and most Go tests trust it to act as Lima does. It runs `scenario` twice, once through the real `limactl` and once through the stub, and after each step it compares every instance as devvm reads it from `limactl list --json`. It compares the order of the instances, each one's status, size, mounts, agent forwarding, ssh port and networks, and the edits each kind of start would make to it. When Lima and the stub differ, the test names the step and the fields that differ, and the stub gets fixed to match Lima.

## Golden fixtures

The golden fixtures are what the real tools printed, kept in `testdata/golden/darwin/` and `testdata/golden/linux/`, so the tests can check both devvm's parsers and the [stubs](tests.md#stubs) against real output on any machine. Each system's folder holds what its tools printed there:

| Fixture | The real output of | Captured from |
| --- | --- | --- |
| `limactl-version.txt` | `limactl --version` | `TestLimactlStubContract`'s run on real Lima |
| `limactl-list-stopped.json` | `limactl list --json` | the contract test's dummy instances, after the step that leaves the most |
| `limactl-list-running.json` | `limactl list --json` of a running VM | the `project` section's first VM |
| `qemu-img-info.json` | `qemu-img info -U --output=json` of base's disk | the `images` section, on Linux |
| `qemu-img-info-overlay.json` | the same, of a project VM's overlay disk | the `project` section, on Linux |
| `security-missing.txt` | `security find-generic-password` for an item that isn't there, and its exit status | the `images` section, on macOS |
| `tmutil-isexcluded.txt` | `tmutil isexcluded` | the `images` section, on macOS |

`mise run e2e -- --golden` captures them on a real machine, into the checkout, and you commit what changed. It runs the contract test with `STUB_GOLDEN` set to the system's folder for the dummy instances' fixtures, and runs the other commands itself, so a run needs the `images` section, and the `project` section for a running VM. Each fixture has this machine's home folder replaced with `/home/me`, the user's name with `me`, and the user's full name, the timezone and a VM's environment made up, so it holds nothing of yours. A capture isn't a check, so a run with `--golden` runs as many checks as one without, and a capture that fails says so and keeps the fixture it had. Run it on a Mac and on a [Linux host](#linux-hosts) after Lima or QEMU changes what it prints.

`TestGoldenLimactlVersion`, `TestGoldenLimactlList` and `TestGoldenQemuImgInfo` in `internal/backend/lima/golden_test.go` read every system's fixtures with devvm's own parsers, so a change in what the tools print that devvm would misread fails them on any machine. Each also runs the stub and checks that its output has the same form, or the same shape for JSON: every field the stub prints is one that the real tool prints, with a value of the same kind. For `limactl list --json`, the stub's output is its listing after the contract test's scenario. `TestGoldenSecurityTmutil` in `internal/platform` checks the stub's `security` and `tmutil` against macOS's fixtures the same way, on macOS.

## Unreviewed emulations

devvm refuses an emulated feature until its review passes, yet the review needs end-to-end checks of it. In a [test build](#test-builds), `DEVVM_UNREVIEWED` lets the ones it names through, as `backend:feature` pairs, comma-separated, each time with a warning (`backend_unreviewed_used`). A release ignores it:

```sh
DEVVM_UNREVIEWED=lima:ports-all devvm
```

It's for tests only, of an emulation before its review: none needs it now, as every emulation is reviewed. It never makes a feature a backend lacks usable, and `devvm doctor` still shows the feature `unreviewed`.

## The slim layout

devvm makes new images, new VMs and remakes in the [slim layout](design.md#the-slim-base), but for a `--from` base, which stays legacy, and the layout goes into each image's key, its record and each VM's `vm.json`, so slim images never take a legacy image's key. Lima builds the slim base, as [building the slim base](../internals/images.md#building-the-slim-base) describes, and makes slim VMs on it, whose disks each start makes again ([a slim VM's disks](../internals/lima.md#a-slim-vms-disks)), so a launch makes a new VM slim and a remake moves an existing VM, legacy or slim, to the slim base. It builds slim layers in slim build VMs and seals their disks ([slim layers](../internals/images.md#slim-layers)), and the shared tools build in the slim base as they do in a legacy one, under the same keys ([building tools](../internals/images.md#building-tools)). `devvm gc` keeps what slim VMs boot, and deletes the kernel bundles none boots ([gc on the slim layout](../internals/images.md#gc-on-the-slim-layout)).

Legacy VMs and images, which every release before 0.2.1 made and which users keep until they move them, still need tests, so a [test build](#test-builds) reads `DEVVM_LAYOUT`, and a release ignores it:

```sh
DEVVM_LAYOUT=legacy devvm build base   # a legacy base, as a devvm older than 0.2.1 built it
```

`DEVVM_LAYOUT` takes `legacy` or `slim`, which is devvm's own and the same as leaving it unset, and any other value stops a test build. A layout the backend doesn't build, such as a slim `--from` base, is refused before anything is made (`image_layout_unbuilt`).

- **The CLI tests** set `DEVVM_LAYOUT=legacy` in every script's sandbox, so most scripts' stub calls stay a legacy VM's, which hold for either layout. A script of the slim layout runs `slim_archive` and then `env DEVVM_LAYOUT=`, which gives it devvm's own layout, and one that needs a legacy VM beside a slim one sets `env DEVVM_LAYOUT=legacy` again.
- **The end-to-end tests** run on the slim layout, and `--legacy` runs their sections that hold for either layout on legacy VMs ([end-to-end tests](tests.md#end-to-end-tests)). The `slim` section makes slim VMs on real Lima and checks the guarantees of the slim base's [threat check](design.md#threat-check) that its VMs hold, as its list says, and the `upgrade` section makes legacy VMs with devvm 0.2.0-rc.1 itself.

A slim base pins a snapshot of Ubuntu's archive at its first build, the daily check for a newer kernel reads Ubuntu's live archive, and devvm's published base comes from its own releases, so six more variables of a test build stand in for Ubuntu's snapshot service, its live archive and its key, and for the published base's releases and keys, and the CLI tests never reach the network:

| Variable | Replaces |
| --- | --- |
| `DEVVM_SNAPSHOT` | the time the snapshot is pinned at, `20261128T000000Z` say, in place of the start of the hour before now |
| `DEVVM_SNAPSHOT_URL` | the snapshot service's archive, in place of `https://snapshot.ubuntu.com/ubuntu`. A `file://` folder works for the pin and the stubs, and a real build VM's apt needs `http://` or `https://` |
| `DEVVM_ARCHIVE_KEY` | a keyring file in place of devvm's copy of Ubuntu's archive key, which the snapshot's `InRelease` files and a recording's are checked against |
| `DEVVM_ARCHIVE_URL` | Ubuntu's live archive, which the daily check for a newer kernel reads, in place of your `ubuntu-mirror` and Ubuntu's own; a `file://` folder works |
| `DEVVM_BASE_URL` | where devvm's published bases are, an HTTPS server laid out as GitHub's releases, in place of `https://github.com/devvmhq/base`, which a release reads. Base is downloaded from it when it's to be made ([downloading the published base](../internals/images.md#downloading-the-published-base)). A test build without it downloads no base, so a test never reaches `devvmhq/base` unless it's given that address |
| `DEVVM_BASE_KEYS` | the base keys, as `ci=KEY cosign=KEY recovery=KEY`, in place of devvm's own in `packaging/keys`, which has none until the real ones are made, or `none` for no base keys at all, whatever `packaging/keys` holds |

The CLI tests point `DEVVM_SNAPSHOT_URL` at an empty folder, so a slim base that a script builds without `slim_archive` fails at once (`snapshot_unreachable`). The `slim_archive DIR` command makes a made-up archive in `DIR`, signed by a key of the test's own, with `internal/build/buildtest`, sets the four variables to it, and gives the stubs what a slim base's build hands back from it: the packages of a recording (`$STUB_DIR/packages-out.tar`) and the files of `build.sh out` (`$STUB_DIR/slim-out.tar`), whose 4 GiB template is a sparse entry of a few KB. Its live archive, `DIR/live`, has kernel 7.0.0-45.45. `slim_archive DIR TIME…` also makes a snapshot of each `TIME`, and what a kernel bundle's build alone hands back from it, for a script to copy into place before `devvm update` builds it: `$STUB_DIR/packages-TIME.tar`, `bundle-TIME.tar` and, with the full set of modules, `bundle-TIME-full.tar`.

## A host of any size

devvm reads this machine's CPUs, its memory and the free space on its disks when it fits base to the host, checks a size you give it, checks free space before a build or a new VM, and warns in `devvm doctor`. All of these reads go through `platform.Host`, so the CLI tests can stand in for a host of any size and pass the same way on a large Mac and on a small CI runner. In a test build, three environment variables replace what `platform.Host` reads:

| Variable | Replaces |
| --- | --- |
| `DEVVM_TEST_CPUS` | the number of CPUs |
| `DEVVM_TEST_MEMORY_GIB` | the memory, in GiB |
| `DEVVM_TEST_FREE_GIB` | the free space in GiB, on every disk |

Only a [test build](#test-builds) reads them, and a release ignores all three, so no variable can make devvm see more free space or more memory than this machine has. Each one that isn't set leaves the machine's own value. `internal/cli/script_test.go` sets a large host in every script: 8 CPUs, 16 GiB of memory and 500 GiB free, which is more than base asks for and more than any build checks for. A script that tests a small host sets its own values with `env`, as `small_host.txtar` does with 2 CPUs, 7 GiB and 1 GiB free:

```txtar
env DEVVM_TEST_CPUS=2
env DEVVM_TEST_MEMORY_GIB=7
! exec devvm size -g --cpus 3
stderr '^devvm: too_many_cpus have=2 want=3$'
```

To go back to the large host later in the same script, set the large values again, because an empty value leaves the machine's own. The fake host covers only size and free space. What differs between operating systems, such as Lima's disk floors on Linux, ports already in use, Docker on `PATH`, or tmpfs and 9p mounts, still differs, and the Linux CI job is what catches it.

## Any time zone

The tests pass in any time zone and on any date, because a test that compares times counts them from an instant it parsed or fixed, or works in UTC, and never sets `time.Local`. A testscript that needs an old file uses a date far in the past, such as `touch -t 202001010000`, and one that needs a file that stays new uses a date far in the future, such as an export named `20991231-235959`, so the scripts keep passing as the calendar moves on. CI runs `mise run test` on macOS in UTC and on Linux with `TZ=America/Los_Angeles`, which has daylight saving time, so a test that only passes in one zone fails in CI and not only on a laptop. To check a change the same way, run the tests with another zone, including one with an odd offset or a half-hour DST change:

```sh
TZ=America/Los_Angeles mise run test
TZ=Pacific/Chatham mise run test
TZ=Australia/Lord_Howe mise run test
```

## Fuzzing

devvm's fuzz targets use Go's built-in fuzzing, and each one checks a property of what it fuzzes, not only that nothing panics. `go test` runs only each target's seed inputs, the ones its `f.Add` lines give and the files in its package's `testdata/fuzz/<target>/` folder, so every run of the tests checks them. To fuzz one target on your machine, or to run one failing input again:

```sh
go test -run '^$' -fuzz '^FuzzNoProxy$' -fuzztime 2m ./internal/proxy   # fuzz one target for two minutes
go test -run '^$' -fuzz '^FuzzNoProxy$' -parallel 2 ./internal/proxy    # with two workers, on a busy machine
go test -run '^$' -fuzz '^FuzzUnpack$' -fuzzminimizetime 1000x ./internal/upgrade   # minimizing each new input in 1,000 runs
go test -run '^FuzzNoProxy/e9e4d242dc7b413a$' ./internal/proxy           # one input in testdata/fuzz/FuzzNoProxy/
```

When a target fails, `go test` writes the input that broke it to the package's `testdata/fuzz/<target>/` folder. Fix the code, add a test of the fix beside the code's other tests, and commit the input with them, because `go test` then runs it as a seed every time.

### The nightly run

The Fuzz workflow (`.github/workflows/fuzz.yml`) fuzzes every target for five minutes each night, eight targets at a time, and you can start it by hand from the Actions tab. It minimizes each new input in at most 1,000 runs (`-fuzzminimizetime 1000x`), because by default `go test` minimizes each one for up to a minute, and a target whose runs write files, such as `FuzzUnpack`, would spend its five minutes doing that. It finds the targets by reading each `func Fuzz` in the tests, so a new target is fuzzed without any change to the workflow, and the proxy's targets run first. A target's name must be its own across the packages, because the workflow names the target's artifacts and its line in the issue after it, and two targets of one name fail the run.

Each target starts from its corpus, the inputs that its earlier nights found reaching new code, so each night goes further than the last rather than starting again from the seeds. `go test` keeps a target's corpus in the `fuzz` folder of `GOCACHE`, and the workflow restores it from a cache of the target's own before fuzzing and saves it afterwards, whether the target failed or not. When a target fails, the workflow uploads the input that broke it as an artifact named `crash-<target>`, and it adds the input to the target's corpus, so the target fails on it again each night until the fix is on `main`.

The workflow keeps the failures in one issue, "Fuzzing found failing inputs":

- **It opens the issue** on the first night a target fails. The issue lists each failing target with its package and how its run ended, and links the night's run, where the `crash-<target>` artifacts are. A target whose job reported nothing also counts as failing.
- **It comments on the issue** when the failing targets change, so a new failure notifies you, and otherwise it only updates the issue's link to the latest run.
- **It closes the issue** on the first night every target passes, the inputs that failed included.
- **Only a run on `main` updates the issue,** so a run started on another branch never closes it. The fuzz jobs run the repo's code with read access alone, and the issue job, the only one that can write issues, runs none of it.

### What each target checks

The parsers of what a VM can write, its output and its files, and of what comes from the network fail closed, so they take only what their format allows, within its caps. A secret's value goes only where it's bound, and a redaction leaves no planted secret behind. The host readers' targets are differential, which means each one checks one reader against a frozen copy of how it read a host before devvm read every host in one form, and allows only the differences that [One form of a host](design.md#one-form-of-a-host) lists.

| Target | Package | What it checks |
| --- | --- | --- |
| `FuzzCursorFrames` | `internal/proxy` | A reply from a Cursor host, of any type, encodings, body and trailers, read in reads of any size, passes only what came, from its start. A Connect or gRPC stream passes whole messages alone, none over `frameMax` as it came or as it decompresses, so a gzip bomb is refused, and none holding a JWT's start once decompressed and, in JSON, with its escapes undone. Another body passes no JWT's start of up to `jwtWindow` bytes, and a trailer holding one never lets the body end cleanly. |
| `FuzzInject` | `internal/proxy` | Whatever a request's host, method, path and headers, each binding's value goes in only for a host the binding names, judged apart from the policy's matcher, in `NormHost`'s form, for a path and methods it allows. It goes in its own header alone, once, and only when exactly one of that header's values held its exact placeholder. Every other header stays as it came. |
| `FuzzParseBindings` | `internal/proxy` | A bindings file is read only at a version the proxy knows, with each binding's kind, path, methods and scheme ones it takes, and none of version 1 that a proxy of that version reads otherwise. A file that's read reads back as itself from what `Encode` writes. |
| `FuzzLinkList` | `internal/proxy` | A links list is read only at its version, and a host and port find only an entry that names them, at a link's address in `127.77.0.0/16` as `netip` writes it, whose socket is this VM's link's for that address and port. |
| `FuzzBrokerFrames` | `internal/proxy` | Whatever frame a child sends, the broker's read never panics, refuses a frame past 2 MiB without reading it, takes only a frame of a type the protocol's version knows, with its fields alone, and answers a request only with what its own config names: a value looked up with its own binding, a file of its own list, no link its list lacks, a token exchange at its own endpoints for its own VM, a lookup of a host name alone, and a connection only to an address that its own floor allows, never this machine's loopback or its own address, which no rule of its names. |
| `FuzzFrameStreams` | `internal/proxy` | Whatever stream of frames reaches either side, the broker answers each request with a frame of its ID and type and one of the protocol's error codes alone, the child takes no reply to a request it never sent, nor a second start, and both end at the first frame that breaks the rules or at the stream's end, never panicking or hanging. |
| `FuzzParseUpstream` | `internal/proxy` | A company proxy's URL is taken only as `http://`, with a host, a port that is one or none, and no path but `/` or query, and the upstream made of it has that host and port and Basic credentials only when it names a user. Its errors hold no more of the URL than its scheme. |
| `FuzzNoProxy` | `internal/proxy` | Each `NO_PROXY` entry sends directly only what it names: every host for `*`, addresses alone for an address or a CIDR, a name and the names under it, only those after a leading `.` or `*.`, and only the port an entry names. A list sends directly what any of its entries does. |
| `FuzzParseNarinfo` | `internal/proxy` | A narinfo is taken only when `cache.nixos.org-1` signed it, for the path asked for, and what the signature doesn't cover keeps to its forms: a NAR's URL named by its `NarHash` or `FileHash`, and sizes from 1 byte to 1 TiB. |
| `FuzzParseTokenRequest` | `internal/agentlogin` | A token request is read only as a form, or with no type, or as one JSON object alone, with no field named twice however its name is written, and its fields are what it sent. |
| `FuzzRedact` | `internal/agentlogin` | No secret planted in an agent's settings file, JSON or TOML, survives into the VM's copy, which reads back: a known key's shape as a value or among other words, a URL's password or query value, a value under a secret-looking key, an env or headers table's value, and a flag's argument. Claude Code's own settings in its top-level `env` stay, as Redact keeps them. |
| `FuzzCapture` | `internal/agentlogin` | Whatever an agent's token endpoint replies to whatever request, for every agent whose login devvm captures, the VM's reply is a JSON object holding none of the reply's tokens, and a reply that isn't captured leaves the store unwritten. |
| `FuzzSplit` | `internal/redact` | A password that `String` finds in a line, in a URL of at most the tail's length, never reaches the log when the line comes in parts of any size and is written after each part as far as `Split` lets it, as the run log writes it. |
| `FuzzStrip` | `internal/jsonc` | `Strip` keeps every offset, blanking bytes with spaces and keeping newlines, leaves JSON as it is, and, against `encoding/json`, makes JSON with comments, trailing commas and a byte order mark read as the same value as the JSON without them. |
| `FuzzParsePublicKey` | `internal/minisign` | A minisign public key is read only from one base64 line, alone or after its untrusted comment, as exactly its key ID and its Ed25519 key. |
| `FuzzCheck` | `internal/minisign` | A signature checks out only for the data its key's holder signed, and only with the trusted comment that was signed, exactly. |
| `FuzzKeysCheck` | `internal/minisign` | A manifest checks out only as the one signed, for the subject signed, and when at least two roles' files are each a signature of it by that role's own key. |
| `FuzzSumOf` | `internal/upgrade` | A file's hash in `SHA256SUMS` is the first field of the first line that is exactly a 64-character hash and the file's name, and such a line is always found. |
| `FuzzEntryName` | `internal/upgrade` | An archive's entry is taken only as the release's folder or as a regular file right in it, which lands in the folder `unpack` makes and nowhere else. |
| `FuzzUnpack` | `internal/upgrade` | `unpack` writes only regular files right in the folder it makes, `devvm` among them, each as the archive has it, `devvm` executable and the rest not, at most `unpackCap` in all and nothing outside the folder. An archive it refuses leaves no folder. |
| `FuzzParseHostKeys` | `internal/vmssh` | Each host key taken from what a VM shows is of a type ssh has, with no certificate, marker or pattern, in strict base64 of at most `keyMax` that names its own type, from a line of the VM's own, in order. Its line in the record is three fields, which read back as that key. |
| `FuzzParsePorts` | `internal/vmssh` | A forwarder's record, which other VMs' forwarders read, gives only ports that are ones, each an entry of its line, in order, and the ports it writes read back as themselves. |
| `FuzzParseCloneState` | `internal/vm` | A `--clone` VM's answer to the check is taken only whole: every repo asked for is gone or has its branches and status, within `cloneRefsMax` branches in all and `cloneWorktreesMax` worktrees a repo, each worktree once, at a clean path below the project folder, with a commit's name or none for its HEAD. Nothing taken is more than the answer. |
| `FuzzParseInit` | `internal/vm` | The VM's answer to its repos' setup names a seed as landed, or of another format, only when a line names that seed's path, and an old git only by what `git --version` prints, else as unknown. |
| `FuzzParseKept` | `internal/vm` | What a seed's apply kept, which devvm only shows, is the VM's own lines and names as it wrote them, none of them empty. |
| `FuzzParseLFSPointer` | `internal/vm` | A blob is taken as a Git LFS pointer only as the spec writes one, with its version line first and each line ended, one oid of 64 lowercase hex digits, which names its object's path, and one size of at least 0. |
| `FuzzHandshakeVM` | `internal/desktop` | The relay's handshake with the VM's VNC server succeeds only for version 3.8 or later, a list of security types that has None, and an OK result, and reads no more than those. It writes only version 3.8, then None, and None only from a list that has it, and its error, which goes in the log, stays short. |
| `FuzzHostSites` | `internal/proxy` | Each of the proxy's readers of a host reads it as its frozen copy did, except for the listed differences. |
| `FuzzClaudeHostSite`, `FuzzPromisorHostSite`, `FuzzPublicHostSite`, `FuzzRiskSites`, `FuzzCheckHostSite` | `internal/agentlogin`, `internal/vm`, `internal/from`, `internal/netpolicy`, `internal/secrets` | The other readers of a host, an MCP server's, a promisor remote's, `--from`'s registry's, `devvm network lock`'s and a secret's `--host`, read it as their frozen copies did, except for the listed differences. |
| `FuzzParseRule` | `internal/proxy` | A rule's text parses back to the same rule, a host rule never holds a space or a slash, and `ParsePolicy` marks a line a rule exactly when `ValidRule` takes it. |
| `FuzzRequest` | `internal/proxy` | A request target the proxy accepts is a plain host, and the allow command it suggests allows exactly that host and port. |
| `FuzzDenyBypass` | `internal/proxy` | A deny of `/gists/` and of `POST` holds however a request spells the path or the method. |
| `FuzzClientHello` | `internal/proxy` | Reading a tunnel's first bytes never hangs, a stream whose first byte starts a TLS record counts as TLS, and only a whole record of TLS's version is returned. |
| `FuzzTransparent` | `internal/proxy` | Whatever its first bytes, a transparent connection to a proxy whose policy allows nothing reaches nothing. |
| `FuzzNixPath` | `internal/proxy` | What `nixPath` takes is one of the cache's exact forms and names a file inside its folder. |
| `FuzzParse` | `internal/devcontainer` | A `devcontainer.json` refuses `${localEnv:…}` and `${env:…}`. The check reads each variable as devvm does, from `${` to the first `}` after it, so a nested one such as `${${localEnv:HOME}}` is left as text. Its environment variables are names and shell words the environment file holds as they are, and nothing it keeps has a NUL. |
| `FuzzParseRef` | `internal/from` | Any image reference parses into a tag without `/` or `:`, and a valid one parses the same once written out in full. |
| `FuzzRestrictNetdev` | `internal/backend/lima` | `RestrictNetdev` refuses, or returns at most one network, restricted, with nothing else changed. |
| `FuzzQuote` | `internal/shell` | A string that `Quote` quotes reaches a shell as itself. |

## Manual checks

What the end-to-end tests leave out, as it would change something of yours or needs something it doesn't have:

- **Screen Sharing on `devvm desktop`:** e2e speaks VNC itself (`TestE2EDesktop`), because it can't drive a window. In a VM made with `--layers desktop`, run `devvm desktop`. Screen Sharing opens and asks for the password devvm shows, and the Xfce desktop answers the mouse and keys. A wrong password gets refused. With Edit > Use Shared Clipboard on, text you copy on this machine doesn't paste in the VM, and with `devvm desktop --clipboard` it does. `~/.local/share/devvm/logs/runs/` has no line saying the relay doesn't know a message (`which the relay doesn't know`).

- **A VM's clock after this machine sleeps:** e2e can't sleep a Mac, and hosted CI can't either. With an open VM and an allowlist VM running, compare each VM's `date +%s.%N` over ssh with this machine's clock, halfway through the ssh round trip. Then sleep the Mac for over 30 minutes and compare again right after it wakes and 2 minutes later. Each VM stays within about 0.1 s of this machine, the same as before the sleep, and the clock catches up without NTP: chrony in the allowlist VM has never synced, yet it stays right, while chrony in each VM logs `Forward time jump detected!` after the wake. Before you sleep the Mac, check that `pmset -g assertions` shows `PreventSystemSleep 0`. An app running `caffeinate -s` on AC power turns a sleep into a dark wake where the CPU keeps running, so the VMs never pause and the check proves nothing. In a real sleep, a measurement you run every few minutes in the background leaves a gap.

- **workerd under `wrangler dev`, without proxy settings:** e2e stands in for it with curl and a static Go client, because npm's download of workerd would make the run depend on it. In a node VM on the allowlist tier with `devvm network allow api.open-meteo.com`, make a Worker whose `fetch` handler returns `fetch("https://api.open-meteo.com/v1/forecast?latitude=0&longitude=0&current=temperature_2m")`, then run `npx wrangler dev` and `curl localhost:8787` in the VM. It answers with the forecast, and `devvm network log` has `api.open-meteo.com:443` `without proxy settings`. With the host taken out of the rules, the Worker's `fetch` fails with the proxy's `403` or a certificate error, as workerd may not trust the VM's CA, and the log has the block. With `devvm network transparent off` and a launch, the `fetch` fails at once, and `wrangler dev`'s output has `Temporary failure in name resolution`. Run it from a folder in the VM's home, such as a copy in `~/wk`, because workerd's SQLite fails with `SQLITE_IOERR_SHMMAP` in the project folder on a Linux host's 9p mount.

- **`--from` an image only Docker has** (built locally, never pushed): it would build an image in your Docker. Build a small one (`docker build -t devvm-local-test .` from a `Dockerfile` with `FROM alpine:3`), run `devvm --from devvm-local-test` in a new folder, check the VM boots from it, then `devvm rm` and `docker image rm devvm-local-test`.
