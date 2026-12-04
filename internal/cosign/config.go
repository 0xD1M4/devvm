package cosign

import (
	"cmp"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/devvmhq/devvm/internal/minisign"
)

// The co-signer's files, by default.
const (
	DefaultConfig = "/etc/devvm-cosign/config.toml"
	defaultState  = "/var/lib/devvm-cosign"
	defaultBuild  = "/var/lib/devvm-cosign-build"
	maxConfig     = 1 << 20
	maxKeyFile    = 64 << 10
)

// Config is /etc/devvm-cosign/config.toml: what the co-signer trusts and
// signs with, all of it pinned here, on its own machine, and none of it
// read from GitHub or from what it builds.
type Config struct {
	// Repo is devvm's repository, owner/name, and Tap the Homebrew tap's,
	// under the same owner, as the app's one installation covers both.
	Repo string `toml:"repo"`
	Tap  string `toml:"tap"`
	// GitURL is where tags are fetched from, https://github.com/<repo>.git
	// by default.
	GitURL string `toml:"git_url"`
	// API and Uploads are GitHub's API and uploads roots, by default
	// https://api.github.com and https://uploads.github.com.
	API     string `toml:"api_url"`
	Uploads string `toml:"uploads_url"`
	// StateDir holds state.json, the reports, the kept formulas, CI's
	// staged files and the builds' clones, none of which a build's
	// container can reach, /var/lib/devvm-cosign by default. BuildDir
	// holds what the containers write, the builds' work and caches and
	// podman's storage, /var/lib/devvm-cosign-build by default; the two
	// are apart, so the podman service's unit can hide the first whole.
	StateDir string `toml:"state_dir"`
	BuildDir string `toml:"build_dir"`
	// Devvm is the co-signer's own devvm: a checkout of a release tag
	// that the maintainer checked by hand, at the commit pinned here,
	// whose release.sh rebuilds each release.
	Devvm DevvmConfig `toml:"devvm"`
	// TagSigners are the SSH public keys whose signed tags it builds, as
	// .pub files have them.
	TagSigners []string `toml:"tag_signers"`
	// Runtime is the container runtime release.sh builds with, podman or
	// docker (DEVVM_RELEASE_RUNTIME); its choice when "".
	Runtime string `toml:"runtime"`
	// ReleaseWorkflow is the file name, in .github/workflows, of the
	// workflow whose artifact hands over each release CI built,
	// release.yml by default.
	ReleaseWorkflow string `toml:"release_workflow"`
	// Notify is a command, its program's absolute path then its
	// arguments, that each run that failed or alerted runs, with the
	// failures on its stdin, so a maintainer hears of it; none when empty.
	Notify []string `toml:"notify"`
	// Release and Base are each kind's keys. Base is optional until
	// bases are published.
	Release KindConfig  `toml:"release"`
	Base    *KindConfig `toml:"base"`
	// App is the GitHub App whose installation token it calls GitHub
	// with.
	App AppConfig `toml:"app"`
}

// DevvmConfig is the co-signer's own devvm checkout.
type DevvmConfig struct {
	Checkout string `toml:"checkout"`
	Commit   string `toml:"commit"`
}

// KindConfig is one kind's keys: the co-signer's secret key's file, and
// the three roles' public keys that devvm embeds for the kind.
type KindConfig struct {
	SecretKey string            `toml:"secret_key"`
	Keys      map[string]string `toml:"keys"`
	// LegacyKey, for releases while they bridge from the old release key,
	// is that key: a release is published only once its SHA256SUMS.minisig
	// checks out with it too, so 0.1 and 0.2 can upgrade to it.
	LegacyKey string `toml:"legacy_key"`
	// Workflow, for bases, is the file name of the workflow whose artifact
	// hands over each base CI built, base.yml by default, and
	// MaxSnapshotDays how old a base's Ubuntu snapshot may be, 60 by
	// default (ParseIndex says why).
	Workflow        string `toml:"workflow"`
	MaxSnapshotDays int    `toml:"max_snapshot_days"`
	// Repo, for bases, is the repository bases are published to, as its
	// latest release each, <owner>/base by default; and VM the throwaway
	// VM each base's build runs in, none when it's left out, when only a
	// base whose every file the co-signer checked before is signed.
	Repo string    `toml:"repo"`
	VM   *VMConfig `toml:"vm"`
}

