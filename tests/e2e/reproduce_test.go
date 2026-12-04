//go:build e2e

package e2e

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/stubtest"
	"github.com/devvmhq/devvm/internal/upgrade"
	"github.com/devvmhq/devvm/packaging"
)

// reproduceSection checks that devvm's own build on this machine gives
// the bytes of the newest published base: the newest release's root on
// this machine's architecture and its kernel bundle, in the newest index
// at devvmhq/base, which two of the checkout's base keys must sign. That
// release's own devvm, built from the commit the index names, downloads
// the published base into a fresh data folder of its own, as a first run
// does, and what it downloaded must be the files this checkout's read of
// the index lists; then, with the base and its kernel bundle deleted and downloads
// off, it builds both on this machine at the snapshot the download
// pinned, and a VM on them builds the full set of the kernel's modules.
// Every file inside the published files, but the record's, must then be
// the file this machine built. A difference keeps what was built until
// the next run and writes the report that the weekly job
// (scripts/reproduce-base.sh) files as an issue. With no base keys in the
// checkout, the checks after the first are skipped; with them, no base
// published fails.
func reproduceSection(s *S) {
	p := &repro{s: s, dir: filepath.Join(s.sb.work, "reproduce"), report: filepath.Join(s.sb.work, reproReportName)}
	for _, f := range []string{reproReportName, reproPassedName, reproNoneName} {
		_ = os.Remove(filepath.Join(s.sb.work, f))
	}
	makeWritable(p.dir)
	_ = os.RemoveAll(p.dir) // a difference's files, kept from the last run
	s.Defer(p.cleanup)
	s.Check("the newest published base's index checks out two of three, with a root for this machine", p.published, Tail(20))
	later := []string{
		"the root's release builds its devvm from the commit the index names, with the published keys",
		"the release's devvm downloads the published base into a fresh data folder",
		"with the downloaded base and its kernel deleted and downloads off, it builds both here at the same snapshot",
		"a VM on the base built here builds the full set of its kernel's modules",
		"every file inside the published base's files is the one this machine built",
	}
	if p.none != "" {
		for _, t := range later {
			s.Skip(t, p.none)
		}
		_ = os.WriteFile(filepath.Join(s.sb.work, reproNoneName), []byte(p.none+"\n"), 0o600)
		return
	}
	fails := s.r.fail
	s.Check(later[0], p.release, Tail(20))
	s.Check(later[1], p.download, Tail(20))
	s.Check(later[2], p.build, Builds(), Tail(20))
	s.Check(later[3], p.fullSet, Builds(), Tail(20))
	s.Check(later[4], func() error { return p.comparable(fails) }, Tail(20))
}

// comparable compares the files built here with the published ones, but
// only when no check failed since the run had failed fails, and base was
// built here: a check that fails lets the next ones run, so otherwise it
// could compare the downloaded files with the index, or a build that
// isn't whole, and leave a pass.
func (p *repro) comparable(fails int) error {
	if p.s.r.fail != fails || !p.builtHere {
		return errors.New("a check before this one failed, so nothing is compared")
	}
	return p.compare()
}

// The section's results, in the sandbox's state folder, which the weekly
// job reads, each there only when the section ended so: the report of a
// difference, which the job files as an issue; reproduced, written only
// once every file compared equal, holding the index's release and the
// root's key; and reproduce-none, when there was nothing to check. A run
// that leaves none of them didn't finish, whatever its summary says.
const (
	reproReportName = "reproduce.md"
	reproPassedName = "reproduced"
	reproNoneName   = "reproduce-none"
)

// repro is the section's state: its folder and report, the published
// base it checks, and what the checks made.
type repro struct {
	s      *S
	dir    string // the section's folder: the release's checkout, its devvm, the data folders
	report string
	none   string // why nothing is checked: no base keys
	run    reproRun
	src    string   // the release's checkout, a worktree of this one
	devvm  string   // the release's devvm, a test build
	env    []string // the release's devvm's environment
	lima   string   // its Lima home
	differ bool     // a difference was found: the folder stays for the next run to delete
	// builtHere is set once build has built base on this machine, its
	// record a build's at the published snapshot: compare needs it.
	builtHere bool
}

