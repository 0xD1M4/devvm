//go:build e2e

package e2e

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// oldRelease is a release whose VMs the upgrade section makes: its
// version, the SHA-256s of its release archives, as its GitHub release
// lists them, by OS and architecture, and whether today's devvm moves its
// VMs' ssh port, the one Lima edit an upgrade from it makes, and whether
// its VMs need a layer that installs jq, as its base built from today's
// Ubuntu lacks the jq its setup runs, which its VMs made back then had.
type oldRelease struct {
	version string
	sums    map[string]string
	sshMove bool
	jqLayer bool
}

// upgradeFrom are the releases users upgrade from: 0.1.0, the last
// release, and 0.2.0-rc.1, the release candidate before the slim base.
func upgradeFrom() []oldRelease {
	return []oldRelease{
		{version: "0.1.0", sshMove: true, jqLayer: true, sums: map[string]string{
			"darwin-amd64": "02bca134c16b0595d7a593b5eaa135fd6de0ccf1e1c3edd04c04a14cac609526",
			"darwin-arm64": "8a1ac86fa25b7d72399a5fa08b0baf5fac71dd5a0ddd8985d7be0a75c908a855",
			"linux-amd64":  "fc939a651614917404766c8bf1c7f64aed8c136605e133e0602c55101a82284c",
			"linux-arm64":  "7f5c4c5c43b2d9a24bc2c394b54d31659ad1782ff0067e5a46fd918883c41440",
		}},
		{version: "0.2.0-rc.1", sums: map[string]string{
			"darwin-amd64": "7fccd612489725198df2ba67a10c27620ac1443a7104d90b0cf7c558d6f4afeb",
			"darwin-arm64": "de6fd5665778ff59e315cb62b5fc285582ea50d4457b950c049111a4fc3b01ca",
			"linux-amd64":  "431d7d6fb90e89468ab7ad73f28afdc75aa9ca5223d9ac2688a038b9338ec2d8",
			"linux-arm64":  "e6bd26e17f4acad7d02e5bfce531156e61fd8719d9926b76c6aa8afcd8f65cfe",
		}},
	}
}

// upgradeSection: an upgrade from each release users have (upgradeFrom),
// one after the other (upgradeFromRelease).
func upgradeSection(s *S) {
	s.Section("upgrade")
	for _, r := range upgradeFrom() {
		upgradeFromRelease(s, r)
	}
}