// VMConfig is the throwaway VM a base's build runs in (BaseBuild): its
// kernel, initrd and root file system, each pinned by its SHA-256, which
// packaging/cosign/build-vm.sh makes; QEMU's and passt's programs; and
// its processors, memory, scratch disk and time limit.
type VMConfig struct {
	Kernel       string `toml:"kernel"`
	KernelSHA256 string `toml:"kernel_sha256"`
	Initrd       string `toml:"initrd"`
	InitrdSHA256 string `toml:"initrd_sha256"`
	Root         string `toml:"root"`
	RootSHA256   string `toml:"root_sha256"`
	QEMU         string `toml:"qemu"`
	Passt        string `toml:"passt"`
	Skopeo       string `toml:"skopeo"`
	// Bwrap is bubblewrap, which runs QEMU in a sandbox of its own, apart
	// from the keys (VMConfig.sandbox). passt runs outside it, in the run's
	// own namespaces, and isolates itself once it has started.
	Bwrap string `toml:"bwrap"`
	// DNS is the resolver the VM is given, an IP address, when the host's
	// resolv.conf names only its own loopback stub (systemd-resolved's),
	// which passt doesn't give a VM: "" for the host's.
	DNS       string `toml:"dns"`
	CPUs      int    `toml:"cpus"`
	MemoryGiB int    `toml:"memory_gib"`
	DiskGiB   int    `toml:"disk_gib"`
	Hours     int    `toml:"hours"`

	// limit, when set, is the VM's time limit in place of Hours, and
	// freeSpace the free space of a folder's file system in place of
	// statfs's: the tests'.
	limit     time.Duration
	freeSpace func(dir string) (uint64, error)
}

// AppConfig is the GitHub App's ID (or client ID), its installation's ID
// and its private key's file.
type AppConfig struct {
	ID           string `toml:"id"`
	Installation int64  `toml:"installation"`
	PrivateKey   string `toml:"private_key"`
}

// A Kind is one kind's keys, read: the three public keys, the
// co-signer's secret key, and for releases the old key while the bridge
// lasts.
type Kind struct {
	Keys   minisign.Keys
	Secret minisign.SecretKey
	Legacy *minisign.PublicKey
	// Workflow is the workflow file whose artifacts hand this kind over.
	Workflow string
	// MaxSnapshotAge bounds a base's snapshot's age.
	MaxSnapshotAge time.Duration
	// Repo, for bases, is the repository they're published to.
	Repo string
}

// Setup is the config, checked, with its keys read.
type Setup struct {
	Config
	Signers []Signer
	Release Kind
	Base    *Kind
	AppKey  *rsa.PrivateKey
}