// reproRun is the published base a run checks: the machine's system and
// architecture, the index's release and snapshot, the root of the newest
// release on that architecture and its kernel bundle, and where the files
// built here are kept when they differ.
type reproRun struct {
	Arch, OS, Tag, Snapshot string
	Root                    baseindex.Root
	Kernel                  baseindex.Kernel
	Dir                     string
}

// reproSource is where the published base is read from: devvmhq/base,
// checked with the checkout's base keys; or a rehearsal's own server,
// DEVVM_E2E_BASE_URL, with DEVVM_E2E_BASE_KEYS' keys (ROLE=KEY words, as
// DEVVM_BASE_KEYS takes them) and DEVVM_E2E_BASE_CA, a PEM file of the
// CA its certificate is signed by.
func reproSource() (url string, keys map[minisign.Role]string, ca string) {
	url = cmp.Or(os.Getenv("DEVVM_E2E_BASE_URL"), build.PublishedURL)
	keys = minisign.KeysIn(minisign.Base, packaging.Trusted)
	if words := os.Getenv("DEVVM_E2E_BASE_KEYS"); words != "" {
		keys = map[minisign.Role]string{}
		for w := range strings.FieldsSeq(words) {
			r, k, _ := strings.Cut(w, "=")
			keys[minisign.Role(r)] = k
		}
	}
	return url, keys, os.Getenv("DEVVM_E2E_BASE_CA")
}

// quietReporter is the Reporter the published base's read takes, which
// shows only a status line: the check's own output says what it read.
// build.PublishedBases.Latest calls nothing else of it; any other call
// would reach the nil Reporter it embeds and panic, which ends the
// section with no result, so the weekly job files it as unfinished.
type quietReporter struct{ msg.Reporter }

func (quietReporter) Status(msg.M) func() { return func() {} }

// published reads the newest published base, checked two of three with
// the base keys, as devvm-basebuild's plan reads it, and picks the newest
// release's root on this machine's architecture.
func (p *repro) published() error {
	url, keys, ca := reproSource()
	if len(keys) == 0 {
		p.none = "this checkout has no base keys, so no published base can be checked"
		p.s.Note(p.none)
		return nil
	}
	read := filepath.Join(p.dir, "read")
	dirs := paths.Dirs{Data: filepath.Join(read, "data", "devvm"), Config: filepath.Join(read, "config", "devvm")}
	if err := trustCA(filepath.Join(read, "config"), ca); err != nil {
		return err
	}
	env := &build.Env{Dirs: dirs, Assets: assets.FS, Reporter: quietReporter{}, BaseURL: url, BaseKeys: keys}
	f, err := build.PublishedBases{Env: env}.Latest(p.s.r.window().ctx)
	// With base keys there's a base to check: none published is a failure,
	// so a release that's gone doesn't quiet the check.
	if errors.Is(err, build.ErrUnpublished) {
		return fmt.Errorf("this checkout has base keys, but no base is published at %s: %w", url, err)
	}
	if err != nil {
		return err
	}
	root, k, err := newestRoot(f.Index, runtime.GOARCH)
	if err != nil {
		return fmt.Errorf("%s: %w", f.Tag, err)
	}
	p.run = reproRun{Arch: runtime.GOARCH, OS: runtime.GOOS, Tag: f.Tag, Snapshot: f.Index.Snapshot, Root: root, Kernel: k, Dir: p.dir}
	p.s.Note(fmt.Sprintf("%s at %s: snapshot %s, root %s of devvm %s (%s), kernel %s", f.Tag, url, f.Index.Snapshot, root.Key, root.Tag, root.Commit[:12], k.Key))
	return nil
}

// trustCA puts the PEM file ca, when there's one, in the CAs of devvm's
// settings folder in config, an XDG_CONFIG_HOME, as base.pem.
func trustCA(config, ca string) error {
	if ca == "" {
		return nil
	}
	pem, err := os.ReadFile(ca)
	if err != nil {
		return err
	}
	cas := filepath.Join(config, "devvm", "ca")
	if err := os.MkdirAll(cas, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(cas, "base.pem"), pem, 0o600)
}

