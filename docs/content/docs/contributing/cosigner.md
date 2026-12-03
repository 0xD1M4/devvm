---
title: The co-signer
explainer: Set up devvm-cosign, the second builder, which signs and publishes releases
weight: 3
---

The co-signer, `devvm-cosign`, is the second of the two builders that sign each devvm release and each published base. It runs on a Linux machine of the maintainer's, and a systemd timer starts it every hour. CI builds each release and hands its files and its signature over as a workflow artifact, because CI's token can only read the repo. Each run, the co-signer downloads what CI handed over, rebuilds it with its own copy of devvm, and signs the manifest only when its build matches CI's byte for byte. Then it makes the GitHub release itself, uploads CI's files and both signatures, and publishes the release once two of the three keys signed it, then updates the Homebrew tap. CI can't make or publish a release, so only the co-signer, and the maintainer by hand, can, and the co-signer raises an alert for any release published since its state began that it didn't make, whatever its tag. Its code is `cmd/devvm-cosign` and `internal/cosign`, and its systemd units and install script are in `packaging/cosign`.

Releases go through CI and the co-signer once GitHub is set up for them, as [Setting up GitHub for releases](github-setup.md) lists, and until then `scripts/publish.sh --local` publishes them from the maintainer's machine, as [Releasing](maintaining.md#releasing) describes.

## What CI hands over