// repoName is an owner/name on GitHub.
var repoName = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}/[A-Za-z0-9._-]{1,100}$`)

// ReadConfig reads the config at path, refusing a key it doesn't know,
// and checks it, without reading its key files: what devvm-cosign retry
// and ack need, which change the state alone.
func ReadConfig(path string) (Config, error) {
	data, err := readFile(path, maxConfig, 0)
	if err != nil {
		return Config{}, err
	}
	var c Config
	md, err := toml.Decode(string(data), &c)
	if err != nil {
		return Config{}, fmt.Errorf("reading %s: %w", path, err)
	}
	if un := md.Undecoded(); len(un) > 0 {
		return Config{}, fmt.Errorf("%s has %s, which the co-signer doesn't read", path, un[0])
	}
	c.defaults()
	if err := c.check(); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// LoadConfig reads the config at path (ReadConfig) and its keys,
// checking each. creds is systemd's credentials folder
// ($CREDENTIALS_DIRECTORY), "" for none: the service's unit loads each
// key file, root's, into it (LoadCredential=) under the file's own name,
// and the co-signer reads it from there, never the file itself, which its
// user can't read.
func LoadConfig(path, creds string) (*Setup, error) {
	c, err := ReadConfig(path)
	if err != nil {
		return nil, err
	}
	s := &Setup{Config: c}
	for _, line := range c.TagSigners {
		sg, err := ParseSigner(line)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		s.Signers = append(s.Signers, sg)
	}
	if s.Release, err = readKind(minisign.Release, c.Release, creds); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	s.Release.Workflow = c.ReleaseWorkflow
	if c.Base != nil {
		if c.Base.LegacyKey != "" {
			return nil, fmt.Errorf("%s: a base has no old key: take [base]'s legacy_key out", path)
		}
		b, err := readKind(minisign.Base, *c.Base, creds)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		b.Workflow, b.MaxSnapshotAge, b.Repo = c.Base.Workflow, time.Duration(c.Base.MaxSnapshotDays)*24*time.Hour, c.Base.Repo
		s.Base = &b
	}
	key, err := readFile(credential(c.App.PrivateKey, creds), maxKeyFile, forbidden(creds))
	if err != nil {
		return nil, err
	}
	if s.AppKey, err = ParseAppKey(key); err != nil {
		return nil, fmt.Errorf("%s: %w", c.App.PrivateKey, err)
	}
	return s, nil
}

// defaults fills in what c leaves out.
func (c *Config) defaults() {
	if c.GitURL == "" {
		c.GitURL = "https://github.com/" + c.Repo + ".git"
	}
	if c.API == "" {
		c.API = "https://api.github.com"
	}
	if c.Uploads == "" {
		c.Uploads = "https://uploads.github.com"
	}
	if c.StateDir == "" {
		c.StateDir = defaultState
	}
	if c.BuildDir == "" {
		c.BuildDir = defaultBuild
	}
	if c.ReleaseWorkflow == "" {
		c.ReleaseWorkflow = "release.yml"
	}
	if c.Base != nil && c.Base.Workflow == "" {
		c.Base.Workflow = "base.yml"
	}
	if c.Base != nil && c.Base.MaxSnapshotDays == 0 {
		c.Base.MaxSnapshotDays = defaultSnapshotDays
	}
	if c.Base != nil && c.Base.Repo == "" {
		c.Base.Repo = owner(c.Repo) + "/base"
	}
	if c.Base != nil && c.Base.VM != nil {
		c.Base.VM.defaults()
	}
}

// defaults fills in what v leaves out: Fedora's and Debian's paths for
// QEMU, passt, skopeo and bwrap, 8 processors, 12 GiB of memory, a
// scratch disk of 40 GiB, so a VM fits in the 70 GB the setup asks to
// keep free (room), and 4 hours, which an arm64 build under emulation
// needs.
func (v *VMConfig) defaults() {
	v.QEMU = cmp.Or(v.QEMU, "/usr/bin/qemu-system-x86_64")
	v.Passt = cmp.Or(v.Passt, "/usr/bin/passt")
	v.Skopeo = cmp.Or(v.Skopeo, "/usr/bin/skopeo")
	v.Bwrap = cmp.Or(v.Bwrap, "/usr/bin/bwrap")
	v.CPUs = cmp.Or(v.CPUs, 8)
	v.MemoryGiB = cmp.Or(v.MemoryGiB, 12)
	v.DiskGiB = cmp.Or(v.DiskGiB, 40)
	v.Hours = cmp.Or(v.Hours, 4)
}

// check is whether v's files are absolute paths, each pinned by a
// SHA-256, and its sizes in their bounds.
func (v VMConfig) check() error {
	for _, p := range [][2]string{{v.Kernel, v.KernelSHA256}, {v.Initrd, v.InitrdSHA256}, {v.Root, v.RootSHA256}} {
		if !filepath.IsAbs(p[0]) || !hexSum.MatchString(p[1]) {
			return fmt.Errorf("[base.vm]'s kernel, initrd and root are absolute paths, each with its SHA-256: %q %q", p[0], p[1])
		}
	}
	for _, p := range []string{v.QEMU, v.Passt, v.Skopeo, v.Bwrap} {
		if !filepath.IsAbs(p) {
			return fmt.Errorf("[base.vm]'s qemu, passt, skopeo and bwrap are absolute paths: %q", p)
		}
	}
	if ip := net.ParseIP(v.DNS); v.DNS != "" && (ip == nil || ip.IsLoopback() || ip.IsUnspecified()) {
		return fmt.Errorf("[base.vm]'s dns is a resolver's IP address, not the host's loopback: %q", v.DNS)
	}
	if v.CPUs < 1 || v.CPUs > 256 || v.MemoryGiB < 4 || v.MemoryGiB > 1024 || v.DiskGiB < 40 || v.DiskGiB > 4096 || v.Hours < 1 || v.Hours > 12 {
		return fmt.Errorf("[base.vm]: cpus 1 to 256, memory_gib 4 to 1024, disk_gib 40 to 4096 and hours 1 to 12, not %d, %d, %d and %d", v.CPUs, v.MemoryGiB, v.DiskGiB, v.Hours)
	}
	return nil
}

// defaultSnapshotDays is how old a base's snapshot may be by default:
// two months, against Ubuntu's archive, which changes daily.
const defaultSnapshotDays = 60

// workflowFile is a workflow's file name in .github/workflows.
var workflowFile = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}\.ya?ml$`)