// newestRoot is the root in i of the newest devvm release on arch, a
// prerelease among them, whose tag is a release's and whose commit is
// one, and the kernel bundle it boots, which i must list on arch.
func newestRoot(i baseindex.Index, arch string) (baseindex.Root, baseindex.Kernel, error) {
	var roots []baseindex.Root
	for _, r := range i.Roots {
		v, ok := strings.CutPrefix(r.Tag, "v")
		if r.Arch == arch && ok && upgrade.Valid(v) && isCommit(r.Commit) {
			roots = append(roots, r)
		}
	}
	if len(roots) == 0 {
		return baseindex.Root{}, baseindex.Kernel{}, fmt.Errorf("no root for %s of a devvm release", arch)
	}
	r := slices.MaxFunc(roots, func(a, b baseindex.Root) int { return upgrade.Compare(a.Tag[1:], b.Tag[1:]) })
	at := slices.IndexFunc(i.Kernels, func(k baseindex.Kernel) bool { return k.Key == r.Kernel && k.Arch == arch })
	if at < 0 {
		return baseindex.Root{}, baseindex.Kernel{}, fmt.Errorf("no kernel %s for %s's root %s", r.Kernel, r.Tag, r.Key)
	}
	return r, i.Kernels[at], nil
}

// isCommit reports whether c is a commit's full SHA-1.
func isCommit(c string) bool {
	return len(c) == 40 && strings.Trim(c, "0123456789abcdef") == ""
}

// release checks out the root's commit, which the release's tag here
// must name, builds its devvm, a test build, and its devvm-basebuild, and
// checks that its recipe gives the root's and the bundle's keys: a recipe
// that doesn't is a difference.
func (p *repro) release() error {
	r, k := p.run.Root, p.run.Kernel
	if r.Key == "" {
		return errNo
	}
	root := p.s.sb.root
	res, err := p.s.Run(Cmd{Args: []string{"git", "-C", root, "rev-parse", "-q", "--verify", "refs/tags/" + r.Tag + "^{commit}"}})
	if err != nil {
		return fmt.Errorf("no tag %s in %s (git fetch --tags first): %w", r.Tag, root, err)
	}
	if got := strings.TrimSpace(res.Stdout); got != r.Commit {
		return fmt.Errorf("the tag %s is the commit %s here, not %s, which the index names", r.Tag, got, r.Commit)
	}
	p.src = filepath.Join(p.dir, "src")
	if _, err := p.s.Run(Cmd{Args: []string{"git", "-C", root, "worktree", "add", "--detach", p.src, r.Commit}}); err != nil {
		return err
	}
	p.devvm = filepath.Join(p.dir, "devvm")
	basebuild := filepath.Join(p.dir, "devvm-basebuild")
	for _, b := range [][]string{
		{"go", "build", "-trimpath", "-ldflags", "-X github.com/devvmhq/devvm/internal/testbuild.testBuild=yes", "-o", p.devvm, "./cmd/devvm"},
		{"go", "build", "-trimpath", "-o", basebuild, "./cmd/devvm-basebuild"},
	} {
		if _, err := p.s.Run(Cmd{Args: b, Dir: p.src, Env: []string{"CGO_ENABLED=0"}}); err != nil {
			return err
		}
	}
	for _, c := range []struct {
		what, want string
		args       []string
	}{
		{"root", r.Key, nil},
		{"kernel bundle", k.Key, []string{"--kernel", k.PackageVersion, "--busybox", k.Busybox}},
	} {
		args := append([]string{basebuild, "key", "--snapshot", p.run.Snapshot, "--arch", p.run.Arch}, c.args...)
		res, err := p.s.Run(Cmd{Args: args, Dir: p.src})
		if err != nil {
			return err
		}
		if got := strings.TrimSpace(res.Stdout); got != c.want {
			why := fmt.Sprintf("The recipe of devvm %s gives the %s key %s at the snapshot %s, not %s, which the index names.", r.Tag, c.what, got, p.run.Snapshot, c.want)
			return p.differs(nil, why)
		}
	}
	return nil
}

