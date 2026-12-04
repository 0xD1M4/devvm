//go:build e2e

package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/shell"
	"github.com/devvmhq/devvm/internal/state"
)

// The reproduce section's own logic and its weekly job's script, which
// need no VM.

// reproIndex is an index with a root on each architecture for v0.2.1
// and v0.3.0-rc.1, and v0.2.0's on arm64, each with its bundle.
func reproIndex() baseindex.Index {
	root := func(key, arch, kernel, tag string) baseindex.Root {
		return baseindex.Root{Key: key, Arch: arch, Kernel: kernel, Tag: tag, Commit: strings.Repeat(key[:1], 40)}
	}
	return baseindex.Index{
		Snapshot: "20261201T000000Z",
		Roots: []baseindex.Root{
			root("aaaaaaaaaaaa", "arm64", "111111111111", "v0.2.1"),
			root("bbbbbbbbbbbb", "arm64", "222222222222", "v0.3.0-rc.1"),
			root("cccccccccccc", "arm64", "111111111111", "v0.2.0"),
			root("dddddddddddd", "amd64", "333333333333", "v0.2.1"),
		},
		Kernels: []baseindex.Kernel{
			{Key: "111111111111", Arch: "arm64"},
			{Key: "222222222222", Arch: "arm64"},
			{Key: "333333333333", Arch: "amd64"},
		},
	}
}

// The newest release's root on this machine's architecture is the one
// built, a prerelease among them, with its own bundle; none fails.
func TestHarnessReproNewestRoot(t *testing.T) {
	i := reproIndex()
	for _, c := range []struct {
		arch, root, kernel string
		edit               func(*baseindex.Index)
		wantErr            string
	}{
		{arch: "arm64", root: "bbbbbbbbbbbb", kernel: "222222222222"},
		{arch: "amd64", root: "dddddddddddd", kernel: "333333333333"},
		{arch: "riscv64", wantErr: "no root for riscv64"},
		// A tag that isn't a release's is passed over.
		{arch: "arm64", root: "aaaaaaaaaaaa", kernel: "111111111111", edit: func(i *baseindex.Index) { i.Roots[1].Tag = "main" }},
		// A commit that isn't one is passed over too: its source can't be checked out.
		{arch: "arm64", root: "aaaaaaaaaaaa", kernel: "111111111111", edit: func(i *baseindex.Index) { i.Roots[1].Commit = "HEAD" }},
		// The newest root's bundle must be listed, on its architecture.
		{arch: "arm64", wantErr: "no kernel 222222222222", edit: func(i *baseindex.Index) { i.Kernels[1].Arch = "amd64" }},
	} {
		in := i
		in.Roots, in.Kernels = slices.Clone(i.Roots), slices.Clone(i.Kernels)
		if c.edit != nil {
			c.edit(&in)
		}
		r, k, err := newestRoot(in, c.arch)
		switch {
		case c.wantErr != "":
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%s: got %v, want an error with %q", c.arch, err, c.wantErr)
			}
		case err != nil || r.Key != c.root || k.Key != c.kernel:
			t.Errorf("%s: got %s %s %v, want %s %s", c.arch, r.Key, k.Key, err, c.root, c.kernel)
		}
	}
}