// within is whether path is dir or in it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// credential is where the key file path is read from: systemd's copy in
// creds, by the file's name, or the file itself when creds is "".
func credential(path, creds string) string {
	if creds == "" {
		return path
	}
	return filepath.Join(creds, filepath.Base(path))
}

// check is whether c holds everything the co-signer needs, each in its
// form.
func (c Config) check() error {
	switch {
	case !repoName.MatchString(c.Repo) || !repoName.MatchString(c.Tap):
		return fmt.Errorf("repo and tap must each be owner/name: %q, %q", c.Repo, c.Tap)
	case owner(c.Repo) != owner(c.Tap):
		return fmt.Errorf("the tap %s isn't under %s, the owner the app's installation is on", c.Tap, owner(c.Repo))
	case !filepath.IsAbs(c.StateDir) || !filepath.IsAbs(c.BuildDir) || !filepath.IsAbs(c.Devvm.Checkout):
		return errors.New("state_dir, build_dir and devvm's checkout must be absolute paths")
	case within(c.BuildDir, c.StateDir) || within(c.StateDir, c.BuildDir):
		return fmt.Errorf("build_dir %s and state_dir %s must be apart, neither in the other, so a build can't reach the state", c.BuildDir, c.StateDir)
	case !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(c.Devvm.Commit):
		return fmt.Errorf("devvm's commit must be a full SHA-1: %q", c.Devvm.Commit)
	case len(c.TagSigners) == 0:
		return errors.New("no tag_signers: the release tags' SSH public keys")
	case c.Runtime != "" && c.Runtime != "podman" && c.Runtime != "docker":
		return fmt.Errorf("runtime is podman or docker, not %q", c.Runtime)
	case c.App.ID == "" || c.App.Installation <= 0 || !filepath.IsAbs(c.App.PrivateKey):
		return errors.New("app needs its id, its installation and its private_key's absolute path")
	case !workflowFile.MatchString(c.ReleaseWorkflow) || c.Base != nil && !workflowFile.MatchString(c.Base.Workflow):
		return errors.New("release_workflow and [base]'s workflow are each a workflow file's name, such as release.yml")
	case c.Base != nil && (c.Base.MaxSnapshotDays < 1 || c.Base.MaxSnapshotDays > 365):
		return fmt.Errorf("[base]'s max_snapshot_days is from 1 to 365, not %d", c.Base.MaxSnapshotDays)
	case len(c.Notify) > 0 && !filepath.IsAbs(c.Notify[0]):
		return fmt.Errorf("notify's program must be an absolute path: %q", c.Notify[0])
	case c.Base != nil && (!repoName.MatchString(c.Base.Repo) || owner(c.Base.Repo) != owner(c.Repo) || c.Base.Repo == c.Repo || c.Base.Repo == c.Tap):
		return fmt.Errorf("[base]'s repo is a repository of its own under %s, the owner the app's installation is on: %q", owner(c.Repo), c.Base.Repo)
	case c.Base != nil && c.Base.VM != nil:
		if err := c.Base.VM.check(); err != nil {
			return err
		}
	}
	for _, u := range []string{c.GitURL, c.API, c.Uploads} {
		if !strings.HasPrefix(u, "https://") {
			return fmt.Errorf("%q isn't https", u)
		}
	}
	return nil
}