// home makes the release's devvm's data, settings and Lima home: every
// feature of the release, in order, as a published root has, every
// kernel module, and the server the published base is read from
// (reproSource), with the rehearsal's keys when there's one.
func (p *repro) home() error {
	features, err := fs.Glob(os.DirFS(filepath.Join(p.src, "assets")), "features/*.sh")
	if err != nil || len(features) == 0 {
		return fmt.Errorf("no features in %s: %w", p.src, err)
	}
	var names []string
	for _, f := range features {
		names = append(names, fmt.Sprintf("%q", strings.TrimSuffix(filepath.Base(f), ".sh")))
	}
	slices.Sort(names)
	config := filepath.Join(p.dir, "config")
	if err := trustCA(config, os.Getenv("DEVVM_E2E_BASE_CA")); err != nil {
		return err
	}
	toml := "features = [" + strings.Join(names, ", ") + "]\nkernel-modules = \"full\"\n"
	if err := os.MkdirAll(filepath.Join(config, "devvm"), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(config, "devvm", "config.toml"), []byte(toml), 0o600); err != nil {
		return err
	}
	// Short, as Lima's sockets need.
	p.lima = fmt.Sprintf("/tmp/devvm-e2e-rp%d", p.s.sb.o.slot)
	if err := os.RemoveAll(p.lima); err != nil {
		return err
	}
	if err := os.Mkdir(p.lima, 0o700); err != nil {
		// In /tmp, which any user can write: a folder another made first
		// would hold the VMs this run starts.
		return fmt.Errorf("making %s, which must be this run's own: %w", p.lima, err)
	}
	p.env = []string{
		"XDG_DATA_HOME=" + filepath.Join(p.dir, "data"), "XDG_CONFIG_HOME=" + config,
		"DEVVM_LIMA_HOME=" + p.lima, "LIMA_HOME=" + p.lima, "DEVVM_MESSAGES=names",
		"DEVVM_SECRET_SERVICE=" + p.s.sb.service + "-rp",
	}
	// The release's devvm is a test build, which looks for a published
	// base only at the DEVVM_BASE_URL it's given, and checks one with its
	// own base keys unless it's given others.
	url, _, _ := reproSource()
	p.env = append(p.env, "DEVVM_BASE_URL="+url, "DEVVM_BASE_KEYS="+os.Getenv("DEVVM_E2E_BASE_KEYS"))
	return nil
}

// images is the release's devvm's images folder.
func (p *repro) images() string { return p.dirs().Images() }

// dirs is the release's devvm's data folder, as devvm names its folders.
func (p *repro) dirs() paths.Dirs { return paths.Dirs{Data: filepath.Join(p.dir, "data", "devvm")} }

// base is the record of the base its devvm has, and its image's key.
func (p *repro) base() (state.Image, string, error) {
	recs, _ := filepath.Glob(filepath.Join(p.images(), "*", "record.json"))
	for _, f := range recs {
		key := filepath.Base(filepath.Dir(f))
		rec, err := state.ReadImage(p.dirs(), key)
		if err != nil {
			return state.Image{}, "", err
		}
		if rec.Name == "base" {
			return rec, key, nil
		}
	}
	return state.Image{}, "", errors.New("no base in " + p.images())
}

// checkBase checks that the base the release's devvm has is the published
// root, booting the published kernel bundle.
func (p *repro) checkBase() (state.Image, string, error) {
	if p.devvm == "" {
		return state.Image{}, "", errNo
	}
	rec, key, err := p.base()
	switch {
	case err != nil:
		return rec, key, err
	case rec.Root != p.run.Root.Key || rec.Kernel != p.run.Kernel.Key:
		return rec, key, fmt.Errorf("its base is the root %s with the kernel %s, not %s with %s", rec.Root, rec.Kernel, p.run.Root.Key, p.run.Kernel.Key)
	}
	return rec, key, nil
}