// Every file inside the root's and its bundle's published files is
// compared with what this machine built, the record's but none, which no
// build here writes: a file of other bytes or another size, and one this
// machine didn't build, are differences, in the index's order.
func TestHarnessReproDifferences(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) baseindex.Inner {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(text))
		return baseindex.Inner{Name: name, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(text))}
	}
	rootIn, tmplIn := write("root.erofs", "root"), write("template.raw", "template")
	kernIn, initIn := write(paths.KernelImageFile, "kernel"), write(paths.KernelInitrdFile, "initrd")
	fullIn := write(paths.KernelFullFile, "full")
	root := baseindex.Root{Files: []baseindex.File{
		{Role: baseindex.RoleBase, Name: "base-x.tar.gz", Contents: []baseindex.Inner{rootIn, tmplIn}},
		{Role: baseindex.RoleRecord, Name: "record-x.tar.gz", Contents: []baseindex.Inner{{Name: "packages.json", SHA256: strings.Repeat("0", 64), Size: 1}}},
	}}
	other := initIn
	other.SHA256 = strings.Repeat("e", 64)
	missing := baseindex.Inner{Name: paths.KernelMapFile, SHA256: strings.Repeat("f", 64), Size: 3}
	k := baseindex.Kernel{Files: []baseindex.File{
		{Role: baseindex.RoleKernel, Name: "kernel-x.tar.gz", Contents: []baseindex.Inner{kernIn, other, missing}},
		{Role: baseindex.RoleModulesFull, Name: "modules-full-x.erofs.gz", Contents: []baseindex.Inner{fullIn}},
	}}
	built := map[string]string{}
	for _, n := range []string{"root.erofs", "template.raw", paths.KernelImageFile, paths.KernelInitrdFile, paths.KernelFullFile} {
		built[n] = filepath.Join(dir, n)
	}
	diffs, names, err := differences(root, k, built)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{paths.KernelImageFile, paths.KernelInitrdFile, paths.KernelMapFile, paths.KernelFullFile, "root.erofs", "template.raw"}
	if slices.Sort(want); !slices.Equal(names, want) {
		t.Errorf("compared %v, not %v", names, want)
	}
	if len(diffs) != 2 || diffs[0].Want != other || diffs[0].Got.SHA256 != initIn.SHA256 || diffs[0].File != "kernel-x.tar.gz" ||
		diffs[1].Want != missing || diffs[1].Got.SHA256 != "" {
		t.Errorf("differences: %+v", diffs)
	}
	// The same bytes everywhere: none.
	k.Files[0].Contents = []baseindex.Inner{kernIn, initIn}
	if diffs, _, err := differences(root, k, built); err != nil || len(diffs) != 0 {
		t.Errorf("the same files: %+v %v", diffs, err)
	}
}

// reproFixture is the section's state in a harness's sandbox, as the
// checks before compare leave it: the index's root and kernel bundle,
// and a base with the image key reproKey whose record and files are
// theirs, as the release's devvm keeps them; the index lists each file
// inside by the bytes it has.
func reproFixture(t *testing.T) *repro {
	t.Helper()
	s := harnessS(t)
	p := &repro{s: s, dir: filepath.Join(s.sb.work, "reproduce"), report: filepath.Join(s.sb.work, reproReportName), devvm: "devvm"}
	p.run = reproRun{
		Arch: "arm64", OS: "darwin", Tag: "base-20261201120000", Snapshot: "20261201T000000Z",
		Root:   baseindex.Root{Key: "aaaaaaaaaaaa", Tag: "v0.2.1", Commit: strings.Repeat("a", 40), Kernel: "111111111111"},
		Kernel: baseindex.Kernel{Key: "111111111111", Arch: "arm64"},
	}
	inner := map[string]baseindex.Inner{}
	for name, at := range p.files(reproKey) {
		if err := os.MkdirAll(filepath.Dir(at), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, at, "the bytes of "+name)
		sum := sha256.Sum256([]byte("the bytes of " + name))
		inner[name] = baseindex.Inner{Name: name, SHA256: hex.EncodeToString(sum[:]), Size: int64(len("the bytes of " + name))}
	}
	p.run.Root.Files = []baseindex.File{
		{Role: baseindex.RoleBase, Name: "base-x.tar.gz", Contents: []baseindex.Inner{inner["root.erofs"], inner["template.raw"]}},
		{Role: baseindex.RoleRecord, Name: "record-x.tar.gz", Contents: []baseindex.Inner{{Name: "packages.json", SHA256: strings.Repeat("0", 64), Size: 1}}},
	}
	var kern []baseindex.Inner
	for _, n := range []string{paths.KernelImageFile, paths.KernelInitrdFile, paths.KernelModulesFile, paths.KernelConfigFile, paths.KernelMapFile, paths.KernelRecordFile} {
		kern = append(kern, inner[n])
	}
	p.run.Kernel.Files = []baseindex.File{
		{Role: baseindex.RoleKernel, Name: "kernel-x.tar.gz", Contents: kern},
		{Role: baseindex.RoleModulesFull, Name: "modules-full-x.erofs.gz", Contents: []baseindex.Inner{inner[paths.KernelFullFile]}},
	}
	rec := state.Image{
		Name: "base", Layout: state.SlimLayout, Root: p.run.Root.Key, Kernel: p.run.Kernel.Key,
		Source: &state.ImageSource{Download: &state.DownloadSource{Serial: 20261201120000, Tag: p.run.Tag}},
	}
	if err := state.WriteImage(p.dirs(), reproKey, rec); err != nil {
		t.Fatal(err)
	}
	return p
}

