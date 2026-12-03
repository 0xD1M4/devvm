// Package cosign is devvm-cosign, the co-signer of devvm's releases and
// bases: a program of its own (cmd/devvm-cosign) on a Linux machine of
// the maintainer's, which a systemd timer runs hourly. CI's token can only
// read the repo, so CI hands each build over as a workflow artifact. Each
// run, for each build it hasn't published, the co-signer checks CI's
// signature and every file, rebuilds it with its own pinned devvm, signs
// the manifest when the two builds match, then makes the release itself,
// uploads every file, and publishes it once two of the three keys signed
// it, the tap's formulas, which it renders from the signed SHA256SUMS,
// included. It's the only thing that makes or publishes a release, and a
// release published without it is an alert. Everything it trusts is in
// its own config, never read from GitHub or from what it builds.
//
// It imports the standard library, BurntSushi/toml for its config,
// internal/minisign and internal/baseindex, a published base's index,
// alone (depguard and the structure test hold it to them), so it can't
// reach the rest of devvm's code, and nothing of devvm's imports it.
//
// The files:
//
//   - main.go: the command line (Main), and New, the co-signer a config
//     describes; notify.go, the maintainer's notify command; dumpable_*.go,
//     the process made non-dumpable;
//   - config.go: config.toml (LoadConfig, ReadConfig), its keys, read from
//     systemd's credentials, and their files' modes;
//   - cosigner.go: a run (Cosigner.Run), what's held for the maintainer
//     (held, Clear), and the first state (Init);
//   - release.go: a release CI handed over: its checks, rebuild,
//     signature, release, publish and the tap (finish), and a published
//     release's checks;
//   - base.go: a base CI handed over, its checks against the co-signer's
//     own builds (checkEntries), its signing with or without a build, a
//     withdrawal, and its publishing to the base repository;
//     baserepo.go, that repository watched and pruned, the state's lock
//     let go while a base builds (unlocked), and devvm-cosign withdraw and
//     release-now;
//   - vm.go: a base's build (BaseBuild), its tag checked and its
//     devvm-basebuild built as a release is, in a throwaway KVM VM
//     (VMConfig.runWith) whose QEMU runs in bwrap's sandbox
//     (VMConfig.sandbox); space_linux.go, the room its disks need;
//   - files.go: CI's artifact staged and checked, uploads that are safe
//     to retry, a release's exact check, the rebuild's comparison and its
//     report; artifact.go, the artifact's download and its unzip;
//   - formula.go: the tap's formulas and a release's notes, from the tag;
//   - manifest.go: SHA256SUMS, base-index.json and versions;
//   - build.go: the rebuild (ReleaseBuild, with release.sh --tag), the
//     tag's checks (fetchTag), and the BaseBuilder seam;
//   - sshsig.go: git's SSH tag signatures, checked against the pinned
//     signers;
//   - state.go: state.json, written whole, never backwards;
//   - github.go and actions.go: every GitHub call (Client), and app.go its
//     token, a GitHub App's installation token;
//   - lock_unix.go: one run at a time.
package cosign