// download runs the release's devvm's first build of base, which
// downloads the published base.
func (p *repro) download() error {
	if p.devvm == "" {
		return errNo
	}
	if err := p.home(); err != nil {
		return err
	}
	res, err := p.s.Run(Cmd{Args: []string{p.devvm, "build", "base"}, Env: p.env})
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
	}
	if !HasLine(res.Out, "==> base_downloaded tag="+p.run.Tag) {
		return fmt.Errorf("it didn't download %s:\n%s", p.run.Tag, lastLines(res.Out, 10))
	}
	rec, key, err := p.checkBase()
	if err == nil && (rec.Source == nil || rec.Source.Download == nil) {
		err = errors.New("its record isn't a download's")
	}
	if err != nil {
		return err
	}
	return p.downloaded(key)
}

// downloaded checks the files the release's devvm downloaded, the image
// key's, against the index this checkout read, the one compare compares
// with: the release's devvm checked them against its own read of the
// index, which a server could answer with another. The full set of
// modules, which devvm downloads when a VM first asks for it, may be
// missing. A difference is the published files' own, which the report
// names.
func (p *repro) downloaded(key string) error {
	diffs, _, err := differences(p.run.Root, p.run.Kernel, p.files(key))
	if err != nil {
		return err
	}
	var lines []string
	for _, d := range diffs {
		if d.Got.SHA256 == "" && d.Want.Name == paths.KernelFullFile {
			continue
		}
		lines = append(lines, d.File+"'s "+d.Want.Name)
	}
	if len(lines) == 0 {
		return nil
	}
	return p.differs(nil, "The files devvm "+p.run.Root.Tag+" downloaded aren't the ones the index this check read lists: "+
		strings.Join(lines, ", ")+". The published base itself is in question, not only its build.")
}

// files is where the files inside the published files are on this
// machine, by name, for the base with the image key key: its root and
// template, and its kernel bundle's files.
func (p *repro) files(key string) map[string]string {
	d := p.dirs()
	files := map[string]string{"root.erofs": d.SlimRoot(key), "template.raw": d.SlimTemplate(key)}
	for _, name := range []string{
		paths.KernelImageFile, paths.KernelInitrdFile, paths.KernelModulesFile, paths.KernelConfigFile,
		paths.KernelMapFile, paths.KernelRecordFile, paths.KernelFullFile,
	} {
		files[name] = d.KernelFile(p.run.Kernel.Key, name)
	}
	return files
}

// build deletes the downloaded base and its kernel bundle, turns
// downloads off, and builds base on this machine, at the snapshot the
// download pinned: the cloud image its build VM boots is the run's own,
// linked in, as a download pins none.
func (p *repro) build() error {
	if _, _, err := p.checkBase(); err != nil {
		return err
	}
	if res, err := p.s.Run(Cmd{Args: []string{p.devvm, "images", "rm", "--force", "base"}, Env: p.env}); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 10))
	}
	bundle := p.dirs().Kernel(p.run.Kernel.Key)
	if err := os.Chmod(bundle, 0o700); err != nil { //nolint:gosec // G302: a folder, writable for its removal
		return err
	}
	if err := os.RemoveAll(bundle); err != nil {
		return err
	}
	config := filepath.Join(p.dir, "config", "devvm", "config.toml")
	f, err := os.OpenFile(config, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString("base-download = false\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	from := filepath.Join(slotWork(0), "data", "devvm", "images")
	if !Exists(filepath.Join(from, "ubuntu.json")) {
		from = p.s.Paths.Images
	}
	if err := linkCloudImage(from, p.images()); err != nil {
		p.s.Note("no cloud image to link, so the build downloads one: " + err.Error())
	}
	res, err := p.s.Run(Cmd{Args: []string{p.devvm, "build", "base"}, Env: p.env})
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
	}
	runlog := readText(CaptureLine(res.Out, `^ *log_details file=(.*)$`))
	switch {
	case !Matches(res.Out, `^==> building_image image=base key=`):
		return fmt.Errorf("base wasn't built here:\n%s", lastLines(res.Out, 10))
	case strings.Contains(res.Out, "snapshot_pinned"):
		return errors.New("it pinned another snapshot")
	case !Matches(runlog, `^\+ limactl shell .* sudo bash -s -- sources \S+/`+regexp.QuoteMeta(p.run.Snapshot)+`$`):
		return errors.New("the build wasn't at the published base's snapshot " + p.run.Snapshot)
	}
	rec, _, err := p.checkBase()
	if err == nil && (rec.Source == nil || rec.Source.Build == nil) {
		err = errors.New("its record isn't a build's")
	}
	p.builtHere = err == nil
	return err
}