// reproKey is reproFixture's base's image key.
const reproKey = "0123456789ab"

// The comparison runs only when every check before it passed and base
// was built here, and leaves a pass only when every file built here was
// compared, once, and is the published one.
func TestHarnessReproComparable(t *testing.T) {
	for _, c := range []struct {
		name      string
		edit      func(*repro)
		wantErr   string
		passed    bool // reproduced is left
		reportHas string
	}{
		{name: "every check passed", passed: true},
		{name: "a check before it failed", edit: func(p *repro) { p.s.r.fail++ }, wantErr: "a check before this one failed"},
		{name: "base wasn't built here", edit: func(p *repro) { p.builtHere = false }, wantErr: "a check before this one failed"},
		{
			// root.erofs listed again in the full set's place: as many
			// files, but the full set is never compared.
			name: "a name twice", edit: func(p *repro) { p.run.Kernel.Files[1].Contents = p.run.Root.Files[0].Contents[:1] },
			wantErr: "the index lists",
		},
		{
			name: "a file differs", edit: func(p *repro) { writeFile(t, p.dirs().KernelFile(p.run.Kernel.Key, paths.KernelConfigFile), "other") },
			wantErr: "differ", reportHas: "| kernel-x.tar.gz | " + paths.KernelConfigFile + " |",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := reproFixture(t)
			p.builtHere = true
			fails := p.s.r.fail
			if c.edit != nil {
				c.edit(p)
			}
			err := p.comparable(fails)
			if c.wantErr == "" && err != nil || c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Errorf("got %v, want %q", err, c.wantErr)
			}
			passed := readText(filepath.Join(p.s.sb.work, reproPassedName))
			if (passed != "") != c.passed || c.passed && passed != p.run.Tag+" "+p.run.Root.Key+"\n" {
				t.Errorf("reproduced: %q", passed)
			}
			if report := readText(p.report); !strings.Contains(report, c.reportHas) || c.reportHas == "" && report != "" {
				t.Errorf("the report has no %q:\n%s", c.reportHas, report)
			}
		})
	}
}

// What the release's devvm downloaded must be what this checkout's read
// of the index lists, but the full set, which comes later; a file that
// isn't is the published files' own difference.
func TestHarnessReproDownloaded(t *testing.T) {
	for _, c := range []struct {
		name      string
		edit      func(*repro)
		reportHas string // and the error; "" for none
	}{
		{name: "the files it lists"},
		{name: "no full set yet", edit: func(p *repro) { _ = os.Remove(p.dirs().KernelFile(p.run.Kernel.Key, paths.KernelFullFile)) }},
		{name: "another root", edit: func(p *repro) { writeFile(t, p.dirs().SlimRoot(reproKey), "other") }, reportHas: "base-x.tar.gz's root.erofs"},
		{
			name: "no initrd", edit: func(p *repro) { _ = os.Remove(p.dirs().KernelFile(p.run.Kernel.Key, paths.KernelInitrdFile)) },
			reportHas: "kernel-x.tar.gz's " + paths.KernelInitrdFile,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := reproFixture(t)
			if c.edit != nil {
				c.edit(p)
			}
			// The release's devvm: a stand-in whose download is the base
			// the fixture made, in a checkout with one feature.
			bin := t.TempDir()
			p.devvm = filepath.Join(bin, "devvm")
			writeFile(t, p.devvm, "#!/bin/sh\necho '==> base_downloaded tag="+p.run.Tag+"'\n")
			if err := os.Chmod(p.devvm, 0o700); err != nil { //nolint:gosec // G302: the stand-in runs
				t.Fatal(err)
			}
			p.src = t.TempDir()
			if err := os.MkdirAll(filepath.Join(p.src, "assets", "features"), 0o700); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(p.src, "assets", "features", "a.sh"), "")
			// home's Lima home is in /tmp, by the slot: one no run uses.
			p.s.sb.o.slot = 900000 + os.Getpid()%100000
			t.Cleanup(func() { _ = os.RemoveAll(p.lima) })
			err := p.download()
			if c.reportHas == "" && err != nil || c.reportHas != "" && (err == nil || !strings.Contains(err.Error(), c.reportHas)) {
				t.Errorf("got %v, want %q", err, c.reportHas)
			}
			if report := readText(p.report); !strings.Contains(report, c.reportHas) || c.reportHas == "" && report != "" {
				t.Errorf("the report has no %q:\n%s", c.reportHas, report)
			}
		})
	}
}

