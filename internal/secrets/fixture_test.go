package secrets

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/proxy"
)

// storeFixture is a secret a release's store on Linux holds as a file, in
// its frozen state (testdata/v<release>/linux, which that release itself
// made: never regenerated), and the VM whose bindings ask for it.
type storeFixture struct {
	release, vmHash, secret, value string
}

// storeFixtures are every release's: at least one for each release with a
// frozen state.
func storeFixtures() []storeFixture {
	return []storeFixture{
		// 0.1.0's app VM and its github secret.
		{release: "0.1.0", vmHash: "6a14d8553d070e", secret: "github", value: "ghp_testfakev010"},
		// 0.2.0-rc.1's app VM, its github secret and stripe, a secret of
		// the user's own.
		{release: "0.2.0-rc.1", vmHash: "888e4a66d84e06", secret: "github", value: "ghp_testfakev020rc1"},
		{release: "0.2.0-rc.1", vmHash: "888e4a66d84e06", secret: "stripe", value: "sk_test_fakev020rc1"},
	}
}

// Every release with a frozen state has its secret in storeFixtures.
func TestStoreFixturesListed(t *testing.T) {
	found, err := filepath.Glob(filepath.Join("..", "..", "testdata", "v*", "linux"))
	if err != nil || len(found) == 0 {
		t.Fatalf("no release's state on Linux: %v", err)
	}
	for _, f := range found {
		release := strings.TrimPrefix(filepath.Base(filepath.Dir(f)), "v")
		if !slices.ContainsFunc(storeFixtures(), func(s storeFixture) bool { return s.release == release }) {
			t.Errorf("%s: not in storeFixtures", f)
		}
	}
}

// A release's store on Linux, where a secret is a file, gives a VM's
// proxy the value its binding asks for: the binding that release wrote,
// without the ID a secret of yours has, still fits the secret as it's
// defined today. The copy is the test's own, its files private as the
// release left them (the fixture's modes, which git doesn't keep).
func TestFixtureStoreGet(t *testing.T) {
	for _, f := range storeFixtures() {
		t.Run("v"+f.release+"/"+f.secret, func(t *testing.T) { checkStoreFixture(t, f) })
	}
}

// checkStoreFixture checks f's secret, as TestFixtureStoreGet says.
func checkStoreFixture(t *testing.T, f storeFixture) {
	t.Helper()
	src := filepath.Join("..", "..", "testdata", "v"+f.release, "linux")
	dst := t.TempDir()
	if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	d := paths.Dirs{
		Home: filepath.Join(dst, "home"), Data: filepath.Join(dst, "data", "devvm"),
		Config: filepath.Join(dst, "config", "devvm"),
	}
	s := NewStore(d, &msg.Fake{OnWarn: func(m msg.M) { t.Log(m.Names()) }})
	s.Keychain = false
	s.Getenv = func(string) string { return "" }
	bindings := filepath.Join(d.Data, "vms", f.vmHash, "run", "secrets.json")
	files := []string{s.File(f.secret), bindings}
	if _, err := os.Stat(d.CustomSecrets()); err == nil {
		files = append(files, d.CustomSecrets())
	}
	for _, file := range files {
		if err := os.Chmod(file, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	list, err := proxy.ReadBindings(bindings)
	if err != nil {
		t.Fatalf("ReadBindings(%s) = %v", f.vmHash, err)
	}
	var found bool
	for _, b := range list.Bindings {
		if b.Name != f.secret {
			continue
		}
		found = true
		if v, err := s.Get(t.Context(), b); v.Reveal() != f.value || err != nil {
			t.Errorf("Get(%+v) = %q, %v", b, v.Reveal(), err)
		}
	}
	if !found {
		t.Fatalf("%s's bindings have no %s: %+v", f.vmHash, f.secret, list.Bindings)
	}
	checkStoreSavedAgain(t, s, f.secret, files)
}

// checkStoreSavedAgain checks that name's value, read and saved again, a
// known secret as Save saves one and one of yours as Yours.Save does,
// leaves files, its value's and its definitions', with the release's bytes.
func checkStoreSavedAgain(t *testing.T, s *Store, name string, files []string) {
	t.Helper()
	before := map[string]string{}
	for _, file := range files {
		b, err := os.ReadFile(file) //nolint:gosec // the test's own copy of the fixture
		if err != nil {
			t.Fatal(err)
		}
		before[file] = string(b)
	}
	v, err := s.Value(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	if _, known := Lookup(name); known {
		err = s.Save(t.Context(), name, v)
	} else {
		sec, ok, lerr := YoursOf(s).Lookup(name)
		if !ok || lerr != nil {
			t.Fatalf("Lookup(%s) = %v, %v", name, ok, lerr)
		}
		err = YoursOf(s).Save(t.Context(), sec, v)
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if after, _ := os.ReadFile(file); string(after) != before[file] { //nolint:gosec // the test's own copy of the fixture
			t.Errorf("%s: %s saved again as %q, the release wrote %q", name, file, after, before[file])
		}
	}
}