// fullSet makes a VM on the base built here, which builds its kernel's
// full set of modules, as config.toml asks for every module; then it
// deletes the VM.
func (p *repro) fullSet() error {
	if _, _, err := p.checkBase(); err != nil {
		return err
	}
	project := filepath.Join(p.dir, "app")
	if err := os.MkdirAll(project, 0o700); err != nil {
		return err
	}
	defer func() {
		_, _ = p.s.Run(Cmd{Args: []string{p.devvm, "rm", "--force", "--no-export"}, Dir: project, Env: p.env})
	}()
	res, err := p.s.Run(Cmd{Args: []string{p.devvm, "--network", "open", "--agents", "none"}, Dir: project, Stdin: "exit\n", Env: p.env})
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
	}
	if full := p.dirs().KernelFile(p.run.Kernel.Key, paths.KernelFullFile); !Exists(full) {
		return errors.New("no full set of modules: " + full)
	}
	return nil
}

// compare compares every file inside the published files with the one
// built here.
func (p *repro) compare() error {
	_, key, err := p.checkBase()
	if err != nil {
		return err
	}
	built := p.files(key)
	diffs, names, err := differences(p.run.Root, p.run.Kernel, built)
	if err != nil {
		return err
	}
	if len(diffs) > 0 {
		return p.differs(diffs, "")
	}
	// Every file this machine built must have been compared, each once:
	// an index that lists fewer, such as no full set, or one file twice in
	// another's place, proves less than a pass says.
	if !slices.Equal(names, slices.Sorted(maps.Keys(built))) {
		return fmt.Errorf("the index lists %s inside the root's and kernel's files, not the %d built here", strings.Join(names, ", "), len(built))
	}
	p.s.Note(fmt.Sprintf("the %d files inside %s's root %s and kernel %s are the ones built here", len(names), p.run.Tag, p.run.Root.Key, p.run.Kernel.Key))
	return os.WriteFile(filepath.Join(p.s.sb.work, reproPassedName), []byte(p.run.Tag+" "+p.run.Root.Key+"\n"), 0o600)
}

// differs writes the report of diffs, or of why, for the weekly job, and
// keeps the section's folder; it's the check's error.
func (p *repro) differs(diffs []reproDiff, why string) error {
	p.differ = true
	if err := os.WriteFile(p.report, []byte(reproReport(p.run, diffs, why)), 0o600); err != nil {
		return err
	}
	if why != "" {
		return errors.New(why)
	}
	var lines []string
	for _, d := range diffs {
		lines = append(lines, d.File+"'s "+d.Want.Name)
	}
	return fmt.Errorf("files built here differ from the published ones: %s, as %s says", strings.Join(lines, ", "), p.report)
}

// A reproDiff is a file inside a published file that isn't the one built
// here: Want as the index has it, and Got as built, with no SHA-256 when
// it wasn't built.
type reproDiff struct {
	File      string // the published file
	Want, Got baseindex.Inner
}

