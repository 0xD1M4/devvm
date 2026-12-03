//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// downloadSection checks devvm's download of its published base, from a
// base this run publishes itself: devvm-basebuild builds and packs it on
// this machine, in its container, at the snapshot of the hour before now
// (kept for later runs while its snapshot is under 40 days old and its
// recipe the same), an index of its entries is signed with base keys of
// the run's own, and a server on this machine serves it as devvmhq/base
// does. Each check downloads into a fresh data folder of its own, and a
// Lima home of its own, which the section deletes: a first run downloads
// base and makes no build VM, and a VM on it boots its root and kernel;
// devvm update downloads a kernel bundle that's gone, and its full set,
// with no build VM; a download cut halfway keeps its part and the next run goes on from it;
// and a base one key alone signed is refused, and base is built here.
func downloadSection(s *S) {
	d := &pubBase{s: s, cache: filepath.Join(slotWork(0), "basebuild", runtime.GOARCH)}
	s.Defer(d.cleanup)
	s.Check("devvm-basebuild builds and packs the published base on this machine, in its container", d.publish, Builds(), Tail(20))
	s.Check("a fresh data folder downloads base, signed two of three, with no build VM", d.first, Tail(20))
	s.Check("a VM on the downloaded base boots its root, with its key, and its kernel", d.boots, Tail(20))
	s.Check("devvm update downloads a gone kernel bundle and its full set from the published base, with no build VM", d.kernels, Tail(20))
	s.Check("with Ubuntu's snapshot service unreachable, a base of other features builds here at the published base's snapshot, from its record's lists", d.atRecord, Builds(), Tail(20))
	s.Check("a download cut halfway keeps its part, and the next run goes on from it", d.resume, Tail(20))
	s.Check("a base one key alone signed is refused, and base is built on this machine", d.refused, Tail(20))
}

// pubBase is the section's state: the cache of devvm-basebuild's
// output, the server, the release it serves and its keys, and each
// check's folder.
type pubBase struct {
	s       *S
	cache   string
	srv     *buildtest.BaseServer
	keys    buildtest.BaseSigners
	index   baseindex.Index
	files   map[string][]byte
	homes   []string // the checks' folders, each with its Lima home
	release string   // the kernel's release, as uname -r says it
	// firstEnv and firstDir are the first download's environment and
	// folder, which a VM is then made in.
	firstEnv []string
	firstDir string
}

// downloadTools is what the section runs on this machine: Docker on
// macOS, podman on Linux, for devvm-basebuild's container.
func downloadTools() []tool {
	if runtime.GOOS == "darwin" {
		return []tool{{"docker", "-", "-", "-"}}
	}
	return []tool{{"podman", "-", "podman", "podman"}}
}

// publish builds devvm-basebuild and, unless its cache holds this
// recipe's base of a snapshot under 40 days old, the published base;
// then serves it, signed by CI's and the co-signer's keys of the run's
// own, over TLS.
func (d *pubBase) publish() error {
	bin := filepath.Join(d.s.sb.work, "devvm-basebuild")
	if _, err := d.s.Run(Cmd{Args: []string{"go", "build", "-o", bin, "./cmd/devvm-basebuild"}, Dir: d.s.sb.root, Env: []string{"CGO_ENABLED=0"}}); err != nil {
		return err
	}
	fr, err := d.cached(bin)
	if err != nil {
		return err
	}
	if fr == nil {
		at := ubuntu.SnapshotBefore(time.Now())
		_ = os.RemoveAll(d.cache)
		if err := os.MkdirAll(d.cache, 0o700); err != nil {
			return err
		}
		// In the checkout, whose scripts/base-builder.digest names its image.
		build := Cmd{Args: []string{bin, "build", "--snapshot", at, "--out", d.cache, "--runtime", downloadTools()[0].cmd}, Dir: d.s.sb.root}
		if _, err := d.s.Run(build); err != nil {
			_ = os.RemoveAll(d.cache)
			return err
		}
		if fr, err = d.fragment(); err != nil {
			return err
		}
	}
	return d.serve(*fr)
}