// The report of a difference, the job's issue, names the release, its
// commit, the snapshot, the index and each file, and what to do.
func TestHarnessReproReport(t *testing.T) {
	run := reproRun{
		Arch: "arm64", OS: "darwin", Tag: "base-20261201120000", Snapshot: "20261201T000000Z",
		Root: baseindex.Root{Key: "aaaaaaaaaaaa", Tag: "v0.2.1", Commit: strings.Repeat("a", 40), Kernel: "111111111111"},
	}
	diffs := []reproDiff{
		{File: "base-aaaaaaaaaaaa-arm64.tar.gz", Want: baseindex.Inner{Name: "root.erofs", SHA256: strings.Repeat("1", 64), Size: 10}, Got: baseindex.Inner{Name: "root.erofs", SHA256: strings.Repeat("2", 64), Size: 11}},
		{File: "kernel-111111111111-arm64.tar.gz", Want: baseindex.Inner{Name: "modules.map", SHA256: strings.Repeat("3", 64), Size: 3}},
	}
	got := reproReport(run, diffs, "the recipe of v0.2.1 gives the root key ffffffffffff")
	for _, want := range []string{
		"v0.2.1", strings.Repeat("a", 40), "20261201T000000Z", "base-20261201120000", "arm64", "aaaaaaaaaaaa",
		"| base-aaaaaaaaaaaa-arm64.tar.gz | root.erofs | `" + strings.Repeat("1", 64) + "` (10 bytes) | `" + strings.Repeat("2", 64) + "` (11 bytes) |",
		"| kernel-111111111111-arm64.tar.gz | modules.map | `" + strings.Repeat("3", 64) + "` (3 bytes) | not built |",
		"the recipe of v0.2.1 gives the root key ffffffffffff",
		"https://next.devvm.dev/docs/contributing/maintaining/#when-the-published-base-doesnt-reproduce",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the report has no %q:\n%s", want, got)
		}
	}
}

// The reproduce section runs only when --only names it: never in a
// plain run, nor with --from, --legacy or --newest-base.
func TestHarnessReproChosen(t *testing.T) {
	secs := []section{{name: "images"}, {name: "from"}, {name: "reproduce"}}
	for _, c := range []struct {
		from, newest bool
		only         string
		want         []string
	}{
		{want: []string{"images"}},
		{from: true, want: []string{"images", "from"}},
		{newest: true, want: []string{"images"}},
		{only: "reproduce", want: []string{"reproduce"}},
	} {
		got, _, err := choose(c.only, c.from, c.newest, secs)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("only=%q from=%v newest=%v: got %v %v, want %v", c.only, c.from, c.newest, got, err, c.want)
		}
	}
}

// reproJob is the weekly job's script run in a folder of its own: DIR,
// a stand-in for /tmp with slot 9's sandbox in it, and stand-ins for gh,
// mise and sleep, on a PATH with no gh, so nothing reaches GitHub. gh
// logs its arguments and its environment's tokens in gh.log, keeps the
// last body it was given as body, and answers issue list from open;
// mise's end-to-end run logs its arguments and token in mise.log, and
// copies the folder try<N>, for its Nth run, into the sandbox; sleep
// logs in sleep.log, and ends the other runs by deleting their locks.
// DIR's gh login keeps its token in hosts.yml.
type reproJob struct{ dir, repro, tmp, work, script string }