// differences compares every file inside root's and k's published files,
// leaving out the record's, with the file built (by its name, its path
// here), and returns those that differ, and the names it compared,
// sorted, a name listed twice there twice. One built has no path, or no
// file there, differs.
func differences(root baseindex.Root, k baseindex.Kernel, built map[string]string) ([]reproDiff, []string, error) {
	var diffs []reproDiff
	var names []string
	for _, f := range slices.Concat(root.Files, k.Files) {
		if f.Role == baseindex.RoleRecord {
			continue
		}
		for _, want := range f.Contents {
			names = append(names, want.Name)
			got := baseindex.Inner{Name: want.Name}
			if at, ok := built[want.Name]; ok {
				file, err := os.Open(at)
				switch {
				case errors.Is(err, fs.ErrNotExist):
				case err != nil:
					return nil, nil, err
				default:
					got.SHA256, got.Size, err = image.SHA256Of(file)
					_ = file.Close()
					if err != nil {
						return nil, nil, err
					}
				}
			}
			if got.SHA256 != want.SHA256 || got.Size != want.Size {
				diffs = append(diffs, reproDiff{File: f.Name, Want: want, Got: got})
			}
		}
	}
	slices.Sort(names)
	return diffs, names, nil
}

// reproReport is the report of a run's differences, or of why, in
// Markdown: the weekly job's issue. Everything in it is the signed
// index's, checked for its form, or this program's own.
func reproReport(r reproRun, diffs []reproDiff, why string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "devvm's weekly check of the published base found that devvm's own build on a %s %s machine doesn't give the published files.\n\n", r.OS, r.Arch)
	fmt.Fprintf(&b, "- Published base: `%s`, at the snapshot `%s`\n", r.Tag, r.Snapshot)
	fmt.Fprintf(&b, "- Root: `%s` on %s, from devvm %s at `%s`\n", r.Root.Key, r.Arch, r.Root.Tag, r.Root.Commit)
	fmt.Fprintf(&b, "- Kernel bundle: `%s`\n\n", r.Root.Kernel)
	if why != "" {
		b.WriteString(why + "\n\n")
	}
	if len(diffs) > 0 {
		b.WriteString("| Published file | File inside | Published | Built here |\n| --- | --- | --- | --- |\n")
		for _, d := range diffs {
			got := "not built"
			if d.Got.SHA256 != "" {
				got = fmt.Sprintf("`%s` (%d bytes)", d.Got.SHA256, d.Got.Size)
			}
			fmt.Fprintf(&b, "| %s | %s | `%s` (%d bytes) | %s |\n", d.File, d.Want.Name, d.Want.SHA256, d.Want.Size, got)
		}
		b.WriteString("\n")
	}
	if r.Dir != "" && len(diffs) > 0 {
		fmt.Fprintf(&b, "What it built is kept in `%s` on that machine until the check's next run or a restart. ", r.Dir)
	}
	b.WriteString("[When the published base doesn't reproduce](https://next.devvm.dev/docs/contributing/maintaining/#when-the-published-base-doesnt-reproduce) says what to do.\n")
	return b.String()
}

// cleanup deletes the release's devvm's VMs, its Lima home and its
// checkout, and the section's folder unless it found a difference.
func (p *repro) cleanup(ctx context.Context) {
	if p.lima != "" {
		env := append(os.Environ(), "LIMA_HOME="+p.lima)
		list := exec.CommandContext(ctx, "limactl", "list", "-q")
		list.Env = env
		if out, err := list.Output(); err == nil {
			for n := range strings.FieldsSeq(string(out)) {
				del := exec.CommandContext(ctx, "limactl", "delete", "-f", n)
				del.Env = env
				_ = del.Run()
			}
		}
		_ = os.RemoveAll(p.lima)
	}
	if p.src != "" {
		_ = stubtest.Git(ctx, "-C", p.s.sb.root, "worktree", "remove", "--force", p.src).Run()
		_ = stubtest.Git(ctx, "-C", p.s.sb.root, "worktree", "prune").Run()
	}
	if !p.differ {
		makeWritable(p.dir)
		_ = os.RemoveAll(p.dir)
	}
}

// makeWritable makes every folder under dir writable by its owner, so
// the read-only folders devvm keeps images in can be deleted.
func makeWritable(dir string) {
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(path, 0o700) //nolint:gosec // G302: a folder, writable for its removal
		}
		return nil
	})
}