// cached is the cache's fragment, when it's of this recipe's root and
// kernel bundle, by their keys, and of a snapshot under 40 days old; nil
// otherwise.
func (d *pubBase) cached(bin string) (*baseindex.Fragment, error) {
	fr, err := d.fragment()
	if err != nil {
		return nil, nil //nolint:nilerr // no cache, or a broken one: build again
	}
	at, err := ubuntu.ParseSnapshotTime(fr.Snapshot)
	if err != nil || time.Since(at) > 40*24*time.Hour || len(fr.Roots) != 1 {
		return nil, nil //nolint:nilerr // too old for an index to take: build again
	}
	res, err := d.s.Run(Cmd{Args: []string{bin, "key", "--snapshot", fr.Snapshot}, Dir: d.s.sb.root})
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(res.Stdout) != fr.Roots[0].Key {
		return nil, nil // another recipe's
	}
	// The bundle's key hashes its own files, which a recipe can change
	// without changing the root's.
	if len(fr.Kernels) != 1 || fr.Kernels[0].Key != fr.Roots[0].Kernel {
		return nil, nil
	}
	k := fr.Kernels[0]
	b, err := image.NewBundle(assets.FS, k.PackageVersion, k.Arch, fr.Snapshot, k.Busybox)
	if err != nil || b.Key() != k.Key {
		return nil, nil //nolint:nilerr // another recipe's bundle: build again
	}
	d.s.Note("devvm-basebuild's base of " + fr.Snapshot + " from the cache")
	return fr, nil
}

// fragment reads the cache's index-ARCH.json.
func (d *pubBase) fragment() (*baseindex.Fragment, error) {
	b, err := os.ReadFile(filepath.Join(d.cache, "index-"+runtime.GOARCH+".json"))
	if err != nil {
		return nil, err
	}
	var fr baseindex.Fragment
	if err := json.Unmarshal(b, &fr); err != nil {
		return nil, err
	}
	return &fr, nil
}

// serve makes the index of fr, serial now, expiring in 30 days, each
// file in its release, and serves it with the base's, record's and
// kernel's files.
func (d *pubBase) serve(fr baseindex.Fragment) error {
	now := time.Now().UTC()
	serial, err := strconv.ParseUint(now.Format("20060102150405"), 10, 64)
	if err != nil {
		return err
	}
	tag := baseindex.Tag(serial)
	i := baseindex.Index{
		Format: baseindex.Format, Serial: serial, Expires: now.AddDate(0, 0, 30).Format(time.DateOnly), Snapshot: fr.Snapshot,
		Roots: fr.Roots, Kernels: fr.Kernels,
	}
	d.files = map[string][]byte{}
	for r := range i.Roots {
		// devvm trusts neither: they're for people and the co-signer.
		i.Roots[r].Tag, i.Roots[r].Commit = "v0.2.1", strings.Repeat("c", 40)
		if err := d.tag(i.Roots[r].Files, tag); err != nil {
			return err
		}
	}
	for k := range i.Kernels {
		d.release = i.Kernels[k].Release
		if err := d.tag(i.Kernels[k].Files, tag); err != nil {
			return err
		}
	}
	d.index, d.keys = i, buildtest.NewBaseSigners()
	d.srv = buildtest.NewBaseHandler()
	d.srv.Server = httptest.NewTLSServer(d.srv)
	d.s.Defer(func(context.Context) { d.srv.Close() })
	d.publishAs(minisign.CI, minisign.Cosign)
	return nil
}

// tag puts each of files in the release tag, reading the published
// files.
func (d *pubBase) tag(files []baseindex.File, tag string) error {
	for f := range files {
		files[f].Tag = tag
		b, err := os.ReadFile(filepath.Join(d.cache, files[f].Name))
		if err != nil {
			return err
		}
		d.files[files[f].Name] = b
	}
	return nil
}

// publishAs serves the index, signed by roles, as the latest release.
func (d *pubBase) publishAs(roles ...minisign.Role) {
	data, _ := json.Marshal(d.index) // strings, numbers and slices of them: it can't fail
	files := d.keys.Sign(data, d.index.Subject(), roles...)
	files[baseindex.Name] = data
	for name, b := range d.files {
		files[name] = b
	}
	d.srv.Publish(baseindex.Tag(d.index.Serial), files)
}