// reproTokens is how the stand-ins log the GitHub tokens in their
// environment, as bash expands it; reproNoTokens, when there are none.
const (
	reproTokens   = "GH_TOKEN=${GH_TOKEN-unset} GITHUB_TOKEN=${GITHUB_TOKEN-unset} GH_ENTERPRISE_TOKEN=${GH_ENTERPRISE_TOKEN-unset} GITHUB_ENTERPRISE_TOKEN=${GITHUB_ENTERPRISE_TOKEN-unset}" //nolint:gosec // G101: the variables' names, no credential
	reproNoTokens = "GH_TOKEN=unset GITHUB_TOKEN=unset GH_ENTERPRISE_TOKEN=unset GITHUB_ENTERPRISE_TOKEN=unset"                                                                               //nolint:gosec // G101: the variables' names, no credential
)

// reproYours is made-up tokens of yours, and a host of yours, in the
// job's environment.
func reproYours() []string {
	return []string{"GH_TOKEN=yours", "GITHUB_TOKEN=yours", "GH_ENTERPRISE_TOKEN=yours", "GITHUB_ENTERPRISE_TOKEN=yours", "GH_HOST=yours.example"}
}

// notFinished is the issue a run that didn't finish opens.
const notFinished = "issue create --repo devvmhq/devvm --title The published base's weekly check didn't finish on arm64 --body-file"

func newReproJob(t *testing.T) reproJob {
	t.Helper()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	j := reproJob{dir: dir, repro: filepath.Join(dir, "repro"), tmp: filepath.Join(dir, "tmp"), script: filepath.Join(root, "scripts", "reproduce-base.sh")}
	j.work = filepath.Join(j.tmp, "devvm-go-e2e-9")
	bin := filepath.Join(dir, "bin")
	for _, d := range []string{j.work, bin, filepath.Join(j.repro, "gh")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(j.repro, "gh", "hosts.yml"), "github.com:\n    users:\n        job:\n            oauth_token: made-up\n    oauth_token: made-up\n    user: job\n")
	writeFile(t, filepath.Join(dir, "open"), "")
	at := func(f string) string { return shell.Quote(filepath.Join(dir, f)) }
	stands := map[string]string{
		"gh": "printf '%s\\n' \"$*\" >> " + at("gh.log") + "\n" +
			"echo \"env " + reproTokens + " GH_HOST=${GH_HOST-unset}\" >> " + at("gh.log") + "\n" +
			"prev=\nfor a in \"$@\"; do [[ $prev != --body-file ]] || cp \"$a\" " + at("body") + "; prev=$a; done\n" +
			"if [[ $1 == issue && $2 == list ]]; then cat " + at("open") + "; fi\n",
		"mise": "[[ $1 == run ]] || exit 0\n" +
			"n=$(($(cat " + at("tries") + " 2>/dev/null || echo 0) + 1))\necho \"$n\" > " + at("tries") + "\n" +
			"echo \"$* " + reproTokens + "\" >> " + at("mise.log") + "\n" +
			"mkdir -p " + shell.Quote(j.work) + "\n" +
			"[[ ! -d " + at("try") + "$n ]] || cp -R " + at("try") + "$n/. " + shell.Quote(j.work) + "/\n",
		"sleep": "printf '%s\\n' \"$*\" >> " + at("sleep.log") + "\nrm -f " + shell.Quote(j.tmp) + "/devvm-go-e2e*.lock\n",
	}
	for name, body := range stands {
		writeFile(t, filepath.Join(bin, name), "#!/bin/bash\n"+body)
		if err := os.Chmod(filepath.Join(bin, name), 0o700); err != nil { //nolint:gosec // G302: the stand-in runs
			t.Fatal(err)
		}
	}
	return j
}

// run runs the script with args, in an environment of its own and env,
// and returns what it printed and its exit status.
func (j reproJob) run(t *testing.T, env []string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/bin/bash", append([]string{j.script}, args...)...)
	cmd.Env = append([]string{
		"PATH=" + filepath.Join(j.dir, "bin") + ":/usr/bin:/bin", "HOME=" + j.dir, "DEVVM_REPRO_GH=" + filepath.Join(j.dir, "bin", "gh"),
		"DEVVM_REPRO_ARCH=arm64", "DEVVM_REPRO_DIR=" + j.repro, "DEVVM_REPRO_TMP=" + j.tmp,
	}, env...)
	out, err := cmd.CombinedOutput()
	code := ExitStatus(err)
	if code < 0 {
		t.Fatal(err)
	}
	return string(out), code
}

