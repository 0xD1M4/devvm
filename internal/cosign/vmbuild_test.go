package cosign

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testImage is the tests' builder image, by its digest.
const testImage = "docker.io/library/ubuntu:26.04@sha256:2431ef40ba297198424288808116592542a461063c4abe97e2bbe048582b8d49"

// newBaseBuild is a BaseBuild of the tests' repositories, whose VM is
// the test binary as QEMU and passt and gives back the test base's
// files, and whose skopeo writes a stand-in archive.
func newBaseBuild(t *testing.T, key tagKey) (BaseBuild, string, string) {
	t.Helper()
	checkout, upstream, pinned := buildRepos(t, key)
	rb := newBuild(t, checkout, upstream, pinned, key.signer())
	dir := t.TempDir()
	rb.Runtime = fakeRuntime(t, dir)
	v := fakeVM(t, dir)
	v.Skopeo = filepath.Join(dir, "skopeo")
	// skopeo copy --quiet --all docker://REF oci-archive:PATH
	if err := os.WriteFile(v.Skopeo, []byte("#!/bin/sh\necho \"$4\" > \"${5#oci-archive:}\"\n"), 0o755); err != nil { //nolint:gosec // a test's script
		t.Fatal(err)
	}
	outs := filepath.Join(dir, "outs")
	if err := os.MkdirAll(outs, 0o750); err != nil {
		t.Fatal(err)
	}
	record := "key " + testBundle + "\npackage-version 7.0.0-44.44\nrelease 7.0.0-44-generic\narch arm64\nsnapshot 20261201T000000Z\nbusybox-static 1:1.37.0-6ubuntu1\n"
	for name, data := range map[string][]byte{
		baseName: []byte("base"), recordName: []byte("record"),
		kernelName: tgz([2]string{"kernel", "k"}, [2]string{"bundle.txt", record}), "modules-full-" + testBundle + "-arm64.erofs.gz": []byte("full"),
	} {
		if err := os.WriteFile(filepath.Join(outs, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The VMs' folder has a short path, as passt's socket goes in it.
	disks, err := os.MkdirTemp("", "vm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(disks) })
	b := BaseBuild{ReleaseBuild: rb, VM: v, Images: filepath.Join(dir, "images"), Disks: disks}
	b.childEnv = [2][]string{{"DEVVM_COSIGN_FAKE=passt"}, {"DEVVM_COSIGN_FAKE=qemu", "DEVVM_COSIGN_STATUS=0", "DEVVM_COSIGN_OUTDIR=" + outs}}
	return b, checkout, upstream
}

// A base's build checks its tag as a release's does, at the commit CI's
// index names, builds the tag's devvm-basebuild, works out the root's key
// with it on the host, keeps the builder image by its digest, builds in
// the VM, and checks the bundle the VM gave back against the key the
// tag's devvm-basebuild works out from its versions.
func TestBaseBuild(t *testing.T) {
	key := newTagKey(t)
	b, _, upstream := newBaseBuild(t, key)
	commit := git(t, upstream, nil, "rev-parse", "main")
	job := BaseJob{Tag: "v1.2.3", Commit: commit, Arch: "arm64", Snapshot: "20261201T000000Z", Out: t.TempDir()}
	built, err := b.Build(t.Context(), job)
	if err != nil {
		t.Fatalf("Build: %v\n%s", err, b.Log)
	}
	if built.Root != testRoot || built.Kernel.Key != testBundle || built.Kernel.PackageVersion != "7.0.0-44.44" || built.Kernel.Busybox != "1:1.37.0-6ubuntu1" {
		t.Errorf("built: %+v", built)
	}
	for _, name := range []string{baseName, recordName, kernelName} {
		if _, err := os.Stat(filepath.Join(job.Out, name)); err != nil {
			t.Errorf("no %s: %v", name, err)
		}
	}
	kept, err := os.ReadFile(filepath.Join(b.Images, "sha256-2431ef40ba297198424288808116592542a461063c4abe97e2bbe048582b8d49.tar"))
	if err != nil || !strings.Contains(string(kept), "docker://docker.io/library/ubuntu@sha256:2431") {
		t.Errorf("the builder image kept: %q, %v", kept, err)
	}
	keys, err := b.RootKeys(t.Context(), "v1.2.3", "20261201T000000Z")
	if err != nil || keys["arm64"] != testRoot || keys["amd64"] != testRoot {
		t.Errorf("RootKeys: %v, %v", keys, err)
	}
	for _, dir := range []string{b.Src, b.Work, b.Disks} {
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("%s kept %v", dir, left)
		}
	}
}

// A base's build is refused at another commit than the tag's, at a tag
// whose signer isn't pinned, at a tag with no devvm-basebuild
// (errNoRecipe), and when the bundle the VM gave back isn't the one its
// versions make.
func TestBaseBuildRefused(t *testing.T) {
	key := newTagKey(t)
	for name, tc := range map[string]struct {
		change func(t *testing.T, b *BaseBuild, checkout, upstream string, job *BaseJob)
		want   string
	}{
		"another commit": {func(_ *testing.T, _ *BaseBuild, _, _ string, job *BaseJob) { job.Commit = strings.Repeat("0", 40) }, "but the tag is at"},
		"an unpinned signer": {func(t *testing.T, b *BaseBuild, _, _ string, _ *BaseJob) {
			b.Signers = []Signer{newTagKey(t).signer()}
		}, "isn't a tag signer"},
		"no devvm-basebuild": {func(t *testing.T, _ *BaseBuild, _, upstream string, job *BaseJob) {
			git(t, upstream, nil, "rm", "-q", "cmd/devvm-basebuild/main.go")
			git(t, upstream, nil, "commit", "-q", "-m", "no basebuild")
			job.Commit = git(t, upstream, nil, "rev-parse", "HEAD")
			tagObject(t, upstream, key, "v1.2.3", job.Commit)
		}, "no devvm-basebuild"},
		"another bundle": {func(t *testing.T, b *BaseBuild, checkout, _ string, _ *BaseJob) {
			if err := os.WriteFile(filepath.Join(checkout, "scripts", "BADKEY"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			git(t, checkout, nil, "add", ".")
			git(t, checkout, nil, "commit", "-q", "-m", "bad key")
			b.Commit = git(t, checkout, nil, "rev-parse", "HEAD")
		}, "its fields make"},
	} {
		b, checkout, upstream := newBaseBuild(t, key)
		job := BaseJob{Tag: "v1.2.3", Commit: git(t, upstream, nil, "rev-parse", "main"), Arch: "arm64", Snapshot: "20261201T000000Z", Out: t.TempDir()}
		tc.change(t, &b, checkout, upstream, &job)
		_, err := b.Build(t.Context(), job)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q\n%s", name, err, tc.want, b.Log.(*bytes.Buffer))
		}
		if name == "no devvm-basebuild" && !errors.Is(err, errNoRecipe) {
			t.Errorf("%s: %v isn't errNoRecipe", name, err)
		}
	}
}