// home makes a check's folder, name: a data and a settings folder, every
// feature chosen, the server's CA trusted, and a Lima home of its own,
// short as Lima's sockets need. It returns the environment devvm runs in
// there.
func (d *pubBase) home(name string) ([]string, string, error) {
	if d.srv == nil {
		return nil, "", errNo
	}
	dir := filepath.Join(d.s.sb.work, "download-"+name)
	lima := fmt.Sprintf("/tmp/devvm-e2e-dl%d-%s", d.s.sb.o.slot, name)
	d.homes = append(d.homes, dir, lima)
	for _, p := range []string{dir, lima} {
		if err := os.RemoveAll(p); err != nil {
			return nil, "", err
		}
	}
	cas := filepath.Join(dir, "config", "devvm", "ca")
	if err := os.MkdirAll(cas, 0o700); err != nil {
		return nil, "", err
	}
	if err := os.WriteFile(filepath.Join(cas, "base.pem"), d.srv.CA(), 0o600); err != nil {
		return nil, "", err
	}
	features := `features = ["cli-tools", "fzf", "omb"]` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "config", "devvm", "config.toml"), []byte(features), 0o600); err != nil {
		return nil, "", err
	}
	if err := os.MkdirAll(lima, 0o700); err != nil {
		return nil, "", err
	}
	var keys []string
	for r, k := range d.keys {
		keys = append(keys, string(r)+"="+k.Public())
	}
	env := []string{
		"XDG_DATA_HOME=" + filepath.Join(dir, "data"), "XDG_CONFIG_HOME=" + filepath.Join(dir, "config"),
		"DEVVM_LIMA_HOME=" + lima, "LIMA_HOME=" + lima, "DEVVM_MESSAGES=names",
		"DEVVM_BASE_URL=" + d.srv.URL, "DEVVM_BASE_KEYS=" + strings.Join(keys, " "),
	}
	return env, dir, nil
}

// buildBase runs devvm build base in a check's environment.
func (d *pubBase) buildBase(env []string) (Res, error) {
	return d.s.Run(Cmd{Args: []string{d.s.sb.devvm, "build", "base"}, Env: env})
}

// first downloads base into a fresh data folder: devvm says where it
// came from, makes no build VM, records it as downloaded and keeps no
// download.
func (d *pubBase) first() error {
	env, dir, err := d.home("first")
	if err != nil {
		return err
	}
	res, err := d.buildBase(env)
	if err != nil {
		return err
	}
	d.firstEnv, d.firstDir = env, dir
	images := filepath.Join(dir, "data", "devvm", "images")
	runlog := readText(CaptureLine(res.Out, `^ *log_details file=(.*)$`))
	recs, _ := filepath.Glob(filepath.Join(images, "*", "record.json"))
	left, _ := filepath.Glob(filepath.Join(images, ".downloads", "*"))
	switch {
	case !HasLine(res.Out, "==> base_downloaded tag="+baseindex.Tag(d.index.Serial)):
		return errors.New("base wasn't downloaded")
	case strings.Contains(res.Out, "building_image") || strings.Contains(runlog, "limactl shell"):
		return errors.New("a build VM ran")
	case len(recs) != 1 || !strings.Contains(readText(recs[0]), `"download": {`):
		return fmt.Errorf("base's record isn't a download's: %q", recs)
	case len(left) != 0:
		return fmt.Errorf("downloads left: %q", left)
	}
	return slimFiles(images, filepath.Base(filepath.Dir(recs[0])))
}

// boots makes a VM on the downloaded base and checks, in it, that its
// root is the published root, by its key on the kernel's command line,
// and that it runs the published kernel; then deletes it.
func (d *pubBase) boots() error {
	env, first := d.firstEnv, d.firstDir
	if env == nil {
		return errNo
	}
	project := filepath.Join(first, "app")
	if err := os.MkdirAll(project, 0o700); err != nil {
		return err
	}
	script := `cat /proc/cmdline; echo; uname -r; echo "root-key=$(cat /devvm/base-key)"; exit` + "\n"
	res, err := d.s.Run(Cmd{Args: []string{d.s.sb.devvm, "--network", "open", "--agents", "none"}, Dir: project, Stdin: script, Env: env})
	defer func() {
		_, _ = d.s.Run(Cmd{Args: []string{d.s.sb.devvm, "rm", "--force", "--no-export"}, Dir: project, Env: env})
	}()
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
	}
	root := d.index.Roots[0].Key
	switch {
	case !strings.Contains(res.Out, "devvm.base="+root):
		return fmt.Errorf("the kernel's command line names no root %s", root)
	case !strings.Contains(res.Out, "root-key="+root):
		return fmt.Errorf("the root it booted isn't %s's", root)
	case !HasLine(strings.ReplaceAll(res.Out, "\r", ""), d.release):
		return fmt.Errorf("uname -r isn't the published kernel's %s", d.release)
	}
	return nil
}