func owner(repo string) string { o, _, _ := strings.Cut(repo, "/"); return o }

// readKind reads kind's keys from c: the three roles' public keys, the
// co-signer's secret key, whose public half must be the cosign role's,
// and the old key, if any.
func readKind(kind minisign.Kind, c KindConfig, creds string) (Kind, error) {
	if len(c.Keys) == 0 {
		return Kind{}, fmt.Errorf("no %s keys: the co-signer checks with all three, CI's, its own and the recovery key's, so make them first (docs/content/docs/contributing/github-setup.md, step 1)", kind)
	}
	pub := map[minisign.Role]string{}
	for r, k := range c.Keys {
		pub[minisign.Role(r)] = k
	}
	keys, err := minisign.NewKeys(kind, pub)
	if err != nil {
		return Kind{}, err
	}
	if !filepath.IsAbs(c.SecretKey) {
		return Kind{}, fmt.Errorf("the %s secret_key must be an absolute path: %q", kind, c.SecretKey)
	}
	data, err := readFile(credential(c.SecretKey, creds), maxKeyFile, forbidden(creds))
	if err != nil {
		return Kind{}, err
	}
	secret, err := minisign.ParseSecretKey(data)
	if err != nil {
		return Kind{}, fmt.Errorf("%s: %w", c.SecretKey, err)
	}
	own, err := minisign.ParsePublicKey(c.Keys[string(minisign.Cosign)])
	if err != nil {
		return Kind{}, err
	}
	if p := secret.Public(); p.ID != own.ID || !slices.Equal(p.Key, own.Key) {
		return Kind{}, fmt.Errorf("%s isn't the %s cosign key's secret half", c.SecretKey, kind)
	}
	k := Kind{Keys: keys, Secret: secret}
	if c.LegacyKey != "" {
		old, err := minisign.ParsePublicKey(c.LegacyKey)
		if err != nil {
			return Kind{}, fmt.Errorf("the old release key: %w", err)
		}
		k.Legacy = &old
	}
	return k, nil
}

// The modes a key file may not have, as anyone else who can read it could
// sign or call GitHub as the co-signer: its owner's alone, 0600 or 0400,
// or as systemd's system manager loads a credential, root's, 0440, with
// an ACL for the service's user, in a folder that only the service sees,
// not readable by others.
const (
	keyModes        os.FileMode = 0o077
	credentialModes os.FileMode = 0o007
)

// forbidden is the modes the key files in creds (systemd's credentials
// folder, "" for none) may not have.
func forbidden(creds string) os.FileMode {
	if creds == "" {
		return keyModes
	}
	return credentialModes
}

// readFile reads path, a regular file, up to maxBytes, refusing one with
// any of the modes forbid.
func readFile(path string, maxBytes int64, forbid os.FileMode) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the co-signer's own config names it
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s isn't a regular file", path)
	}
	if fi.Mode().Perm()&forbid != 0 {
		return nil, fmt.Errorf("%s has mode %04o: a key file must be readable by its owner alone (chmod 600 %s)", path, fi.Mode().Perm(), path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s is over %d bytes", path, maxBytes)
	}
	return data, nil
}
