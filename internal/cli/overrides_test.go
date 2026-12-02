package cli

import (
	"testing"

	"github.com/devvmhq/devvm/assets"
	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/lima"
	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/testbuild"
	"github.com/devvmhq/devvm/internal/upgrade"
	"github.com/devvmhq/devvm/packaging"
)

// A release, as this test binary is (built without the test build's
// flag), reads none of the test overrides, whatever its environment
// says: its mise is the pinned one, its backends check the real
// /dev/kvm and its host is this machine. The CLI tests' test build reads
// them all (the scripts).
func TestReleaseReadsNoOverrides(t *testing.T) {
	if testbuild.On() {
		t.Skip("a test build")
	}
	if o, err := readOverrides(func(string) string { return "/x" }); o != (Overrides{}) || err != nil {
		t.Errorf("readOverrides = %+v, %v", o, err)
	}
	for _, k := range []string{
		"DEVVM_HOST_MISE", "DEVVM_KVM", "DEVVM_UBUNTU_URL", "DEVVM_UNREVIEWED", "DEVVM_LAYOUT", "DEVVM_SNAPSHOT", "DEVVM_SNAPSHOT_URL", "DEVVM_ARCHIVE_KEY", "DEVVM_ARCHIVE_URL",
		"DEVVM_REPO_URL", "DEVVM_RELEASE_KEY", "DEVVM_RELEASE_KEYS", "DEVVM_RELEASE_CA", "DEVVM_TEST_VERSION", "DEVVM_HISTORY_MAX", "DEVVM_TOOL_SLOTS", "DEVVM_LIMA_TEMPLATES",
		platform.TestCPUs, platform.TestMemoryGiB, platform.TestFreeGiB, platform.TestListWait,
	} {
		t.Setenv(k, "1")
	}
	t.Setenv("DEVVM_LAYOUT", "legacy") // a layout a test build would take
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("DEVVM_LIMA_HOME", t.TempDir())
	u, _, _ := testUI()
	a := newApp(u)
	tl, err := a.tools()
	if err != nil {
		t.Fatal(err)
	}
	if tl.Mise != "" || tl.MaxSlots != 0 {
		t.Errorf("mise = %q, slots %d", tl.Mise, tl.MaxSlots)
	}
	r, err := a.registry()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := r.Lookup("lima")
	if l, _ := backend.As[*lima.Lima](b); l.KVM != "/dev/kvm" || len(r.Unreviewed) != 0 || l.Templates() == "1" {
		t.Errorf("KVM %q, let through %v, templates %q", l.KVM, r.Unreviewed, l.Templates())
	}
	// New images and VMs get the slim layout, whatever DEVVM_LAYOUT says,
	// and a slim base's snapshot is Ubuntu's, checked with devvm's own
	// archive key.
	env, err := a.vmEnv()
	if err != nil || env.Layout != state.SlimLayout || env.SnapshotAt != "" || env.SnapshotURL != "" || env.ArchiveURL != "" || env.Assets != assets.FS {
		t.Errorf("the layout and the snapshot: %v", err)
	}
	if got, want := a.host().CPUs(), (platform.Host{}).CPUs(); got != want {
		t.Errorf("the host's CPUs = %d, want %d", got, want)
	}
	// devvm upgrade's releases are GitHub's, checked with the keys built in.
	up, err := a.upgrader()
	if err != nil {
		t.Fatal(err)
	}
	if up.Source.URL != upgrade.Repo || up.Source.Key != packaging.MinisignKey() || up.Current != devvmVersion() {
		t.Errorf("upgrade's source %q, key %q, version %q", up.Source.URL, up.Source.Key, up.Current)
	}
	// The release keys are keys/'s: none until they're made, or all three.
	have := 0
	for _, r := range minisign.Roles() {
		want := packaging.Key(minisign.KeyFile(minisign.Release, r))
		if want != "" {
			have++
		}
		if k, ok := up.Source.Keys[r]; k != want || ok != (want != "") {
			t.Errorf("upgrade's %s key %q, want keys/'s %q", r, k, want)
		}
	}
	if have != 0 && have != len(minisign.Roles()) {
		t.Errorf("%d of the release keys built in", have)
	}
}
