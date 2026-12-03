package cosign

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devvmhq/devvm/internal/minisign"
	"github.com/devvmhq/devvm/internal/minisign/minisigntest"
)

// newSecret is a minisign secret key of the test's own, as minisign -G -W
// writes it, and its public key's line.
func newSecret(t testing.TB) (minisign.SecretKey, []byte, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	id := pub[:8]
	raw := append([]byte("Ed\x00\x00B2"), make([]byte, 48)...)
	raw = append(append(append(raw, id...), priv...), make([]byte, 32)...)
	file := []byte("untrusted comment: a test key\n" + base64.StdEncoding.EncodeToString(raw) + "\n")
	k, err := minisign.ParseSecretKey(file)
	if err != nil {
		t.Fatal(err)
	}
	return k, file, base64.StdEncoding.EncodeToString(append(append([]byte("Ed"), id...), pub...))
}

// configFiles writes a good config and its key files into a folder of
// its own, and returns the config's path; change edits the config's text
// first. Its devvm checkout and commit are placeholders, which only
// devvm-cosign check reads (withCheckout).
func configFiles(t *testing.T, change func(string) string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	_, secret, pub := newSecret(t)
	_, baseSecret, basePub := newSecret(t)
	app, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"release.key": secret, "base.key": baseSecret,
		"app.pem": pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(app)}),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	checkout, pinned := filepath.Join(dir, "devvm"), strings.Repeat("a", 40)
	text := `repo = "devvmhq/devvm"
tap = "devvmhq/homebrew-tap"
state_dir = "` + dir + `"
tag_signers = ["` + realTagPub + `"]
runtime = "podman"

[devvm]
checkout = "` + checkout + `"
commit = "` + pinned + `"

[release]
secret_key = "` + filepath.Join(dir, "release.key") + `"
legacy_key = "` + minisigntest.NewKey().Public() + `"
keys = { ci = "` + minisigntest.NewKey().Public() + `", cosign = "` + pub + `", recovery = "` + minisigntest.NewKey().Public() + `" }

[base]
secret_key = "` + filepath.Join(dir, "base.key") + `"
keys = { ci = "` + minisigntest.NewKey().Public() + `", cosign = "` + basePub + `", recovery = "` + minisigntest.NewKey().Public() + `" }

[app]
id = "` + appID + `"
installation = ` + strconv.Itoa(install) + `
private_key = "` + filepath.Join(dir, "app.pem") + `"
`
	if change != nil {
		text = change(text)
	}
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, dir
}