// kernels deletes the current kernel bundle's folder in the downloaded
// base's data folder, asks for every module, and runs devvm update in a
// VM's folder: it downloads the bundle and its full set from the
// published base, with no build VM, and leaves no download; then the VM
// is deleted.
func (d *pubBase) kernels() error {
	env, first := d.firstEnv, d.firstDir
	if env == nil {
		return errNo
	}
	project := filepath.Join(first, "kern")
	if err := os.MkdirAll(project, 0o700); err != nil {
		return err
	}
	defer func() {
		_, _ = d.s.Run(Cmd{Args: []string{d.s.sb.devvm, "rm", "--force", "--no-export"}, Dir: project, Env: env})
	}()
	if res, err := d.s.Run(Cmd{Args: []string{d.s.sb.devvm, "--network", "open", "--agents", "none"}, Dir: project, Stdin: "exit\n", Env: env}); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
	}
	images := filepath.Join(first, "data", "devvm", "images")
	bundle := filepath.Join(images, "kernels", d.index.Kernels[0].Key)
	if err := os.Chmod(bundle, 0o700); err != nil { //nolint:gosec // G302: a folder, writable for its removal
		return err
	}
	if err := os.RemoveAll(bundle); err != nil {
		return err
	}
	config := filepath.Join(first, "config", "devvm", "config.toml")
	full := `features = ["cli-tools", "fzf", "omb"]` + "\n" + `kernel-modules = "full"` + "\n"
	if err := os.WriteFile(config, []byte(full), 0o600); err != nil {
		return err
	}
	res, err := d.s.Run(Cmd{Args: []string{d.s.sb.devvm, "update", "--force"}, Dir: project, Stdin: "exit\n", Env: env})
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
	}
	runlog := readText(CaptureLine(res.Out, `^ *log_details file=(.*)$`))
	left, _ := filepath.Glob(filepath.Join(images, ".downloads", "*"))
	switch {
	case strings.Contains(res.Out, "kernel_building") || strings.Contains(res.Out, "building_full_set") || strings.Contains(runlog, "limactl shell"):
		return errors.New("a kernel was built")
	case strings.Contains(res.Out, "kernel_download_fallback"):
		return fmt.Errorf("it didn't download:\n%s", lastLines(res.Out, 10))
	case !Exists(filepath.Join(bundle, "bundle.txt")) || !Exists(filepath.Join(bundle, "modules-full.erofs")):
		return errors.New("the bundle or its full set isn't there")
	case len(left) != 0:
		return fmt.Errorf("downloads left: %q", left)
	}
	return nil
}

// atRecord builds base on this machine in the downloaded base's data
// folder, with features the index has no root for, so the build stands
// in for a download, at the pinned snapshot, the published base's: with
// the snapshot service at an address nothing answers on, in Go and in the
// build VM, its InRelease files and lists come from the record the
// download kept, and apt asks the service for nothing. The cloud image
// the build VM boots is the run's own, linked in, as a download pins
// none.
func (d *pubBase) atRecord() error {
	env, first := d.firstEnv, d.firstDir
	if env == nil {
		return errNo
	}
	images := filepath.Join(first, "data", "devvm", "images")
	if err := linkCloudImage(d.s.Paths.Images, images); err != nil {
		return err
	}
	config := filepath.Join(first, "config", "devvm", "config.toml")
	saved, _ := os.ReadFile(config)
	defer func() { _ = os.WriteFile(config, saved, 0o600) }()
	if err := os.WriteFile(config, []byte(`features = ["fzf"]`+"\n"), 0o600); err != nil {
		return err
	}
	res, err := d.s.Run(Cmd{Args: []string{d.s.sb.devvm, "build", "base"}, Env: append(append([]string{}, env...), "DEVVM_SNAPSHOT_URL=http://127.0.0.1:9/ubuntu")})
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
	}
	runlog := readText(CaptureLine(res.Out, `^ *log_details file=(.*)$`))
	switch {
	case !Matches(res.Out, `^==> base_download_none why=`) || !Matches(res.Out, `^==> building_image image=base key=`):
		return fmt.Errorf("base wasn't built here:\n%s", lastLines(res.Out, 10))
	case strings.Contains(res.Out, "snapshot_pinned"):
		return errors.New("it pinned a snapshot")
	case !Matches(runlog, `^\+ limactl shell .* sudo bash -s -- sources http://127\.0\.0\.1:9/ubuntu/`+d.index.Snapshot+`$`):
		return errors.New("the build wasn't at the published base's snapshot")
	case Matches(runlog, `^(Get|Hit|Err|Ign):[0-9]+ http://127\.0\.0\.1:9/`):
		return errors.New("apt asked the snapshot service")
	}
	return nil
}