CI's release workflow, `.github/workflows/release.yml` by default (`release_workflow` in the config), runs for each pushed release tag, and uploads one artifact named `release`. The artifact holds `SHA256SUMS`, CI's signature of it, `SHA256SUMS.ci.minisig`, and every file `SHA256SUMS` lists, and nothing else, side by side, with no folders. The base workflow, `.github/workflows/base.yml` by default, uploads one artifact named `base` in the same way, with `base-index.json`, `base-index.json.ci.minisig` and the files the index lists in its own release, `base-<serial>`, but not those it lists in an earlier one, which are published already ([CI's base workflow](maintaining.md#cis-base-workflow)).

The co-signer reads the workflow's successful runs of this repo's own, never a fork's, through the Actions API. For a release, it takes each tag's newest run that the tag's push started. For a base, it takes the newest run on `main`, from the schedule or a dispatch, that has a `base` artifact: a run that decided to do nothing succeeds with no artifact, so it's passed over for the run before it, and only the newest 20 runs are looked at. What a run hands over isn't trusted for being CI's: CI's key has to have signed the manifest, and the co-signer's own build has to match it.

## What a run does

For each release CI handed over that the co-signer hasn't published, oldest version first, though a run builds only one release or base, and the next waits for the next run:

1. **Its version is newer** than every release the co-signer has signed, or it's one it signed already, with the same `SHA256SUMS`, because the run that signed it stopped before publishing. An older version, or a second `SHA256SUMS` for a version it signed, is refused, because that's an old or another release replayed, and an older version is an alert until you ack it.
2. **CI's artifact checks out.** The co-signer downloads the artifact into `/var/lib/devvm-cosign/stage/`, which no build can write, checked against GitHub's digest of it, and unzips it there, taking only plain files with names a manifest can list, each written new and hashed as it's written, within the artifact's limits. It checks `SHA256SUMS.ci.minisig` with CI's release key and the trusted comment `devvm-release <version>`, exactly, through `internal/minisign`'s `Keys.CheckRole`. The artifact has to hold exactly the files `SHA256SUMS` lists, each with its SHA-256, and nothing else. Before the build, the co-signer deletes those files from the stage and keeps only `SHA256SUMS` and CI's signature, so none of CI's files is on disk while its own build runs, and nothing can have the build copy CI's bytes in place of its own unless it has them from CI itself.
3. **Its tag checks out.** The co-signer clones its own devvm checkout, which is at the commit its config pins, into `/var/lib/devvm-cosign/src/`, where no build's container can reach it, fetches the tag and `main` from GitHub, and checks the tag's SSH signature against the tag signers its config pins, never a list read from GitHub or from the tag's commit. The tag's commit has to be on `main`, and it has to be the commit CI's run built, and the co-signer records the tag object's ID. Before anything of the tag's runs, the co-signer reads two files from the tag's commit: the Homebrew formulas' template, `packaging/homebrew/devvm.rb`, and `CHANGELOG.md`.
4. **Its own build matches.** The co-signer runs its clone's `scripts/release.sh --tag <tag>`, with its temporary files in `/var/lib/devvm-cosign-build/work/`, the one folder its containers write, and its finished files copied to a folder of `src/`, where the co-signer reads them, which checks the tag again with git and the same signers, and builds the release in its pinned container. No code of the tag's runs outside that container, though the tag does choose the container's image and its Go and GoReleaser downloads, each pinned by its hash, so a tag that a pinned signer signed is what the co-signer trusts ([Reproducible releases](maintaining.md#reproducible-releases)). git and `release.sh` run with an environment of their own, the machine's `PATH`, `HOME`, locale and container runtime's variables alone, and no git config but the command line's, so a repository's own config runs no hook or fsmonitor, and git reaches files and HTTPS alone.
5. **On a match, it signs.** Every file that `SHA256SUMS` lists has to have the same SHA-256 in both builds, and the two `SHA256SUMS` have to be the same bytes. The co-signer renders the tap's formulas itself, from the tag's template and the signed `SHA256SUMS`, as `release.sh`'s `formula` function does, and its build's formulas have to be the same bytes, so neither builder's container decides what Homebrew installs. It keeps the formulas and the release notes, the tag's `CHANGELOG.md` entry for the version, in `kept/<version>/`, and records their SHA-256s and the version as signed in its state. Then it signs `SHA256SUMS` with its own key and the trusted comment `devvm-release <version>`.
6. **On a mismatch, it signs nothing.** It writes a report to `/var/lib/devvm-cosign/reports/<tag>-<time>.txt`, with each file that differs and both builds' SHA-256s, files nothing publicly, and records the `SHA256SUMS` as refused, so it isn't built or downloaded again. Every run fails until you clear it, as [Refusals and alerts](#refusals-and-alerts) says. A build that fails rather than differs, such as one cut short by a full disk or a download that failed, is built again at the next run, but the third failure in a row refuses it in the same way, with a report that holds the last failure. A build that keeps failing would otherwise take every run's one build, and hold up each newer release and base behind it. A build stopped with its run, at its time limit or by `systemctl stop`, isn't counted.
7. **It makes the release.** The co-signer downloads CI's artifact again, checked as before, with the same `SHA256SUMS`. It makes a draft release of the tag, titled `devvm <version>`, with the notes it kept, as a prerelease for a version such as `0.3.0-rc.1`. It uploads `SHA256SUMS`, both signatures and CI's files from the stage, hashing each file as it's sent, so a file that changed on disk after its check is deleted again rather than published. An asset it didn't upload, such as a half-finished upload's, is deleted, and one with the bytes it should have, by size and GitHub's digest, is kept, so a run that stops can run again.
8. **It checks the draft, then publishes.** The draft's signatures have to pass `Keys.Check`, so two of CI's, its own and the recovery key's. While releases bridge from the old release key, it waits until you upload `SHA256SUMS.minisig` to the draft, with `scripts/publish.sh --sign-legacy`, and checks it with that key and the trusted comment `devvm <version>`, because devvm 0.1 and 0.2 check only that key, so while the bridge lasts, that key alone still signs a release for them. Each run fails while it waits, so you hear that the draft is waiting for you. Then it reads the draft again: its tag, title and notes have to be the ones it wrote, and its assets exactly the ones it uploaded, by GitHub's ID, size and digest, with nothing added. The tag has to name the same tag object its rebuild checked, so a tag deleted or pushed again while the draft waited isn't published. With base keys in its config, the release then waits for its base, as [A release waits for its base](#a-release-waits-for-its-base) says. Only then does it publish the release, as GitHub's latest release unless it's a prerelease or older than a release it published, which happens when the old key signs a newer release's draft first.
9. **It checks the release again.** When the published release differs from what it checked, the co-signer raises an alert and stops there, without updating the tap. devvm and the install script refuse a file that doesn't match `SHA256SUMS`, and Homebrew one that doesn't match its formula, but compare the files by hand. With immutable releases on, the fix is a newer release.
10. **Then the tap.** It commits the formulas it kept, each checked against the SHA-256 its state recorded, to the tap's `Formula/devvm.rb` and `Formula/devvm-rc.rb`, with GitHub's contents API, as `scripts/publish.sh` does: `devvm.rb` only for a release, not a prerelease, and each only when the tap's formula is for an older version. A tap formula for a version newer than any the co-signer signed isn't one it wrote, so that's an alert. A run that stopped after publishing finishes the tap on the next run, without building again.

Before any of that, the co-signer looks at each published release it hasn't finished. Its own draft, published without it seeing the answer, such as when GitHub's answer to the publish was lost, is checked as a published release: its `SHA256SUMS` has to be the one it signed, both signatures and every file have to check out, downloaded, and its title and notes have to be its own. Only then does the co-signer finish the tap, and otherwise it raises an alert. `init` records the highest release ID GitHub showed, and the drafts there were then, and GitHub's IDs only go up, so any other release published since, whatever its tag or version, is an alert too. Each run also reads GitHub's latest release, the one `/releases/latest/download/` serves to the install script, wherever the list puts it. `init` records which release that was, and the latest has to stay that one or become one the co-signer published: an older release made the latest again, such as one with a known flaw, is an alert, by `latest:<tag>#<ID>`, and so is the one `init` saw, or one of the co-signer's own, once it's older than a release the co-signer published.

Each step that fails is logged, and the run goes on to the next release, then exits 1. A run that stops at any step can run again safely, and since an Ed25519 signature of the same bytes and comment is always the same, a signature made again is the one the first run would have made.

### Refusals and alerts

A refused build and an alert each fail every run, exit 1, until you deal with them, so the journal and the notify command keep saying so:

```sh
journalctl -u 'devvm-cosign@*'                       # what each run did, and why it failed
sudo -u devvm-cosign devvm-cosign retry v0.3.0      # build CI's v0.3.0 again, though it didn't match before
sudo -u devvm-cosign devvm-cosign ack v0.3.0        # clear v0.3.0's alert, once you've dealt with it
sudo -u devvm-cosign devvm-cosign release-now 0.3.1 # publish 0.3.1 without waiting for its base
sudo -u devvm-cosign devvm-cosign withdraw 1a2b3c4d5e6f   # let CI's next index leave out that root
```

- **A refusal** is a rebuild that didn't match CI's, or one that failed three times in a row. Read its report, and find out why, such as a full disk or a download cut short on the co-signer, or a build that isn't reproducible. A new CI build of the same tag gives the same `SHA256SUMS`, because builds are reproducible, so it stays refused. Once the cause is fixed, `devvm-cosign retry <tag>` lets the next run rebuild it once more. The co-signer never retries a refusal on its own. Once a newer release is signed, a refused older one can't be signed any more, because versions only go up, so a retry of it raises the older-version alert, and its fix is a newer release.
- **An alert** is something wrong that the co-signer can't fix: a release someone else published, one of its own whose published files differ from what it checked, an older version CI handed over, a tap formula it didn't write, an older release made GitHub's latest, and for bases, the ones [Bases](#bases) lists. Find out what happened and fix it by hand, such as by deleting a release that isn't CI's and the co-signer's build, then ack it with what the alert names: the tag for its own release or base, `<tag>#<ID>` for a release someone else published, so another release of that tag is alerted on again, `tap:<formula>@<version>` for a tap formula, `latest:<tag>#<ID>` for the latest release, and for the base repository, `base:<tag>#<ID>`, `latest:base:<tag>#<ID>`, `stale:<tag>`, `prune:<tag>` and `base-wait:<version>`. After an ack, the next run checks its own release again, and raises the alert again if it still differs, and it leaves the rest alone.
- **A draft the co-signer didn't make**, for a tag CI handed over, stops that release every run. A run that stopped between making a draft and recording it leaves one too. Delete it by hand, and the next run makes its own.

Each of these commands waits for the state's lock, which a run lets go while a base builds, and none reads a key file.

**The notify command**, `notify` in the config, is how you hear of a run that failed: a program and its arguments. Every unit of the co-signer's that fails, a run killed at its time limit or one whose config won't load included, starts `devvm-cosign-failed.service` (`OnFailure=`), which runs `devvm-cosign failed`. That runs the notify command with a line saying a run failed and the last record of `run` and of `releases`, each of which says when it started and what failed, or that it never finished, on its standard input, at most 64 KiB, with an environment of its own, `PATH`, `LANG` and `DEVVM_COSIGN_EVENT=failed` alone, in `/`, for a minute at most, so it gets none of the co-signer's credentials. Use a script that posts over HTTPS, such as `curl` to ntfy: a local mail server's `sendmail` doesn't work under the units' `NoNewPrivileges`. A co-signer that's down sends nothing, so a release tag that's still not published a day on is the sign to look at it.

### Bases

A base is a release of its own, `base-<serial>`, whose manifest is `base-index.json` and whose trusted comment is `devvm-base <format> <serial> <expiry>`, with each of those the same as the index's fields. `internal/baseindex` owns the index's format, which `devvm-basebuild`, the co-signer and devvm all read through it, so none of them reads one index another way. In format 1, an index has a serial, which is the time CI wrote it as `YYYYMMDDHHMMSS` in UTC, an expiry, a snapshot of Ubuntu's archive no later than the serial, and two lists:

- **`roots`:** a slim base's root on one architecture, by the root's key, with the key of the kernel bundle it boots, the devvm release tag and commit whose recipe built it, and two files, its `base` (the root and the template) and its `record` (what it was built from).
- **`kernels`:** a kernel bundle on one architecture, by its key, with its package version, its release and busybox-static's version, a `kernel` file, and perhaps a `modules-full` file. Every root's bundle is listed on its architecture, and every bundle is some root's.

Each file has:

- its role and its name, which is `<role>-<key>-<arch>` with its entry's own key and architecture, then `.tar.gz`, or `.erofs.gz` for `modules-full`;
- its `tag`, the `base-<serial>` release that holds it, which is the index's own or an earlier one;
- its SHA-256 and size, and its `contents`, the SHA-256 and size of each file inside it.

An index is at most 1 MiB and lists at most 128 files. `devvm-basebuild` writes an architecture's roots and kernels without serials or tags, in `index-ARCH.json`, for CI to make the index from. The co-signer checks a base CI handed over as it checks a release, with the base keys, and with these differences:

- **Only CI's newest base counts,** as each base replaces the last. A run that the co-signer has published is never downloaded again.
- **The serial only goes up,** and the index has to be in date by the co-signer's clock. Its serial can be at most an hour ahead of that clock, and at most an hour after GitHub made CI's run, and its expiry, the last day devvm takes it, in UTC, can be at most 31 days after the serial and after the clock. Without a bound on the serial, CI's key alone could have an honest rebuild signed under a serial in the year 9999, after which every later base would be refused.
- **The snapshot can't be old.** An index whose Ubuntu snapshot is more than 60 days old (`max_snapshot_days` in `[base]`) is refused, whether or not it needs a rebuild. The expiry alone can't keep users off an old base, because the co-signer re-signs an unchanged base with a new serial and expiry, so whoever holds CI's base key could otherwise keep users on one snapshot, missing every update since, for as long as they sign. Ubuntu's archive changes every day, so a base that's two months old has missed security updates.
- **A new build's snapshot is fresh.** An index that needs a build has a snapshot no older than the last base the co-signer signed and at most two days old by its clock, and its report says which failed. Without the first, a build could bring older packages back, and without the second, CI alone could have both builders honestly build a base from a snapshot that's nearly 60 days old, which first runs would then take and pin.
- **Files in earlier releases are checked there.** CI hands over only the files new in the index's own release. Each file the index names in an earlier release has to be in that release of the base repository, published and uploaded, with its size and with GitHub's digest its SHA-256, or the index is refused before anything is built. That's every file of a re-sign, which uploads nothing but its index and signatures.
- **Every entry is what the co-signer's own build made.** For each file a build of its own matched, the co-signer keeps that build's fragment in its state, by the file's SHA-256: its role and name, its entry's key and architecture, the kernel a root boots or a kernel's versions, its size and contents, and for a root's files each release tag and commit it built them from. Each entry of an index has to say the same of every file it lists, but for the file's own release, so CI can't relabel a root the co-signer checked as another release's, another architecture's or another role's and have it signed without a build. A root's file built from one tag counts for another only once a build from that tag matched it too.
- **What's signed without a build.** An index whose every file the co-signer has checked, under its own entries, is signed at once when it's the last index the co-signer signed but for its serial and expiry, which keeps the published base inside its 30 days while nothing changes, or when it's a withdrawal you asked for, as [Withdrawing a base](#withdrawing-a-base) says. While the last index it signed was never published, as when GitHub refused its publish until CI's next run, which re-signs the newest index published, that index's shape is signed in the same way, and the unpublished one is passed over, which is no rollback, as no devvm saw it. Any other index with nothing new to build is refused, so CI can't reshape a base the co-signer signed, such as by bringing an older base's files back with a new serial.
- **Its release** is made in the base repository, `[base]`'s `repo`, `<owner>/base` by default, at that repository's default branch, titled `devvm's base <serial>`, with notes the co-signer writes from the index, and published as that repository's latest release, which is where every devvm looks for the newest base. It never touches `devvm`'s releases. It holds the index, both signatures and the files new in it.

Without base keys in the config, the co-signer leaves bases alone, and with no build VM (`[base.vm]`), it signs only a base it can sign without a build.

#### The co-signer's build of a base

An index needs a build for each root with a file the co-signer hasn't checked, or checked only from another tag, or whose kernel has a file it hasn't checked, and each such root is one build: its release tag's recipe on its architecture, at the index's snapshot, with the kernel bundle and full set of modules it boots. A kernel that two roots boot is built once. Each build, `BaseBuild` in `vm.go`:

1. **Checks the root's tag** as a release's tag is checked: fetched into a new clone of the co-signer's checkout, signed by a tag signer its config pins, never one read from GitHub, and on `main`. Its commit has to be the one the index's entry names, or CI could have the co-signer faithfully rebuild any commit.
2. **Builds the tag's `devvm-basebuild`** with its clone's `release.sh --basebuild <tag> <folder>`, in the release container with the tag's Go and no network, as a release is built, and reads the builder image from the tag's `scripts/base-builder.digest`. A tag with no `cmd/devvm-basebuild` has no recipe to build.
3. **Works out the root's key outside the VM,** with the tag's `devvm-basebuild key --snapshot <snapshot> --arch <arch>`, in a container of the tag's builder image, run through the podman service with no network, no capabilities and nothing of the host's mounted, the program given on its input and run from the container's `/tmp`, a tmpfs mounted `exec`, as the rest is read-only, within 10 minutes. It was built in the build folder, which a process that escaped a container could write, so the co-signer never runs it on the host, where its keys are: one that was swapped can only print a wrong key, which the comparison below then refuses.
4. **Keeps the builder image** in `images/`, as the OCI archive of its whole index, which `skopeo copy --all` copies by its digest the first time a tag names it, within 30 minutes, so a recipe still builds should the registry drop the image.
5. **Builds in a throwaway VM.** The build runs some 300 Ubuntu packages' maintainer scripts and the pinned downloads of `base.sh` and the features as root, in a `--privileged` container, so on the machine that holds the co-signer's keys it runs in a KVM VM of its own, made for the build and deleted after it: [What a base's build can reach](#what-a-bases-build-can-reach). Inside, the tag's `devvm-basebuild build` runs at the snapshot, under emulation for the other architecture, tried three times when Ubuntu's archive or its snapshot service doesn't answer.
6. **Works out the kernel bundle's key outside the VM** from the versions in the bundle's `bundle.txt`, which it reads as devvm reads it, with `devvm-basebuild key --kernel <version> --busybox <version>` in the same kind of container, and that has to be the key `bundle.txt` names and the key in the file's name, for the index's architecture and snapshot.
7. **Compares** each file with CI's by its SHA-256, and its size and each file inside it, which the co-signer reads itself, with the index's: the root's key and the bundle's are the ones it worked out, the files' names follow from them, and the bundle's versions are its own. A difference is a mismatch, refused with a report as a release's is.

A base's builds count as the run's one build, as a release's rebuild does, and the run lets the state's lock go while they run, an arm64 root under emulation taking an hour or more, so `devvm-cosign releases`, which leaves bases alone and which its own timer starts hourly, publishes releases meanwhile. A lock of its own, `base.lock`, keeps base builds to one at a time, and another run leaves bases alone while it's held. Once the builds end, the run takes the state's lock again and reads the state: when its bases changed meanwhile, which no other run does, the builds don't count, and the next run looks again.

#### A release waits for its base

With base keys in its config, the co-signer holds a release back until the newest base it published has a root of the release's recipe, so a first run of the new release downloads its base rather than building it. A root counts when its entry names the release's tag, or when its key is one the tag's own `devvm-basebuild` works out at that base's snapshot, on each architecture, as a release whose recipe didn't change shares its predecessor's roots. A tag with no `devvm-basebuild` waits for nothing once a base is published, and while none is, every release waits its 24 hours. A release's hold counts from the first run that held it, so one held, then refused and retried days later, publishes at once, with the alert. Working out the keys builds the tag's `devvm-basebuild`, a few minutes, so the keys are kept in the state, and worked out again only for a newer base's snapshot, and a co-signer with no build VM can't, so there a release whose base names another tag waits the whole 24 hours. A release that's signed and waiting is checked before CI's artifact is downloaded again, so each run while it waits costs no download. While it waits, each run logs why and goes on, and once 24 hours have passed since the first run that held it, the release is published anyway, with an alert, `base-wait:<version>`. For an urgent fix, `devvm-cosign release-now <version>` lets it publish at once, and `sudo systemctl start devvm-cosign@releases` publishes it without waiting for a base's build in the timer's run.

#### Withdrawing a base

A published root that turns out broken or harmful, such as through a bad pinned download or a bad Ubuntu package, can't be dropped by publishing an older base, as serials and snapshots only go forward, nor by an index without it, which isn't the last base's shape. Withdraw it instead:

```sh
sudo -u devvm-cosign devvm-cosign withdraw <root key>   # on the co-signer: let the next index leave it out
gh workflow run base.yml -f withdraw=<root key>          # CI: the published index without that root
```

CI's plan then writes the published index without the root, on either architecture, and the kernels only it booted, with a new serial and expiry, and the same snapshot. The co-signer signs it without a build only when it's the last index it signed with nothing but the roots you named left out, each entry otherwise the same. devvm then can't find the root, and builds base locally until a fresh build replaces it, and an index that lists it again, beside a build or not, is refused, as a fresh build of its recipe has another key. A devvm that saw the withdrawal refuses the old index by its serial, and one that didn't by its expiry. An index needs a root, so the last one can't be withdrawn: let its 30 days run out instead.

#### Watching the base repository

Each run also looks at the base repository, as it does at `devvm`'s releases, and raises an alert, each once, for:

- **a release someone else published there** since its state began, `base:<tag>#<ID>`: `init` records the highest release ID there;
- **a latest release** that isn't the newest base the co-signer published, which every first run downloads, `latest:base:<tag>#<ID>`;
- **a newest base more than 5 days old,** `stale:<tag>`, as bases are built every other day, whatever stopped them: GitHub turns off a public repository's schedule after 60 days with no activity, and CI's builds or the co-signer's own can fail.

**Pruning.** Once a day, the co-signer deletes each base release of its own that no index it signed in the last 60 days names a file of, but never the newest, because devvm refuses an index older than that. It keeps a copy of every index it signs in `kept/base-<serial>.json`, which pruning reads, and drops the checked files and fragments of the files those indexes don't name, so `state.json` stays small, and a file dropped is only built again should an index name it. A release it can't delete, such as an immutable release GitHub won't let go, is an alert, `prune:<tag>`, and its files stay.

## Its files

| File | What |
| --- | --- |
| `/usr/local/bin/devvm-cosign` | the program, built from a release tag the maintainer checked |
| `/etc/devvm-cosign/config.toml` | everything it trusts and signs with, root's, readable by its group, `devvm-cosign` |
| `/etc/devvm-cosign/*.key`, `app.pem` | its minisign secret keys and the GitHub App's private key, root's, mode 0600, which reach the service as systemd's credentials |
| `/var/lib/devvm-cosign/state.json` | what it signed, made, published, refused and alerted on |
| `/var/lib/devvm-cosign/kept/<version>/`, `kept/base-<serial>.json` | each signed release's formulas and notes, which it renders and checks before publishing, and each base's index it signed, which withdrawals and pruning read |
| `/var/lib/devvm-cosign/reports/` | the reports of rebuilds that didn't match, and of bases refused |
| `/var/lib/devvm-cosign/stage/`, `src/` | CI's artifacts, unzipped, and each build's clone of the checkout, which `release.sh` runs from, and its finished files, both emptied at the start of each run |
| `/var/lib/devvm-cosign/stage-base/`, `src-base/` | the same for bases, emptied at the start of each run that holds the base build's lock |
| `/var/lib/devvm-cosign/images/` | the builder images of bases, each the OCI archive of its whole index, by its digest |
| `/var/lib/devvm-cosign/vm/` | the build VM's kernel, initrd and root, root's, mode 0644, which `[base.vm]` pins |
| `/var/lib/devvm-cosign/cache/` | `release.sh`'s downloads, which only it, on the host, reads |
| `/var/lib/devvm-cosign/vm-work/` | each build VM's disks and QEMU's temporary files, deleted after each build |
| `/var/lib/devvm-cosign/last-failure-run.txt`, `last-failure-releases.txt` | each command's last record for the notify command: when it started, and what failed or that it never finished; removed when it succeeds |
| `/var/lib/devvm-cosign-build/` | the build folder, the one the builds' containers write: `release.sh`'s temporary files in `work/` and `work-base/`, and rootless podman's config, images and containers, all deleted each time the podman service starts |

The config:

```toml
repo = "devvmhq/devvm"
tap = "devvmhq/homebrew-tap"
# The SSH public keys whose signed tags it builds, as their .pub files have them.
tag_signers = ["ssh-ed25519 AAAA… cj@mini"]
# podman or docker, for release.sh; podman by default.
runtime = "podman"
# Run after each run that failed, with what failed on its stdin; none by default.
notify = ["/usr/local/bin/devvm-cosign-notify"]

# devvm's checkout that the release.sh it builds with is from: a release tag you checked.
[devvm]
checkout = "/opt/devvm-cosign/devvm"
commit = "<the tag's commit, all 40 characters>"

[release]
secret_key = "/etc/devvm-cosign/release.key"
keys = { ci = "RW…", cosign = "RW…", recovery = "RW…" }
# While releases bridge from the old release key: packaging/minisign.pub's key.
legacy_key = "RW…"

# Optional, until bases are published.
[base]
secret_key = "/etc/devvm-cosign/base.key"
keys = { ci = "RW…", cosign = "RW…", recovery = "RW…" }
# devvmhq/base by default.
repo = "devvmhq/base"

# The throwaway VM each base's build runs in, which packaging/cosign/build-vm.sh makes.
[base.vm]
kernel = "/var/lib/devvm-cosign/vm/vmlinuz"
kernel_sha256 = "…"
initrd = "/var/lib/devvm-cosign/vm/initrd.img"
initrd_sha256 = "…"
root = "/var/lib/devvm-cosign/vm/root.ext4"
root_sha256 = "…"

[app]
id = "<the app's client ID or app ID>"
installation = 12345678
private_key = "/etc/devvm-cosign/app.pem"
```

- **The keys** are each kind's three public keys, the same as `packaging/keys`' `<kind>-<role>.pub`, and the secret key's public half has to be the `cosign` key, or the config is refused. A config with a key it doesn't know is refused too.
- **The key files** are read from systemd's credentials folder, `$CREDENTIALS_DIRECTORY`, when the service runs, by the name each path in the config ends with, so those names have to be the units' credential names: `release.key`, `app.pem` and `base.key`. Run by hand, outside the units, they're read from where the config says. Each has to be a regular file that only its owner can read, mode 0600 or 0400, or the config is refused, but for a credential, which systemd makes root's, mode 0440, with an ACL for the service's user, in a folder only that service sees, and which only has to be unreadable by others.
- **`git_url`, `api_url` and `uploads_url`** default to `https://github.com/<repo>.git`, `https://api.github.com` and `https://uploads.github.com`, and each has to be HTTPS. **`state_dir`** defaults to `/var/lib/devvm-cosign` and **`build_dir`** to `/var/lib/devvm-cosign-build`, and neither may be in the other, so the podman service's unit can hide the state folder whole. The units name both folders, so change them only with the units changed to match.
- **`release_workflow`** and `[base]`'s **`workflow`** are the workflow files' names, `release.yml` and `base.yml` by default, and `[base]`'s **`max_snapshot_days`** is from 1 to 365, 60 by default.
- **The tap** and `[base]`'s **`repo`** have to be under the same owner as the repo, as the app's one installation covers them all, and the base repository has to be one of its own.
- **`[base.vm]`** pins the build VM's three files by their SHA-256s, which the co-signer checks before each build, and names `qemu`, `passt`, `skopeo` and `bwrap`, `/usr/bin/qemu-system-x86_64`, `/usr/bin/passt`, `/usr/bin/skopeo` and `/usr/bin/bwrap` by default. `cpus` (8), `memory_gib` (12), `disk_gib` (the scratch disk, 40) and `hours` (each VM's limit, 4) are its sizes, from 1 to 256, 4 to 1024, 40 to 4096 and 1 to 12. A larger `disk_gib` needs as much more free space, as a VM starts only when the state folder's file system has room for all of its disks. `dns` is the resolver the VM is given, an IP address: passt gives it the host's resolvers, but not a loopback stub such as systemd-resolved's `127.0.0.53`, which Fedora's and Ubuntu's `resolv.conf` name, so on those set it to your network's resolver, such as the one `resolvectl dns` names. Without `[base.vm]`, bases aren't built.

`state.json` records, for releases and for bases, the newest version or serial it signed, the SHA-256 of each manifest it signed and of each it refused with how often it was retried, how many of a manifest's builds in a row failed, the draft releases it made, what it published, each alert and how often it was acked, the CI runs it signed, the SHA-256 of each file it kept, each release's tag object, when each release was first held for its base, its roots' keys at the newest base's snapshot while it's held, and which may publish at once, each base file a rebuild matched with its fragment, the last base's snapshot, the roots asked to be withdrawn and which index withdrew each, when it last pruned, and the highest release ID GitHub showed and its latest release, in each repository, when `init` wrote it. Pruning may drop a checked file and its fragment, which only builds it again, but never change one. It's written whole, through a temp file that's synced and renamed, and the folder is synced after, and a write that would record less than the file on disk, such as an older version or a dropped draft, is refused. At the start of each run the co-signer also compares it with GitHub: when a release or base, a draft or published, has a signature that checks out with the co-signer's key and is newer than the state's newest, which a state it wrote never is, the state was restored from an old backup or replaced, and the run stops before signing anything, so restore the newest backup. Only one run changes the state at a time, through a lock in the state folder, which a run lets go only while a base builds.

GitHub lists releases and runs newest first, so the co-signer reads them a page at a time until a page holds only ones it's finished with: published, and either from before its state began, its own and finished, or someone else's that it has alerted on. Years of releases and bases never make it read more. Ten pages it hasn't finished with are an error, never a list cut short.

## Setting it up

The co-signer runs on any Linux machine with systemd, podman (or Docker), git, bash, curl and `ssh-keygen`, and to build bases, an x86_64 machine with KVM, QEMU, passt, skopeo and bubblewrap, 8 cores and 16 GB recommended (4 cores work, slower), and at least `disk_gib` plus 25 GB free, 70 GB with the default, as a build VM starts only with room for its disks, and the builder images and the build folder share the space. Nothing reaches it from outside: it calls GitHub's API, fetches from GitHub, and its builds download Go, GoReleaser and Go's modules. A base's build reaches `snapshot.ubuntu.com`, `archive.ubuntu.com`, `ports.ubuntu.com` and `security.ubuntu.com` for Ubuntu's packages, and `github.com`, `objects.githubusercontent.com` and `release-assets.githubusercontent.com` for the pinned downloads of `base.sh` and the features. The co-signer itself reaches `api.github.com`, `uploads.github.com`, GitHub's storage for downloads, Go's downloads and module proxy, and Docker Hub, which keeps the builder images.

1. **Install what it runs,** such as `sudo dnf install podman git curl openssh-clients qemu-system-x86 passt skopeo bubblewrap` on Fedora or `sudo apt install podman git curl openssh-client qemu-system-x86 passt skopeo bubblewrap` on Debian or Ubuntu, and [mise](https://mise.jdx.dev), for the Go the tag pins.
2. **Make the base build VM,** once, from the checkout of the next step, and put its files where the config pins them: `packaging/cosign/build-vm.sh /tmp/devvm-vm`, then `sudo install -d -m 0755 /var/lib/devvm-cosign/vm && sudo install -m 0644 /tmp/devvm-vm/{vmlinuz,initrd.img,root.ext4} /var/lib/devvm-cosign/vm/`, with the SHA-256s it prints in `[base.vm]`. It runs mmdebstrap in a `--privileged` podman container, and the VM it makes registers qemu-user's binfmt handlers itself, so arm64's base builds under emulation there. Releases don't need it.
3. **Check out devvm at a release tag** and build the co-signer from it, with the Go that the tag's `mise.lock` pins:

   ```sh
   git clone https://github.com/devvmhq/devvm.git ~/devvm-cosign && cd ~/devvm-cosign
   git tag -v v<version>                          # signed by your key: compare its fingerprint
   git checkout v<version>
   mise trust && mise install go                  # the Go the tag's mise.lock pins
   CGO_ENABLED=0 mise exec -- go build -trimpath -o /tmp/devvm-cosign ./cmd/devvm-cosign   # outside the checkout, which must stay clean
   sudo packaging/cosign/install.sh /tmp/devvm-cosign
   sudo mkdir -p /opt/devvm-cosign && sudo mv ~/devvm-cosign /opt/devvm-cosign/devvm
   sudo chown -R root:root /opt/devvm-cosign/devvm   # the checkout config.toml names, root's
   ```

   `install.sh` installs the program and the systemd units, makes the user `devvm-cosign` with 65536 subordinate IDs for rootless podman, above every other user's range so no two users' containers share an ID, and makes `/etc/devvm-cosign`, `/var/lib/devvm-cosign` and `/var/lib/devvm-cosign-build` with the folders the units need. It installs no package and starts nothing, and it warns when there's no KVM, QEMU, passt, skopeo or bubblewrap for base builds.
4. **Write the config and copy the keys** into `/etc/devvm-cosign`: the config root's, readable by the co-signer's group, and each key file root's alone, `sudo chown root:devvm-cosign /etc/devvm-cosign/config.toml && sudo chmod 640 /etc/devvm-cosign/config.toml && sudo chown root:root /etc/devvm-cosign/*.key /etc/devvm-cosign/app.pem && sudo chmod 600 /etc/devvm-cosign/*.key /etc/devvm-cosign/app.pem`. With a base key, run `install.sh` again, which then installs the drop-in that loads it.
5. **Check it, write its first state and start the timer:**

   ```sh
   sudo systemctl start devvm-cosign@check     # the config, the keys and the checkout, offline
   sudo systemctl start devvm-cosign@init      # state.json, from the newest release and base published
   journalctl -u devvm-cosign@check -u devvm-cosign@init
   sudo systemctl enable --now devvm-cosign.timer devvm-cosign-releases.timer
   ```

`init` writes the first `state.json` from what GitHub has published, so the co-signer signs only newer releases and bases and alerts on any release published after it, and it refuses to replace a state there is.

The units:

- **`devvm-cosign@.service`** runs `devvm-cosign <instance>` as `devvm-cosign`, once per start: `devvm-cosign@run` for the timer, `@releases` for a release that shouldn't wait for a base's build, and `@check` and `@init` for setting up. It loads the release key and the app's key as systemd's credentials (`LoadCredential=`), and the base key through the drop-in `devvm-cosign-base.conf`, because a credential that isn't there fails the service. It runs with `NoNewPrivileges`, `ProtectSystem=strict`, `/var/lib/devvm-cosign` and `/var/lib/devvm-cosign-build` its only writable folders, `ProtectHome`, a private `/tmp`, a PID namespace of its own, no capabilities, and a 3-hour limit, and when it fails it starts `devvm-cosign-failed.service`. The base's drop-in also gives it `/dev/kvm` and the `kvm` group, and no other device but the pseudo-devices (`DevicePolicy=closed`), for the build VMs, and a 50-hour limit, as each VM, one for each recipe and architecture a base needs built, may run for its `hours`: four VMs at 12 hours fit, so a window of three recipes needs `hours` of 8 at most.
- **`devvm-cosign.timer`** starts `devvm-cosign@run` hourly, and at boot for a run the machine was off for. systemd doesn't start it again while it's still running, as it is for as long as a base builds, so **`devvm-cosign-releases.timer`** starts `devvm-cosign@releases` hourly at the half hour, which publishes releases then. Each run waits for the state's lock while the other holds it.
- **`devvm-cosign-podman.service`** is the rootless podman service, as the same user, that the builds' containers run in, through `CONTAINER_HOST`. podman can't map a user namespace for its containers under `NoNewPrivileges`, because `newuidmap` gets its privilege from a file capability, so the containers run in this service, which has no `NoNewPrivileges` and whose cgroup is delegated to the user, so `release.sh`'s process and memory limits apply. Its `HOME` is the build folder, where podman keeps its config and storage. Each time it starts, it deletes the user's `libpod*` files in `/dev/shm`, podman's locks, which outlive the service, then everything in the build folder, its images and containers with `podman system reset`, so each run pulls its build's image again, and a start that fails starts `devvm-cosign-failed.service`. A start fails when a build left files the co-signer's user can't delete, and until root deletes them, `sudo rm -rf /var/lib/devvm-cosign-build/*`, no run starts. It runs only while a run needs it (`StopWhenUnneeded=`).
- **`devvm-cosign-failed.service`** runs `devvm-cosign failed`, which runs the notify command, and reads no key.

### What a build's container can reach

The builds' containers run as the same user as the co-signer, because rootless podman maps a container's root to it, and they have no capabilities and no network, but for the one that downloads Go's modules, and run only code from a tag a pinned signer signed. A process that escapes a container lands in the podman service, and the units keep these from it:

- **The keys and the config.** The keys are root's, and the co-signer gets them only as credentials, in a folder of its own service's while it runs. The podman service sees neither `/etc/devvm-cosign` nor any service's credentials (`InaccessiblePaths=`).
- **The co-signer's processes.** The podman service and the run's service each have a PID namespace of their own (`PrivatePIDs=`), so an escaped process can't see the co-signer, `release.sh` or git, nor reach their files through `/proc/<pid>/root`. `devvm-cosign` also makes itself non-dumpable when it starts, so no other process of its user can read its memory, where the keys and the GitHub token are, or trace it, though the programs it starts are dumpable.
- **The state and what the co-signer runs.** The podman service can't see `/var/lib/devvm-cosign` at all: the state, the kept formulas, CI's staged files, the download cache, the clone whose `release.sh` and git config the co-signer runs, and the folder `release.sh` copies the finished build to, which the co-signer reads. It writes only the build folder. The co-signer runs nothing from there on the host: a tag's `devvm-basebuild`, built there, runs only in a container with no network, and the one thing `release.sh` reads from it once a container has run is the build's output, which it copies to that private folder: a link there can only change what the co-signer compares, and none of CI's files is on disk then, so a build it changed differs from CI's and is refused. That holds unless CI is compromised too: whoever controls CI knows its files' bytes, so an escape that downloads them into the build counts as the co-signer's compromise, and both builders are then compromised, which two of three keys can't stop.
- **Later builds.** Each run builds once, and the podman service runs only while the run does, so a process that escaped a build is gone before the next run's `release.sh` and git run. Within a run, a release's wait for its base and a base's builds also build a tag's `devvm-basebuild` in that service, and `devvm-cosign releases` can build a release while a base builds, so an escaped process can be there then: it can change what those builds make, which their comparisons refuse, but reach nothing of the co-signer's. Each start of the service deletes the user's podman files in `/dev/shm` and the whole build folder, podman's config and images with it, so nothing a build left behind, such as a lock, a link or a config pointing podman at another runtime, reaches the next.

What's still shared is the user and the machine. An escaped process can slow the build it's in, or change it, which then doesn't match CI's, and use the machine's network while that run lasts. An escape through the kernel, rather than podman or crun, gets past all of it, so keep the machine for the co-signer alone. Running podman as a build user of its own would take away the shared user, though that isn't set up yet.

### What a base's build can reach

A base's build runs Ubuntu's packages' maintainer scripts as root in a `--privileged` container, with no seccomp or SELinux confinement, so a kernel escape from it would reach the co-signer's keys and its App, and through them the Homebrew tap. It runs in a KVM VM instead, which puts a hypervisor in between. The co-signer makes the VM for one build and deletes it after, and its boundary is:

- **No shares.** The VM has disks of its own and nothing else: the pinned root, which it never writes, as QEMU keeps its writes in a temporary file (`snapshot=on`); an input disk with a tar of the tag's `devvm-basebuild`, the builder image and the script it runs; a scratch disk it formats for the build; and an output disk it writes one tar on. QEMU reads each as a raw disk, never as another format, so nothing the VM writes on one can name a file of the host's, and it runs with no default devices, no display, and its own seccomp sandbox (`-sandbox on,…,spawn=deny`).
- **No route to the host's loopback.** Its network is passt's, started with `--no-map-gw`, so the gateway's address doesn't lead to the host's loopback services, as QEMU's user network's does. That's all it keeps from the VM: passt makes the VM's connections from the co-signer's own service, so the VM reaches everything that service can, the services the host binds on its own LAN or public address, the LAN, and a cloud's metadata address among them. Keep the machine for the co-signer, bind nothing on it but to the loopback, and give it a firewall that drops the co-signer's user's traffic (`meta skuid devvm-cosign` in nftables) to the host's own addresses, private ranges and link-local addresses, but for the resolver `dns` names, and lets out only the hosts [Setting it up](#setting-it-up) lists. devvm doesn't install that rule.
- **A pinned system.** Its kernel, initrd and root are the ones `build-vm.sh` made, each checked against its SHA-256 before each boot.
- **Only the build's files come back,** read from the output disk's tar as the VM wrote it: the run's status and log, and the files a build publishes for the root's key and architecture, each a regular file within 2 GiB, 4 GiB in all, any other name refused but the index's entries `devvm-basebuild` writes (`index-<arch>.json`), which are passed over, and a sparse file refused whatever its name, within `hours`, after which the VM is stopped. The VM keeps its log's last 64 MiB, and a longer one fails the build, saying so, after its end is shown. Nothing of the VM's decides what the files are: the root's key and the bundle's are worked out outside the VM, in a container with no network, and the co-signer reads every file and its contents itself.
- **QEMU in a sandbox of its own.** QEMU runs in bubblewrap's sandbox (`bwrap`): new user, PID, IPC, UTS and network namespaces, no capabilities, and a root of its own that holds only `/usr`, `/dev` with `/dev/kvm`, a `/tmp` of its own, the VM's pinned files, read-only, and its disks' folder and passt's socket's. The keys' credentials folder, the config, the state folder and the co-signer's processes aren't in it, nor is `/proc`, which a new PID namespace can't mount under the service's `ProtectKernelTunables=`. passt isolates itself once it has started, in namespaces of its own with an empty root and a seccomp filter. What QEMU and passt write goes to the journal with its control characters replaced, and no more than 1 MiB of it, as a guest can make QEMU warn as often as it likes. A process that escaped QEMU can write in its disks' folder, so the co-signer reads the output disk through the file it opened before QEMU started, never by its path again, but such a process can still fill the state folder's file system there. The sandbox doesn't stop a user namespace below its own, as bwrap's `--disable-userns` writes `/proc/sys`, which the unit's `ProtectKernelTunables=` makes read-only, so a kernel bug that a user namespace reaches is open to such a process. The sandbox has run on Fedora in a user unit with the service's hardening, not yet in `devvm-cosign@run` itself; on Ubuntu, AppArmor's limit on unprivileged user namespaces may stop bwrap in the unit, so check a base's build there before relying on it.
- **Room on the disk.** A VM starts only when the state folder's file system has room for the most its disks can hold, `disk_gib`'s scratch disk, the 4.1 GiB output disk and the root's writes, up to the root's size, with 5 GiB to spare, so a build that fills them can't fill the file system that the state and releases need.

The VM's disks and QEMU's temporary files are in the state folder's `vm-work/`, never the build folder, as a process that escaped a release's container could otherwise swap a disk for a link to a key before QEMU opens it. passt's socket is in a folder of its own in the run unit's private `/tmp` (`PrivateTmp=`), as passt's SELinux policy lets it make one only in a temporary folder, and its path has to fit 103 characters, the shorter of Linux's and macOS's limits. Its serial console goes to QEMU's output, of which the co-signer keeps the last 64 KiB in memory, whatever the VM writes.

What's still shared is the user. QEMU's sandbox runs as the co-signer's own user, so a process that escaped QEMU, and then the sandbox's namespaces through the kernel, would read the keys, as one that escaped a build's container through the kernel would. Taking that away needs QEMU in a unit of its own, as another user, which an unprivileged service can't start: a socket-activated `devvm-cosign-vm@.service` with `DynamicUser=`, no credentials, `InaccessiblePaths=` for the config, the state and the credentials, and `/dev/kvm` alone, to which the co-signer would pass the VM's open files over the socket, so it could reach no path of the co-signer's. That isn't set up yet, and it's a step for the co-signer's own machine.

With Docker instead, set `runtime = "docker"`, drop `CONTAINER_HOST` and the podman unit from the service, and add `devvm-cosign` to the `docker` group. Membership of that group is as good as root on the machine, so podman is the better choice.

### Making its keys

The co-signer's keys are minisign keys with no password, because nobody is there to type one, so the machine's disk is what protects them:

```sh
sudo minisign -G -W -p release-cosign.pub -s /etc/devvm-cosign/release.key
sudo minisign -G -W -p base-cosign.pub -s /etc/devvm-cosign/base.key
```

Commit each public key to `packaging/keys/<kind>-cosign.pub`, and copy the release key into `install.sh`'s `release_cosign_key` line ([Release keys](maintaining.md#release-keys)). Keep an encrypted copy of each secret key offline, such as on a USB drive kept apart, and never on a machine you develop on, because that machine and CI would then hold two of the three keys.

### The GitHub App

The co-signer calls GitHub with a GitHub App's installation token, never a personal token. Each run signs a JSON Web Token with the app's private key (RS256, issued a minute in the past and valid for nine minutes), trades it for an installation token, which lasts an hour, and asks for that token to reach only `devvm`, the tap and, with base keys, the base repository, with Contents read and write and Actions read, and nothing else. The app's actor isn't the maintainer, so it has none of the maintainer's bypasses of rulesets.

[Setting up GitHub for releases](github-setup.md#2-the-github-app) has the clicks and the commands that check them.

1. Create the app under the account that owns devvm, with no webhook, and the repository permissions Contents: read and write, Actions: read, and Metadata: read, which GitHub adds.
2. Install it on `devvm`, `homebrew-tap` and `base` alone, and note the installation's ID, the number at the end of its settings page's URL.
3. Generate a private key, and copy the `.pem` file to `/etc/devvm-cosign/app.pem`.
4. Let the app through the tap's ruleset, as a bypass for its `main`, or the co-signer can't update the formulas, and every run fails.

Every GitHub call goes through `Client` in `internal/cosign/github.go` and `actions.go`: listing releases, reading one, making a draft, uploading, deleting and downloading an asset, publishing, deleting a base's release, reading and writing the tap's files, and listing a workflow's runs and a run's artifacts and downloading one. A download redirects to GitHub's storage, and the token is never sent to a host other than the one it called.

## Moving it to another machine

Set up the new machine as above, with the same config and keys, then stop the old one's timer (`sudo systemctl disable --now devvm-cosign.timer`) and copy its `/var/lib/devvm-cosign` whole, but for `stage/`, `src/`, `stage-base/`, `src-base/` and `cache/`, which the new machine makes again, as it does the build folder, `/var/lib/devvm-cosign-build`, which isn't copied. `state.json` alone isn't enough, because a release signed on the old machine and not yet in the tap needs its `kept/` files. Two machines with the same keys must never run at once, because each would publish.

A lost machine, or a co-signer key you no longer trust, needs new keys instead: make them on the new machine, then publish a release that embeds the new public key, signed by CI and the recovery key, which are two of three without the old key. From that release on, devvm checks the new key.

## Its tests

`internal/cosign`'s tests run the co-signer against a fake GitHub in memory (`fakegithub_test.go`), which checks each call's token and the app's JWT, serves workflow runs and their artifacts, makes drafts, serves downloads from a storage server of its own, and can fail a call, leave a half-finished upload, lose a publish's answer, or swap an asset. The rebuild is a stub in most tests, and `build_test.go` runs `ReleaseBuild` with real git repositories and a stub `release.sh`. The cases include a rebuild that doesn't match and its retry, a build that keeps failing, an older release made the latest, a formula of the build's own, a bad CI signature, an artifact with a file too many or too few, a zip with a link, a folder or a size that lies, a tag signed by an unpinned key, an older version replayed, a file swapped before or as it's published, a release someone else published, a failure mid-upload and its retry, the release list past ten pages, a base on an old snapshot, and a state that would go backwards, and the parsers of outside input have fuzz tests. For bases, `base_test.go` and `basewait_test.go` cover a base built, re-signed and published as the base repository's latest; a checked root relabelled under another key, architecture, role, release or kernel; a build whose identity differs; a new build at an older snapshot or one over two days old; a run with no artifact passed over; a serial after its run; a file missing from its earlier release; a withdrawal asked for and one not; a re-sign of the newest base published while a newer one was never published; pruning, and an immutable release; the base repository's alerts; a release held for its base, then published by its keys, by release-now, or after 24 hours with an alert; and a release published by a releases-only run while a base builds. `vmbuild_test.go` runs `BaseBuild` with real git repositories, a stub `release.sh` and the test binary standing in for QEMU, passt's socket and the VM, and `vm_test.go` checks QEMU's command line and its sandbox's, which it also runs with the real `bwrap` where there is one, what comes back from the VM, and the time limits of the commands a base's build runs outside it.