// A good config loads with its keys and defaults; devvm-cosign check
// passes on it.
func TestLoadConfig(t *testing.T) {
	path, dir := configFiles(t, nil)
	s, err := LoadConfig(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if s.GitURL != "https://github.com/devvmhq/devvm.git" || s.API != "https://api.github.com" || s.Base == nil ||
		s.Release.Legacy == nil || len(s.Signers) != 1 || s.AppKey == nil || s.StateDir != dir ||
		s.Release.Workflow != "release.yml" || s.Base.Workflow != "base.yml" || s.Base.MaxSnapshotAge != 60*24*time.Hour ||
		s.Base.Repo != "devvmhq/base" || s.Config.Base.VM != nil {
		t.Errorf("LoadConfig: %+v", s)
	}
	if _, ok := New(s, &strings.Builder{}).BaseBuilder.(NoBaseBuild); !ok {
		t.Error("a co-signer with no build VM builds bases")
	}
	// With a build VM: its defaults, and a co-signer that builds bases.
	path, _ = configFiles(t, withVM)
	if s, err = LoadConfig(path, ""); err != nil {
		t.Fatal(err)
	}
	if v := s.Config.Base.VM; v == nil || v.QEMU != "/usr/bin/qemu-system-x86_64" || v.Passt != "/usr/bin/passt" || v.Bwrap != "/usr/bin/bwrap" ||
		v.CPUs != 8 || v.MemoryGiB != 12 || v.DiskGiB != 40 || v.Hours != 4 {
		t.Errorf("the VM: %+v", s.Config.Base.VM)
	}
	c := New(s, &strings.Builder{})
	if b, ok := c.BaseBuilder.(BaseBuild); !ok || b.Src == c.Builder.(ReleaseBuild).Src || !strings.HasPrefix(b.Disks, s.StateDir+"/") || strings.HasPrefix(b.Disks, s.BuildDir) {
		t.Errorf("the base's builder: %+v", c.BaseBuilder)
	}
	if tok := c.GitHub.Tokens.(*AppToken); strings.Join(tok.Repos, " ") != "devvm homebrew-tap base" {
		t.Errorf("the token's repositories: %v", tok.Repos)
	}
}

// withVM adds a build VM to a config, its files pinned.
func withVM(s string) string {
	return strings.Replace(s, "[app]\n", `[base.vm]
kernel = "/var/lib/devvm-cosign/vm/vmlinuz"
kernel_sha256 = "`+strings.Repeat("a", 64)+`"
initrd = "/var/lib/devvm-cosign/vm/initrd.img"
initrd_sha256 = "`+strings.Repeat("b", 64)+`"
root = "/var/lib/devvm-cosign/vm/root.ext4"
root_sha256 = "`+strings.Repeat("c", 64)+`"

[app]
`, 1)
}

// Under its unit, the key files, root's, are read from systemd's
// credentials folder by their own names, never from where the config
// says they are, which the co-signer's user can't read.
func TestConfigCredentials(t *testing.T) {
	path, dir := configFiles(t, nil)
	creds := t.TempDir()
	// systemd's system manager makes each credential root's, readable by
	// the service's group, mode 0440, in a folder only the service sees.
	for _, name := range []string{"release.key", "base.key", "app.pem"} {
		if err := os.Rename(filepath.Join(dir, name), filepath.Join(creds, name)); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(creds, name), 0o440); err != nil { //nolint:gosec // G302: the mode systemd gives a credential, which the test is about
			t.Fatal(err)
		}
	}
	if _, err := LoadConfig(path, ""); err == nil {
		t.Error("loaded with no key files where the config says")
	}
	if _, err := LoadConfig(path, creds); err != nil {
		t.Errorf("LoadConfig from the credentials: %v", err)
	}
	// Anyone else reading it is refused there too.
	if err := os.Chmod(filepath.Join(creds, "base.key"), 0o444); err != nil { //nolint:gosec // G302: a mode the config must refuse
		t.Fatal(err)
	}
	if _, err := LoadConfig(path, creds); err == nil {
		t.Error("loaded a credential anyone can read")
	}
	if err := os.Remove(filepath.Join(creds, "base.key")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path, creds); err == nil {
		t.Error("loaded with a credential missing")
	}
}