// The weekly job's report step: a difference opens an issue for this
// machine's architecture, or updates the one open; a run that passed
// closes both of its issues; a run that published nothing to check
// touches none; and a run that failed some other way opens the other
// issue. gh runs with the job's own login, never a token in the
// environment, and a login whose token isn't in DIR/gh files nothing.
func TestHarnessReproJob(t *testing.T) {
	for _, c := range []struct {
		name        string
		files       map[string]string // the section's results in the sandbox, by name
		serial      string            // the newest serial a run passed with, kept in DIR
		open        string            // issue list's answer: the open issue's number, as gh's --jq prints it
		hosts       string            // DIR/gh/hosts.yml, when not the one with its token; "-" for none
		env         []string
		want        []string
		wantNot     []string
		code        int
		serialAfter string
	}{
		{
			name: "differs", files: map[string]string{reproReportName: "the files differ\n"},
			want: []string{"issue create --repo devvmhq/devvm --title The published base doesn't reproduce on arm64 --body-file"},
			code: 1,
		},
		{
			name: "differs again", files: map[string]string{reproReportName: "the files differ\n"}, open: "7",
			want: []string{"--author @me", "issue edit 7 --repo devvmhq/devvm --body-file"}, wantNot: []string{"issue create"},
			code: 1,
		},
		{
			name: "passed", files: map[string]string{reproPassedName: "base-20261204023343 f243fc73e72b\n", "summary": "fail\t0\n"},
			serial: "20261201000000", open: "7", serialAfter: "20261204023343",
			want: []string{"--author @me", "issue close 7 --repo devvmhq/devvm --comment"}, wantNot: []string{"issue create"},
		},
		{
			// A serial lower than one a run passed with is an index rolled back.
			name: "rolled back", files: map[string]string{reproPassedName: "base-20261201000000 f243fc73e72b\n"},
			serial: "20261204023343", serialAfter: "20261204023343",
			want: []string{notFinished}, wantNot: []string{"issue close"}, code: 1,
		},
		{
			name: "nothing to check", files: map[string]string{reproNoneName: "no base keys\n"}, open: "7",
			wantNot: []string{"issue create", "issue close", "issue edit"},
		},
		{
			// main losing its base keys after a run passed would end
			// the check quietly for good.
			name: "no keys after a pass", files: map[string]string{reproNoneName: "no base keys\n"},
			serial: "20261204023343", serialAfter: "20261204023343",
			want: []string{notFinished}, code: 1,
		},
		{
			// A difference wins over a pass marker left beside it.
			name: "differs and passed", files: map[string]string{reproReportName: "the files differ\n", reproPassedName: "base-20261204023343 f243fc73e72b\n"},
			want: []string{"--title The published base doesn't reproduce on arm64"}, wantNot: []string{"issue close"}, code: 1,
		},
		{
			name: "a result that names no release", files: map[string]string{reproPassedName: "main f243fc73e72b\n"}, //nolint:gosec // G101: a root's key in a made-up result, no credential
			want: []string{notFinished}, wantNot: []string{"issue close"}, code: 1,
		},
		{
			// A summary with no failure but no result either: a panic, or
			// a run that was stopped, checked nothing.
			name: "no result", files: map[string]string{"summary": "pass\t0\nfail\t0\nskipped\t0\n"},
			want: []string{notFinished}, wantNot: []string{"issue close"}, code: 1,
		},
		{
			name: "nothing at all", want: []string{notFinished}, code: 1,
		},
		{
			// A rehearsal's own server never reaches GitHub's issues.
			name: "rehearsal", files: map[string]string{reproReportName: "the files differ\n"},
			env:     []string{"DEVVM_E2E_BASE_URL=https://127.0.0.1:1"},
			wantNot: []string{"issue"}, code: 1,
		},
		{
			// A rehearsal's pass, whose serial may be one no real index
			// reaches, never becomes the floor.
			name: "rehearsal passed", files: map[string]string{reproPassedName: "base-20991231000000 f243fc73e72b\n"},
			env: []string{"DEVVM_E2E_BASE_URL=https://127.0.0.1:1"}, serial: "20261201000000", serialAfter: "20261201000000",
			wantNot: []string{"issue"},
		},
		{
			// gh prefers a token in its environment to its login: yours
			// never reaches it.
			name: "a token in the environment", files: map[string]string{reproReportName: "the files differ\n"},
			env:  reproYours(),
			want: []string{"issue create", "env " + reproNoTokens + " GH_HOST=unset"}, wantNot: []string{"yours"}, code: 1,
		},
		{
			// A login whose token went to the system's keyring, which your
			// own gh login shares, files nothing.
			name: "a login in the keyring", files: map[string]string{reproReportName: "the files differ\n"},
			hosts: "github.com:\n    git_protocol: https\n    users:\n        job:\n    user: job\n", wantNot: []string{"issue"}, code: 1,
		},
		{
			name: "no login", files: map[string]string{reproPassedName: "base-20261204023343 f243fc73e72b\n"},
			hosts: "-", wantNot: []string{"issue"}, code: 1,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			j := newReproJob(t)
			for name, text := range c.files {
				writeFile(t, filepath.Join(j.work, name), text)
			}
			if c.serial != "" {
				writeFile(t, filepath.Join(j.repro, "serial"), c.serial+"\n")
			}
			writeFile(t, filepath.Join(j.dir, "open"), c.open)
			switch hosts := filepath.Join(j.repro, "gh", "hosts.yml"); c.hosts {
			case "":
			case "-":
				_ = os.Remove(hosts)
			default:
				writeFile(t, hosts, c.hosts)
			}
			out, code := j.run(t, c.env, "report", j.work, filepath.Join(j.dir, "e2e.log"))
			if code != c.code {
				t.Errorf("exit %d, not %d:\n%s", code, c.code, out)
			}
			log := readText(filepath.Join(j.dir, "gh.log"))
			for _, w := range c.want {
				if !strings.Contains(log, w) {
					t.Errorf("gh wasn't run with %q:\n%s", w, log)
				}
			}
			for _, w := range c.wantNot {
				if strings.Contains(log, w) {
					t.Errorf("gh was run with %q:\n%s", w, log)
				}
			}
			if got := strings.TrimSpace(readText(filepath.Join(j.repro, "serial"))); got != c.serialAfter {
				t.Errorf("the kept serial is %q, not %q", got, c.serialAfter)
			}
		})
	}
}