// upgradeFromRelease: an upgrade from release r. Its own devvm, downloaded
// and checked against its pinned SHA-256, makes two legacy VMs in a data
// folder, a config folder and a Lima home of r's own, made new each run
// so it never sees a newer layout. Today's devvm then starts both as
// they are, without a Lima edit but the ssh port's where r's moves, says
// once that new VMs get the slim layout, and migrates the data folder,
// which r's devvm then refuses. devvm update moves one VM to the slim
// layout with its home folder, and a file outside it is gone, while the
// other still launches on the legacy layout. Both go at the end, with
// r's folders.
func upgradeFromRelease(s *S, r oldRelease) {
	from := r.version
	tag := strings.ReplaceAll(from, ".", "")
	u := &upgrader{s: s, rel: r, root: filepath.Join(s.sb.work, "upgrade-"+tag), lima: s.sb.lima + "-up" + tag}
	u.env = []string{
		"XDG_DATA_HOME=" + filepath.Join(u.root, "data"), "XDG_CONFIG_HOME=" + filepath.Join(u.root, "config"),
		"DEVVM_LIMA_HOME=" + u.lima, "LIMA_HOME=" + u.lima, "DEVVM_SECRET_SERVICE=" + s.sb.service + "-up",
		"DEVVM_MESSAGES=names",
	}
	defer u.cleanup()
	// config is a VM's Lima config, its ssh port left out where r's moves:
	// r chose it from the whole range, and today's devvm moves it onto the
	// ports browsers refuse.
	config := func(vm string) string {
		c := readText(filepath.Join(u.lima, vm, "lima.yaml"))
		if r.sshMove {
			c = regexp.MustCompile(`(?m)^  localPort: [0-9]+$`).ReplaceAllString(c, "")
		}
		return c
	}
	var old string
	s.Check("devvm "+from+"'s release, checked against its pinned SHA-256", func() error {
		var err error
		old, err = u.release()
		return err
	})
	var a, b, adir, bdir string
	s.Check("devvm "+from+" makes two VMs, one with a file in its home folder and one outside it", func() error {
		if old == "" {
			return errNo
		}
		if err := u.fresh(); err != nil {
			return err
		}
		var err error
		if adir, err = s.NewProject("up" + tag + "-a"); err != nil {
			return err
		}
		if bdir, err = s.NewProject("up" + tag + "-b"); err != nil {
			return err
		}
		args := []string{"--network", "open", "--agents", "none"}
		if r.jqLayer {
			args = append(args, "--layers", "e2ejq")
		}
		if res, err := u.run(old, adir, "touch ~/e2e-kept && sudo touch /opt/e2e-gone\nexit\n", args...); err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		if res, err := u.run(old, bdir, "exit\n", args...); err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		for _, d := range []string{adir, bdir} {
			if r, err := u.run(old, d, "", "stop"); err != nil {
				return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 10))
			}
		}
		if a, b = u.vmOf("up"+tag+"-a"), u.vmOf("up"+tag+"-b"); a == "" || b == "" {
			return fmt.Errorf("no VMs for its projects (%q, %q)", a, b)
		}
		return nil
	}, Builds())
	s.Check("today's devvm starts both "+from+" VMs without a Lima edit, saying once that new VMs get the slim layout", func() error {
		if a == "" || b == "" {
			return errNo
		}
		for _, v := range []struct {
			vm, dir string
			first   bool
		}{{a, adir, true}, {b, bdir, false}} {
			before := config(v.vm)
			r, err := u.run(s.sb.devvm, v.dir, "exit\n")
			switch {
			case err != nil:
				return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 20))
			case strings.Contains(r.Out, "slim_base_new vm="+v.vm) != v.first:
				return fmt.Errorf("%s: slim_base_new said %v, want %v:\n%s", v.vm, !v.first, v.first, lastLines(r.Out, 20))
			case !strings.Contains(r.Out, "vm_outdated"):
				return fmt.Errorf("%s isn't outdated:\n%s", v.vm, lastLines(r.Out, 20))
			case before == "" || config(v.vm) != before:
				return fmt.Errorf("%s's Lima config changed", v.vm)
			case strings.Contains(u.state(v.vm), `"layout"`):
				return fmt.Errorf("%s isn't legacy any more", v.vm)
			}
		}
		if v := strings.TrimSpace(readText(filepath.Join(u.root, "data", "devvm", "version"))); v != "2" {
			return fmt.Errorf("the data folder's layout version is %q, not 2", v)
		}
		return nil
	})
	s.Check("devvm "+from+" then refuses the data folder, whose layout is newer", func() error {
		if old == "" || a == "" {
			return errNo
		}
		r, err := u.run(old, adir, "", "ls")
		// 0.1.0 says it in words: names mode came later.
		if err == nil || !strings.Contains(r.Out, "layout_newer") && !strings.Contains(r.Out, "newer devvm") {
			return fmt.Errorf("devvm %s wasn't refused (%w):\n%s", from, err, lastLines(r.Out, 10))
		}
		return nil
	})
	s.Check("devvm update moves a "+from+" VM to the slim layout, keeping its home folder and nothing outside it", func() error {
		if a == "" {
			return errNo
		}
		r, err := u.run(s.sb.devvm, adir, "test -e ~/e2e-kept && echo home-kept; test -e /opt/e2e-gone || echo opt-gone\nexit\n", "update", "--force")
		switch {
		case err != nil:
			return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 20))
		case !strings.Contains(u.state(a), `"layout": "slim"`):
			return fmt.Errorf("%s isn't slim:\n%s", a, lastLines(r.Out, 20))
		case !Matches(r.Stdout, `^home-kept$`) || !Matches(r.Stdout, `^opt-gone$`):
			return fmt.Errorf("its home folder wasn't kept, or /opt was:\n%s", lastLines(r.Out, 20))
		case u.status(a) != "Running":
			return fmt.Errorf("%s isn't running", a)
		case u.status("devvm-"+a[strings.LastIndex(a, "-")+1:]+"-old") != "":
			return errors.New("the old machine is still there")
		}
		return nil
	}, Builds())
	s.Check("the other "+from+" VM still launches on the legacy layout", func() error {
		if b == "" {
			return errNo
		}
		before := readText(filepath.Join(u.lima, b, "lima.yaml"))
		if r, err := u.run(s.sb.devvm, bdir, "", "stop"); err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 10))
		}
		r, err := u.run(s.sb.devvm, bdir, "exit\n")
		switch {
		case err != nil:
			return fmt.Errorf("%w\n%s", err, lastLines(r.Out, 20))
		case strings.Contains(r.Out, "slim_base_new"):
			return errors.New("slim_base_new said again")
		case strings.Contains(u.state(b), `"layout"`):
			return fmt.Errorf("%s isn't legacy any more", b)
		case readText(filepath.Join(u.lima, b, "lima.yaml")) != before:
			return fmt.Errorf("%s's Lima config changed", b)
		}
		return nil
	})
	for _, d := range []string{adir, bdir} {
		if d != "" {
			_, _ = u.run(s.sb.devvm, d, "", "rm", "--force", "--no-export")
		}
	}
}

// upgrader is the upgrade from rel's: its folders, under root, its Lima
// home, and the environment both devvms run in.
type upgrader struct {
	s          *S
	rel        oldRelease
	root, lima string
	env        []string
}