// A config is refused for anything out of place: a key it doesn't know,
// a key file others can read, a secret key that isn't the cosign key's,
// a tap under another owner, a URL that isn't HTTPS, no signers, an
// unpinned commit, or a base with an old key.
func TestConfigRefused(t *testing.T) {
	for name, change := range map[string]func(string) string{
		"an unknown key": func(s string) string { return "extra = 1\n" + s },
		"a tap elsewhere": func(s string) string {
			return strings.Replace(s, `"devvmhq/homebrew-tap"`, `"someone/homebrew-tap"`, 1)
		},
		"http": func(s string) string { return "api_url = \"http://api.github.com\"\n" + s },
		"no signers": func(s string) string {
			return strings.Replace(s, "tag_signers = [\""+realTagPub+"\"]", "tag_signers = []", 1)
		},
		"an RSA signer":    func(s string) string { return strings.Replace(s, realTagPub, "ssh-rsa AAAAB3NzaC1yc2E x", 1) },
		"a short commit":   func(s string) string { return strings.Replace(s, "commit = \"", "commit = \"abc", 1) },
		"a runtime":        func(s string) string { return strings.Replace(s, `"podman"`, `"lxc"`, 1) },
		"a relative state": func(s string) string { return "state_dir = \"x\"\n" + strings.Replace(s, "state_dir", "#", 1) },
		"no app":           func(s string) string { return strings.Replace(s, "installation = ", "installation = -", 1) },
		"swapped keys": func(s string) string {
			return strings.Replace(strings.Replace(s, "release.key", "RELEASE", 1), "base.key", "release.key", 1)
		},
		"a base legacy key":   func(s string) string { return strings.Replace(s, "[base]\n", "[base]\nlegacy_key = \"x\"\n", 1) },
		"a bad legacy key":    func(s string) string { return strings.Replace(s, "legacy_key = \"", "legacy_key = \"x", 1) },
		"a missing role":      func(s string) string { return strings.Replace(s, "recovery = ", "other = ", 1) },
		"not TOML":            func(s string) string { return s + "[[" },
		"a relative key file": func(s string) string { return strings.Replace(s, "secret_key = \"/", "secret_key = \"", 1) },
		"a workflow path":     func(s string) string { return "release_workflow = \"../x.yml\"\n" + s },
		"a base workflow":     func(s string) string { return strings.Replace(s, "[base]\n", "[base]\nworkflow = \"base\"\n", 1) },
		"a snapshot bound":    func(s string) string { return strings.Replace(s, "[base]\n", "[base]\nmax_snapshot_days = 400\n", 1) },
		"no snapshot bound":   func(s string) string { return strings.Replace(s, "[base]\n", "[base]\nmax_snapshot_days = -1\n", 1) },
		"a relative notify":   func(s string) string { return "notify = [\"notify-cj\"]\n" + s },
		"builds in the state": func(s string) string {
			return regexp.MustCompile(`state_dir = "(.*)"`).ReplaceAllString(s, "state_dir = \"$1\"\nbuild_dir = \"$1/build\"")
		},
		"the state in builds": func(s string) string { return "build_dir = \"/\"\n" + s },
		"a relative build":    func(s string) string { return "build_dir = \"build\"\n" + s },
		"a base repo elsewhere": func(s string) string {
			return strings.Replace(s, "[base]\n", "[base]\nrepo = \"someone/base\"\n", 1)
		},
		"devvm's repo for bases": func(s string) string {
			return strings.Replace(s, "[base]\n", "[base]\nrepo = \"devvmhq/devvm\"\n", 1)
		},
		"an unpinned VM root": func(s string) string {
			return strings.Replace(withVM(s), "root_sha256 = \"", "root_sha256 = \"x", 1)
		},
		"a relative VM kernel": func(s string) string { return strings.Replace(withVM(s), "kernel = \"/", "kernel = \"", 1) },
		"a VM of no memory": func(s string) string {
			return strings.Replace(withVM(s), "root = \"", "memory_gib = 1\nroot = \"", 1)
		},
		"a VM of a day": func(s string) string {
			return strings.Replace(withVM(s), "root = \"", "hours = 24\nroot = \"", 1)
		},
		"an unknown VM key": func(s string) string { return strings.Replace(withVM(s), "root = \"", "shares = 1\nroot = \"", 1) },
		"a relative bwrap": func(s string) string {
			return strings.Replace(withVM(s), "root = \"", "bwrap = \"bwrap\"\nroot = \"", 1)
		},
		"the host's loopback for DNS": func(s string) string {
			return strings.Replace(withVM(s), "root = \"", "dns = \"127.0.0.53\"\nroot = \"", 1)
		},
		"a resolver by name": func(s string) string {
			return strings.Replace(withVM(s), "root = \"", "dns = \"dns.example\"\nroot = \"", 1)
		},
	} {
		path, _ := configFiles(t, change)
		if _, err := LoadConfig(path, ""); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	// No release keys, as before they're made: it doesn't start, and says
	// where making them is described.
	path, _ := configFiles(t, func(s string) string {
		return regexp.MustCompile(`(?m)^keys = \{.*\}\n`).ReplaceAllLiteralString(s, "")
	})
	if _, err := LoadConfig(path, ""); err == nil || !strings.Contains(err.Error(), "no release keys") || !strings.Contains(err.Error(), "github-setup.md") {
		t.Errorf("no release keys: %v", err)
	}
	for _, mode := range []os.FileMode{0o640, 0o604, 0o644} {
		path, dir := configFiles(t, nil)
		if err := os.Chmod(filepath.Join(dir, "release.key"), mode); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(path, ""); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("a key file with mode %04o: %v", mode, err)
		}
		if err := os.Chmod(filepath.Join(dir, "release.key"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(dir, "app.pem"), mode); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(path, ""); err == nil {
			t.Errorf("an app key with mode %04o: loaded", mode)
		}
	}
	path, dir := configFiles(t, nil)
	if err := os.Remove(filepath.Join(dir, "app.pem")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "app.pem"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path, ""); err == nil {
		t.Error("a folder for the app's key: loaded")
	}
	if _, err := LoadConfig(filepath.Join(dir, "none.toml"), ""); err == nil {
		t.Error("no config: loaded")
	}
}