// linkCloudImage links the cloud image pinned in the images folder from
// into the one to, with its pin, unless to has one pinned.
func linkCloudImage(from, to string) error {
	if Exists(filepath.Join(to, "ubuntu.json")) {
		return nil
	}
	imgs, err := filepath.Glob(filepath.Join(from, "ubuntu", "*.img"))
	if err != nil {
		return err
	}
	if len(imgs) == 0 {
		return fmt.Errorf("no cloud image in %s", from)
	}
	if err := os.MkdirAll(filepath.Join(to, "ubuntu"), 0o700); err != nil {
		return err
	}
	for _, img := range imgs {
		if err := os.Link(img, filepath.Join(to, "ubuntu", filepath.Base(img))); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	b, err := os.ReadFile(filepath.Join(from, "ubuntu.json"))
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(to, "ubuntu.json"), b, 0o600)
}

// resume cuts the root's file halfway with a 403 after it, then checks
// the part is kept and the next run takes the rest.
func (d *pubBase) resume() error {
	env, dir, err := d.home("resume")
	if err != nil {
		return err
	}
	base := d.index.Roots[0].Files[0]
	d.srv.Fail(base.Name, buildtest.Failure{Cut: base.Size / 2}, buildtest.Failure{Status: http.StatusForbidden})
	res, err := d.buildBase(env)
	part := filepath.Join(dir, "data", "devvm", "images", ".downloads", base.SHA256+".part")
	fi, serr := os.Stat(part)
	switch {
	case err == nil:
		return errors.New("a cut download made base")
	case !Matches(res.Out, `^devvm: base_download_stalled why=`):
		return fmt.Errorf("it didn't stall:\n%s", lastLines(res.Out, 10))
	case serr != nil:
		return fmt.Errorf("its part: %w", serr)
	case fi.Size() != base.Size/2:
		return fmt.Errorf("its part is %d bytes, not %d", fi.Size(), base.Size/2)
	}
	if res, err = d.buildBase(env); err != nil {
		return err
	}
	got := d.srv.Ranges(base.Name)
	switch {
	case !HasLine(res.Out, "==> base_downloaded tag="+baseindex.Tag(d.index.Serial)):
		return errors.New("base wasn't downloaded")
	case len(got) == 0 || got[len(got)-1] != "bytes="+strconv.FormatInt(base.Size/2, 10)+"-":
		return fmt.Errorf("the second run asked for %q", got)
	case Exists(part):
		return errors.New("its part stayed")
	}
	return nil
}

// refused serves the index with CI's signature alone, under a new serial,
// and checks a fresh data folder refuses it and starts building base,
// which it stops there.
func (d *pubBase) refused() error {
	if d.srv == nil {
		return errNo
	}
	d.index.Serial++
	for r := range d.index.Roots {
		for f := range d.index.Roots[r].Files {
			d.index.Roots[r].Files[f].Tag = baseindex.Tag(d.index.Serial)
		}
	}
	for k := range d.index.Kernels {
		for f := range d.index.Kernels[k].Files {
			d.index.Kernels[k].Files[f].Tag = baseindex.Tag(d.index.Serial)
		}
	}
	d.publishAs(minisign.CI)
	env, _, err := d.home("refused")
	if err != nil {
		return err
	}
	p, err := d.s.Start(Cmd{Args: []string{d.s.sb.devvm, "build", "base"}, Env: env})
	if err != nil {
		return err
	}
	defer p.Stop()
	return d.s.Until(8*time.Minute, func() error {
		out := p.Out()
		switch {
		case Matches(out, `^==> base_download_refused why=base-\d+'s base-index\.json: 1 of the base's 3 signatures check out, not 2`) &&
			Matches(out, `^==> building_image image=base key=`):
			return nil
		case !p.Running():
			return fmt.Errorf("it ended:\n%s", lastLines(out, 10))
		}
		return errors.New("not yet building")
	})
}

// cleanup deletes the checks' VMs and folders: each Lima home's
// instances, then the folders. The cache of devvm-basebuild's base stays
// for the next run.
func (d *pubBase) cleanup(ctx context.Context) {
	for i := 1; i < len(d.homes); i += 2 {
		env := append(os.Environ(), "LIMA_HOME="+d.homes[i])
		list := exec.CommandContext(ctx, "limactl", "list", "-q")
		list.Env = env
		out, err := list.Output()
		if err != nil {
			continue
		}
		for n := range strings.FieldsSeq(string(out)) {
			del := exec.CommandContext(ctx, "limactl", "delete", "-f", n)
			del.Env = env
			_ = del.Run()
		}
	}
	for _, p := range d.homes {
		_ = os.RemoveAll(p)
	}
}