// The end of the log an unfinished run's issue carries leaves out the
// machine's name, with its domain or .local, and the user's, each as a
// whole word, and private, shared and link-local addresses; the words
// they're part of stay. A name it can't match leaves every line out.
func TestHarnessReproScrub(t *testing.T) {
	log := strings.Join([]string{
		"ssh builder@linux.local:22 on linux.lan and linux.",
		"uid=501(builder) gid=20(staff)",
		"-rw-r--r--  1 builder  staff  0 x",
		"builder: logged in on linux",
		"lima at 192.168.5.15, 10.0.2.15:22 and 172.20.1.1; 100.100.1.1 and 169.254.1.1; 172.40.1.1, 100.128.0.1 and 8.8.8.8 aren't private",
		"linux-image linux.json linux-image-6.8 v1.10.0.1x builders",
	}, "\n") + "\n"
	for _, c := range []struct {
		name, host, user string
		want             []string
	}{
		{
			name: "names", host: "linux.lan", user: "builder",
			want: []string{
				"ssh <user>@<host>:22 on <host> and <host>.", "uid=501(<user>)", "1 <user>  staff", "<user>: logged in on <host>",
				"lima at <ip>, <ip>:22 and <ip>; <ip> and <ip>; 172.40.1.1, 100.128.0.1 and 8.8.8.8",
				"linux-image linux.json linux-image-6.8 v1.10.0.1x builders",
			},
		},
		{name: "a name it can't match", host: "linux", user: `CORP\builder`, want: []string{"The log's lines are left out"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			j := newReproJob(t)
			writeFile(t, filepath.Join(j.dir, "e2e.log"), log)
			env := []string{"DEVVM_REPRO_HOST=" + c.host, "DEVVM_REPRO_USER=" + c.user}
			if _, code := j.run(t, env, "report", j.work, filepath.Join(j.dir, "e2e.log")); code != 1 {
				t.Fatalf("exit %d, not 1", code)
			}
			body := readText(filepath.Join(j.dir, "body"))
			for _, want := range c.want {
				if !strings.Contains(body, want) {
					t.Errorf("the body has no %q:\n%s", want, body)
				}
			}
			if c.user != "builder" && strings.Contains(body, "builder") {
				t.Errorf("the body has the user's name:\n%s", body)
			}
		})
	}
}

