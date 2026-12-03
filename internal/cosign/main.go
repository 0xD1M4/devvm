package cosign

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// usage is devvm-cosign's help.
const usage = `devvm-cosign: the co-signer of devvm's releases and bases.

  devvm-cosign [-config FILE] run          sign and publish each build CI handed over whose rebuild matches
  devvm-cosign [-config FILE] releases     the same for releases only, while a base's build holds run
  devvm-cosign [-config FILE] init         write the first state.json, from what GitHub has published
  devvm-cosign [-config FILE] check        check the config, the keys and the devvm checkout, offline
  devvm-cosign [-config FILE] retry TAG    rebuild TAG again, though its last rebuild didn't match
  devvm-cosign [-config FILE] ack TAG      clear TAG's alert, once you've dealt with it
  devvm-cosign [-config FILE] withdraw KEY sign the next index CI hands over without the root KEY, unbuilt
  devvm-cosign [-config FILE] release-now VERSION
                                           publish VERSION without waiting for its base
  devvm-cosign [-config FILE] failed       tell the config's notify command that a run failed

FILE is /etc/devvm-cosign/config.toml by default. run, init and check read
the key files from systemd's credentials when CREDENTIALS_DIRECTORY is set.
`

// An Env is what devvm-cosign reads from its environment: systemd's
// credentials folder, "" outside a unit that loads them.
type Env struct {
	Credentials string
}