// run runs the devvm at bin with args in dir, with input (none when
// empty), in the section's folders.
func (u *upgrader) run(bin, dir, input string, args ...string) (Res, error) {
	return u.s.Run(Cmd{Args: append([]string{bin}, args...), Dir: dir, Stdin: input, Env: u.env})
}

// limactl runs limactl in the section's Lima home.
func (u *upgrader) limactl(args ...string) (Res, error) {
	return u.s.Run(Cmd{Args: append([]string{"limactl"}, args...), Env: u.env})
}

// status is a VM's status in the section's Lima home, "" when it has none.
func (u *upgrader) status(vm string) string {
	r, err := u.limactl("list", "--format", "{{.Status}}", vm)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(r.Stdout)
}

// vmOf is the VM of the project folder name, by its name's prefix in the
// section's Lima home.
func (u *upgrader) vmOf(name string) string {
	r, err := u.limactl("list", "-q")
	if err != nil {
		return ""
	}
	for _, l := range strings.Fields(r.Stdout) {
		if strings.HasPrefix(l, "devvm-"+name+"-") && !strings.HasSuffix(l, "-old") {
			return l
		}
	}
	return ""
}

// state is a VM's vm.json in the section's data folder.
func (u *upgrader) state(vm string) string {
	hash := vm[strings.LastIndex(vm, "-")+1:]
	return readText(filepath.Join(u.root, "data", "devvm", "vms", hash, "vm.json"))
}

// fresh empties the section's folders, deleting what an earlier run's
// VMs left in its Lima home, chooses base's features so nothing asks, and
// writes the jq layer where the release needs it.
func (u *upgrader) fresh() error {
	u.cleanup()
	cfg := filepath.Join(u.root, "config", "devvm")
	for _, d := range []string{filepath.Join(u.root, "data"), filepath.Join(cfg, "layers"), u.lima} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if u.rel.jqLayer {
		jq := "#!/bin/bash\nset -e\nsudo apt-get update -q\nsudo DEBIAN_FRONTEND=noninteractive apt-get install -y -q jq\n"
		if err := os.WriteFile(filepath.Join(cfg, "layers", "e2ejq.sh"), []byte(jq), 0o600); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(cfg, "config.toml"), []byte("features = []\n"), 0o600)
}

// cleanup deletes every VM in the section's Lima home and its folders,
// after stopping the VMs' proxies, either devvm's, which would otherwise
// wait for a hostagent that's gone.
func (u *upgrader) cleanup() {
	for _, p := range []string{"_proxy -config " + u.root + "/", "_proxy-child -for " + u.root + "/"} {
		_, _ = u.s.Run(Cmd{Args: []string{"pkill", "-f", p}})
	}
	if Exists(u.lima) {
		if r, err := u.limactl("list", "-q"); err == nil {
			for _, vm := range strings.Fields(r.Stdout) {
				_, _ = u.limactl("delete", "-f", vm)
			}
		}
	}
	_ = os.RemoveAll(u.lima)
	_ = os.RemoveAll(u.root)
}

// release is the path of rel's devvm for this machine, from its release
// archive, which it downloads once into the sandbox's state folder and
// checks against rel's pinned SHA-256 before each use.
func (u *upgrader) release() (string, error) {
	plat := runtime.GOOS + "-" + runtime.GOARCH
	v := u.rel.version
	want, ok := u.rel.sums[plat]
	if !ok {
		return "", errors.New("no release of devvm " + v + " for " + plat)
	}
	dir := filepath.Join(u.s.sb.work, "releases")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	name := "devvm-" + v + "-" + plat
	archive := filepath.Join(dir, name+".tar.gz")
	if sum, _ := fileSum(archive, -1); sum != want {
		url := "https://github.com/devvmhq/devvm/releases/download/v" + v + "/" + name + ".tar.gz"
		if err := download(u.s.r.window().ctx, url, archive); err != nil {
			return "", err
		}
	}
	sum, err := fileSum(archive, -1)
	if err != nil {
		return "", err
	}
	if sum != want {
		return "", fmt.Errorf("%s's SHA-256 is %s, not the pinned %s", archive, sum, want)
	}
	bin := filepath.Join(dir, name, "devvm")
	return bin, untarFile(archive, name+"/devvm", bin)
}

// download writes url's body to path, within 10 minutes.
func download(ctx context.Context, url, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// untarFile writes the regular file name in the gzipped tar archive to
// out, executable.
func untarFile(archive, name, out string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err != nil {
			return fmt.Errorf("%s in %s: %w", name, archive, err)
		}
		if h.Name != name || h.Typeflag != tar.TypeReg {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
			return err
		}
		w, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o700) //nolint:gosec // a program the section runs: only its owner's to run
		if err != nil {
			return err
		}
		if _, err := io.Copy(w, io.LimitReader(tr, 256<<20)); err != nil {
			_ = w.Close()
			return err
		}
		return w.Close()
	}
}