// The weekly job's check: it waits while another end-to-end run of this
// user's holds a slot's lock, runs the section once more when it left no
// result, clearing old results before each run, with no GitHub token in
// its environment, and keeps the newest 12 logs.
func TestHarnessReproCheck(t *testing.T) {
	dead := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 0")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	passed := map[string]string{reproPassedName: "base-20261204023343 f243fc73e72b\n"}
	for _, c := range []struct {
		name   string
		lock   int                 // the pid a lock links to, if any
		stale  bool                // an earlier run's pass is in the sandbox
		tries  []map[string]string // what each run leaves
		runs   int
		sleeps int
		code   int
	}{
		{name: "passes", tries: []map[string]string{passed}, runs: 1},
		{name: "passes the second time", tries: []map[string]string{{}, passed}, runs: 2},
		{name: "never finishes", tries: []map[string]string{{"summary": "fail\t1\n"}, {}}, runs: 2, code: 1},
		{name: "an old pass", stale: true, tries: []map[string]string{{}, {}}, runs: 2, code: 1},
		{name: "another run", lock: os.Getpid(), tries: []map[string]string{passed}, runs: 1, sleeps: 1},
		{name: "a run that ended", lock: dead.Process.Pid, tries: []map[string]string{passed}, runs: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			j := newReproJob(t)
			for i, files := range c.tries {
				try := filepath.Join(j.dir, "try"+strconv.Itoa(i+1))
				if err := os.MkdirAll(try, 0o700); err != nil {
					t.Fatal(err)
				}
				for name, text := range files {
					writeFile(t, filepath.Join(try, name), text)
				}
			}
			if c.stale {
				writeFile(t, filepath.Join(j.work, reproPassedName), passed[reproPassedName])
			}
			if c.lock != 0 {
				if err := os.Symlink(strconv.Itoa(c.lock), filepath.Join(j.tmp, "devvm-go-e2e-3.lock")); err != nil {
					t.Fatal(err)
				}
			}
			// The 13 logs of earlier runs: with this run's, the oldest two go.
			logs := filepath.Join(j.repro, "logs")
			if err := os.MkdirAll(logs, 0o700); err != nil {
				t.Fatal(err)
			}
			for i := range 13 {
				writeFile(t, filepath.Join(logs, fmt.Sprintf("202601%02dT000000Z.log", i+1)), "")
			}
			out, code := j.run(t, reproYours(), "check")
			if code != c.code {
				t.Errorf("exit %d, not %d:\n%s", code, c.code, out)
			}
			runs := strings.Count(readText(filepath.Join(j.dir, "mise.log")), "run e2e -- --slot 9 --only reproduce "+reproNoTokens+"\n")
			sleeps := strings.Count(readText(filepath.Join(j.dir, "sleep.log")), "300\n")
			if runs != c.runs || sleeps != c.sleeps {
				t.Errorf("%d runs and %d sleeps, not %d and %d:\n%s", runs, sleeps, c.runs, c.sleeps, readText(filepath.Join(j.dir, "mise.log")))
			}
			gh := readText(filepath.Join(j.dir, "gh.log"))
			if finished := !strings.Contains(gh, notFinished); finished != (c.code == 0) {
				t.Errorf("gh:\n%s", gh)
			}
			kept, _ := filepath.Glob(filepath.Join(logs, "*.log"))
			if len(kept) != 12 || slices.Contains(kept, filepath.Join(logs, "20260102T000000Z.log")) {
				t.Errorf("the logs kept: %v", kept)
			}
		})
	}
}

// writeFile writes text to name, or fails the test.
func writeFile(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}