// Main runs devvm-cosign with args, its log on log, and returns its exit
// status: 0 when everything it tried worked, 1 when something failed or a
// refusal or alert is waiting for a maintainer, and 2 for a usage error.
// It first makes the process non-dumpable, so no other process of its
// user, such as a build's that escaped its container, can read its
// memory, where its keys are.
func Main(ctx context.Context, args []string, env Env, log io.Writer) int {
	if err := undumpable(); err != nil {
		fmt.Fprintf(log, "devvm-cosign: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("devvm-cosign", flag.ContinueOnError)
	fs.SetOutput(log)
	fs.Usage = func() { fmt.Fprint(log, usage) }
	config := fs.String("config", DefaultConfig, "the config file")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	cmd, tag := "run", ""
	switch a := fs.Args(); {
	case len(a) == 0:
	case len(a) == 1 && (a[0] == "run" || a[0] == "releases" || a[0] == "init" || a[0] == "check" || a[0] == "failed"):
		cmd = a[0]
	case len(a) == 2 && (a[0] == "retry" || a[0] == "ack" || a[0] == "withdraw" || a[0] == "release-now"):
		cmd, tag = a[0], a[1]
	default:
		fmt.Fprintf(log, "devvm-cosign: not a command: %s\n", strings.Join(a, " "))
		fs.Usage()
		return 2
	}
	if err := run(ctx, cmd, tag, *config, env, log); err != nil {
		fmt.Fprintf(log, "devvm-cosign: %v\n", err)
		return 1
	}
	return 0
}

// run runs cmd with the config at path.
func run(ctx context.Context, cmd, tag, path string, env Env, log io.Writer) error {
	if cmd == "failed" {
		return failed(ctx, path, log)
	}
	if cmd == "retry" || cmd == "ack" || cmd == "withdraw" || cmd == "release-now" {
		c, err := ReadConfig(path)
		if err != nil {
			return err
		}
		lock := filepath.Join(c.StateDir, "lock")
		unlock, err := LockFile(lock, false)
		if err != nil {
			// A run holds it, a release's build perhaps: wait, saying so.
			fmt.Fprintf(log, "devvm-cosign: waiting for a run to let the state's lock go (%v)\n", err)
			if unlock, err = LockFile(lock, true); err != nil {
				return err
			}
		}
		defer unlock()
		co := &Cosigner{State: Store{Path: filepath.Join(c.StateDir, "state.json")}, Log: log}
		switch cmd {
		case "withdraw":
			return co.Withdraw(tag)
		case "release-now":
			return co.ReleaseNow(tag)
		}
		return co.Clear(tag, cmd == "retry")
	}
	s, err := LoadConfig(path, env.Credentials)
	if err != nil {
		return err
	}
	c := New(s, log)
	if cmd == "check" {
		b, ok := c.Builder.(ReleaseBuild)
		if ok {
			if err := b.checkCheckout(ctx); err != nil {
				return err
			}
		}
		fmt.Fprintf(log, "devvm-cosign: %s checks out: %d tag signers, its release key %s, devvm %s\n",
			path, len(s.Signers), keyID(s.Release), s.Devvm.Commit[:12])
		return nil
	}
	if cmd == "init" {
		unlock, err := Lock(s.StateDir)
		if err != nil {
			return err
		}
		defer unlock()
		return c.Init(ctx)
	}
	// run and releases take the state's lock themselves, and a base's
	// build lets it go while it builds.
	c.Lock = func(wait bool) (func(), error) { return LockFile(filepath.Join(s.StateDir, "lock"), wait) }
	c.BaseLock = func() (func(), error) { return LockFile(filepath.Join(s.StateDir, "base.lock"), false) }
	// What failed, for devvm-cosign failed, which the units' OnFailure=
	// runs: first that this run started, so one that's killed or times out
	// isn't told as an earlier run's failure, then how it ended.
	last := filepath.Join(s.StateDir, lastFailure(cmd))
	started := time.Now().UTC().Format(time.RFC3339)
	if err := writeWhole(last, []byte(started+": a run started and didn't finish: it was stopped, killed or timed out\n"), 0o600); err != nil {
		return err
	}
	if cmd == "releases" {
		err = c.Releases(ctx)
	} else {
		err = c.Run(ctx)
	}
	if err == nil {
		return os.Remove(last)
	}
	if werr := writeWhole(last, []byte(started+": "+err.Error()+"\n"), 0o600); werr != nil {
		fmt.Fprintf(log, "devvm-cosign: %v\n", werr)
	}
	return err
}

// lastFailure is the state folder's record of the last failures of cmd,
// run or releases: one each, as a releases-only run goes while a run
// builds a base, and neither may clear the other's.
func lastFailure(cmd string) string { return "last-failure-" + cmd + ".txt" }

// failed tells the maintainer that a devvm-cosign unit failed, through
// the config's notify command: devvm-cosign-failed.service runs it, as
// the units' OnFailure=. It reads no key, so it runs whatever failed.
func failed(ctx context.Context, path string, log io.Writer) error {
	c, err := ReadConfig(path)
	if err != nil {
		return err
	}
	if len(c.Notify) == 0 {
		return nil
	}
	text := "A devvm-cosign run failed or holds something for you: journalctl -u 'devvm-cosign@*' says why.\n"
	for _, cmd := range []string{"run", "releases"} {
		if last, err := readFile(filepath.Join(c.StateDir, lastFailure(cmd)), maxNotify/2, 0); err == nil {
			text += "The last failure devvm-cosign " + cmd + " recorded, at " + string(last)
		}
	}
	return notify(ctx, c.Notify, text, log)
}

// keyID is k's co-signer key's ID, as minisign prints it.
func keyID(k Kind) string {
	id := k.Secret.Public().ID
	return strings.ToUpper(fmt.Sprintf("%x", []byte{id[7], id[6], id[5], id[4], id[3], id[2], id[1], id[0]}))
}

// New is the co-signer the setup describes, logging to log.
func New(s *Setup, log io.Writer) *Cosigner {
	http := NewHTTP(false)
	repos := []string{name(s.Repo), name(s.Tap)}
	if s.Config.Base != nil {
		repos = append(repos, name(s.Config.Base.Repo))
	}
	tok := &AppToken{
		API: s.API, HTTP: http, AppID: s.App.ID, Installation: s.App.Installation, Key: s.AppKey, Repos: repos,
	}
	rb := ReleaseBuild{
		Checkout: s.Devvm.Checkout, Commit: s.Devvm.Commit, GitURL: s.GitURL, Signers: s.Signers,
		Runtime: s.Runtime, Src: filepath.Join(s.StateDir, "src"), Work: filepath.Join(s.BuildDir, "work"),
		Cache: filepath.Join(s.StateDir, "cache"), Log: log,
	}
	var bb BaseBuilder = NoBaseBuild{}
	if s.Config.Base != nil && s.Config.Base.VM != nil {
		// Its clones and its release.sh's work in folders of the base's own,
		// which a releases-only run never empties.
		base := rb
		base.Src, base.Work = filepath.Join(s.StateDir, baseSrc), filepath.Join(s.BuildDir, "work-base")
		// The VMs' disks and QEMU's temp files are in the
		// state folder, which no build's container can reach: one that
		// escaped could otherwise swap a disk for a link to a key before
		// QEMU opens it.
		bb = BaseBuild{ReleaseBuild: base, VM: *s.Config.Base.VM, Images: filepath.Join(s.StateDir, "images"), Disks: filepath.Join(s.StateDir, vmWork)}
	}
	return &Cosigner{
		GitHub: Client{API: s.API, Uploads: s.Uploads, HTTP: http, Tokens: tok},
		Repo:   s.Repo, Tap: s.Tap, Release: s.Release, Base: s.Base,
		Builder:     rb,
		BaseBuilder: bb,
		State:       Store{Path: filepath.Join(s.StateDir, "state.json")},
		Dir:         s.StateDir,
		Work:        filepath.Join(s.BuildDir, "work"),
		Log:         log,
	}
}

func name(repo string) string { _, n, _ := strings.Cut(repo, "/"); return n }
