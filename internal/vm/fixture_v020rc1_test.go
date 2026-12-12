package vm

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/devvmhq/devvm/internal/agentlogin"
	"github.com/devvmhq/devvm/internal/gitprotect"
	"github.com/devvmhq/devvm/internal/netpolicy"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/ports"
	"github.com/devvmhq/devvm/internal/secrets"
	"github.com/devvmhq/devvm/internal/settings"
	"github.com/devvmhq/devvm/internal/sshagent"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/tools"
)

// v020rc1Fixture is devvm 0.2.0-rc.1's state (testdata/v0.2.0-rc.1, see
// its README): four VMs of state version 1, layout version 1, web the one
// clone, and every agent 0.2.0-rc.1 knows in its store.
func v020rc1Fixture() stateFixture {
	return stateFixture{
		release: "0.2.0-rc.1", vms: []string{"app", "db", "web", "scratch"}, stateVersion: 1, layout: "1\n",
		clones: []string{"web"}, checkVMs: checkV020rc1VMs, checkDefaults: checkV020rc1Defaults, checkAgents: checkV020rc1Agents,
	}
}

// checkV020rc1VMs checks what each VM 0.2.0-rc.1 made reads as today.
func checkV020rc1VMs(t *testing.T, goos string, vms map[string]*state.VM) {
	t.Helper()
	checkV020rc1App(t, vms["app"], vms["db"])
	checkV020rc1Others(t, goos, vms)
}

// checkV020rc1App checks app: node, Claude Code, Codex and Cursor's CLI,
// allowlist with transparent mode off and a rule by method, two ports,
// github's secret and stripe, a secret of the user's own, a link to db
// and the group backend.
func checkV020rc1App(t *testing.T, app, db *state.VM) {
	t.Helper()
	n, err := netpolicy.Of(app)
	if tier := netpolicy.TierOf(app); err != nil || tier != netpolicy.TierAllowlist || n.Transparent != "off" ||
		n.Made.ProxyKey.Empty() || n.Made.Check != netpolicy.CheckOK {
		t.Errorf("app's net: %q, %+v, %v", tier, n, err)
	}
	if p, _ := ports.Of(app); p.Forward != "3000,8080" || p.Host.SSH == 0 || p.Host.Proxy == 0 {
		t.Errorf("app's ports: %+v", p)
	}
	if s, _ := secrets.Of(app); !slices.Equal(s.Names, []string{"github", "stripe"}) || len(s.Yours) != 1 ||
		s.Yours[0].Name != "stripe" || s.Yours[0].ID == "" {
		t.Errorf("app's secrets: %+v", s)
	}
	if tl, _ := tools.Of(app); !slices.Equal(tl.Names, []string{"node", "claude", "codex", "cursor"}) || len(tl.Made.Files) != 6 {
		t.Errorf("app's tools: %+v", tl)
	}
	links, err := ReadLinks(app)
	if err != nil || len(links) != 1 || links[0].Name != "db" || links[0].Port != 5432 || links[0].Target != db.Name() ||
		links[0].TargetID != db.ID || !links[0].Addr.IsValid() {
		t.Errorf("app's links: %+v, %v", links, err)
	}
	if l := linksOf(app); l.Group != "backend" {
		t.Errorf("app's group: %+v", l)
	}
	if l := linksOf(db); l.Group != "backend" || l.Publish != "5432" {
		t.Errorf("db's links: %+v", l)
	}
	if g, err := gitprotect.Of(app); err != nil || !g.Made.Protected || g.Made.GitID == "" {
		t.Errorf("app's git: %+v, %v", g, err)
	}
}

// checkV020rc1Others checks web (--clone, open, go, Claude Code, opencode
// and pi) and scratch (no network, .git protection off, devvm's own SSH
// agent), every VM's size, config.toml's, and its project folder's cache
// mode, none on Linux, which 0.2.0-rc.1 chose for every VM there, and none
// chosen on a Mac. On a Mac each folder's volume is recorded, bound to the
// folder.
func checkV020rc1Others(t *testing.T, goos string, vms map[string]*state.VM) {
	t.Helper()
	web, scratch := vms["web"], vms["scratch"]
	if c := sectionOf[cloneInVM](web, cloneSection); !c.On || c.Made.Remote != "devvm" || !c.Made.Seeded {
		t.Errorf("web's clone: %+v", c)
	}
	if tier := netpolicy.TierOf(web); tier != netpolicy.TierOpen {
		t.Errorf("web's tier: %q", tier)
	}
	if tl, _ := tools.Of(web); !slices.Equal(tl.Names, []string{"go", "claude", "opencode", "pi"}) {
		t.Errorf("web's tools: %+v", tl)
	}
	if g, _ := gitprotect.Of(scratch); g.Mode != gitprotect.Off {
		t.Errorf("scratch's git: %+v", g)
	}
	if tier := netpolicy.TierOf(scratch); tier != netpolicy.TierNone {
		t.Errorf("scratch's tier: %q", tier)
	}
	if a, _ := sshagent.Of(scratch); sshagent.Mode(scratch) != sshagent.Devvm || a.Made.Started == "" {
		t.Errorf("scratch's ssh agent: %+v", a)
	}
	wantCache := ""
	if goos == "linux" {
		wantCache = "none"
	}
	for slug, st := range vms {
		if s := sectionOf[Size](st, sizeSection); s != (Size{CPUs: "4", Memory: "8"}) {
			t.Errorf("%s's size: %+v", slug, s)
		}
		if m, err := readMount(st); err != nil || cacheOf(st) != wantCache {
			t.Errorf("%s's mount: %+v, %v; want the cache mode %q", slug, m, err, wantCache)
		}
		if vol := platform.RecordedVolume(st.Folder(), st.FolderVolume()); goos == "darwin" && vol == "" {
			t.Errorf("%s's folder volume %q, of the folder %q: none bound to it", slug, st.FolderVolume(), st.Folder())
		}
	}
}

// checkV020rc1Defaults checks 0.2.0-rc.1's defaults as it saved them:
// settings.json's tier, ports, agents, layers and features, config.toml's
// size and retention.
func checkV020rc1Defaults(t *testing.T, def settings.Defaults) {
	t.Helper()
	saved := func(v settings.Value, want string, from settings.Source) {
		t.Helper()
		if v.Value != want || v.Source != from {
			t.Errorf("%+v, want %q from %s", v, want, from)
		}
	}
	saved(def.Network, "allowlist", settings.FromSettings)
	saved(def.Ports, "3000,5173", settings.FromSettings)
	saved(def.CPUs, "4", settings.FromConfig)
	saved(def.Memory, "8", settings.FromConfig)
	if !slices.Equal(def.Agents.Names, []string{"claude", "codex", "opencode"}) || !def.Agents.Chosen ||
		len(def.Layers.Names) != 0 || !def.Layers.Chosen || len(def.Features.Names) != 0 || !def.Features.Chosen {
		t.Errorf("agents %+v, layers %+v, features %+v", def.Agents, def.Layers, def.Features)
	}
	if def.Retention.ExportsCount != 20 || def.Retention.Sources[settings.RetainHistoryCount] != settings.FromConfig {
		t.Errorf("retention %+v", def.Retention)
	}
}

// checkV020rc1Agents checks 0.2.0-rc.1's agent store: every agent's
// settings it imported are where a VM reads them, and the logins are where
// devvm reads them.
func checkV020rc1Agents(t *testing.T, d paths.Dirs) {
	t.Helper()
	// app's tools and web's.
	dirs, comma := agentMounts(d, append([]string{"node", "claude", "codex", "cursor"}, "go", "opencode", "pi"))
	if want := []string{filepath.Join(d.AgentSettings("claude"), ".claude", "skills")}; !slices.Equal(dirs, want) || comma != nil {
		t.Errorf("mounts %q (comma %q), want %q", dirs, comma, want)
	}
	for _, f := range []string{
		filepath.Join(d.AgentSettings("claude"), ".claude", "settings.json"),
		filepath.Join(d.AgentSettings("codex"), ".codex", "config.toml"),
		filepath.Join(d.AgentSettings("opencode"), ".config", "opencode", "opencode.json"),
		filepath.Join(d.AgentSettings("pi"), ".pi", "agent", "settings.json"),
		filepath.Join(d.AgentSettings("cursor"), ".cursor", "cli-config.json"),
	} {
		if _, err := os.Stat(f); err != nil {
			t.Error(err)
		}
	}
	checkV020rc1Logins(t, d)
}

// checkV020rc1Logins: 0.2.0-rc.1's login files give the proxy their keys,
// and reading them, for a lookup, a VM's copy or its bindings, leaves each
// file's bytes as the release wrote them.
func checkV020rc1Logins(t *testing.T, d paths.Dirs) {
	t.Helper()
	// Each login 0.2.0-rc.1's store has, and a key the proxy gets from it,
	// but Claude Code's, whose fake account has none.
	keys := map[string][2]string{
		"claude":   {},
		"codex":    {"codex-key", "sk-testfake-codex"},
		"opencode": {"opencode-openrouter", "testfake-opencode-v020rc1"},
		"pi":       {"pi-anthropic", "testfake-pi-v020rc1"},
		"cursor":   {"cursor", "testfake-cursor-v020rc1"},
	}
	kinds := slices.Sorted(maps.Keys(keys))
	before := map[string][]byte{}
	for _, kind := range kinds {
		b, err := os.ReadFile(secrets.LoginFile(d, kind))
		if err != nil {
			t.Fatal(err)
		}
		before[kind] = b
	}
	for kind, key := range keys {
		if key[0] == "" {
			continue
		}
		f := agentlogin.File{Kind: kind, Path: secrets.LoginFile(d, kind), Salt: "0123456789abcdef"}
		if v, err := f.Get(t.Context(), key[0]); v.Reveal() != key[1] || err != nil {
			t.Errorf("%s: %s = %q, %v", kind, key[0], v.Reveal(), err)
		}
	}
	for _, kind := range kinds {
		f := agentlogin.File{Kind: kind, Path: secrets.LoginFile(d, kind), Salt: "0123456789abcdef"}
		if _, err := f.VMCopy(); err != nil {
			t.Errorf("%s: VMCopy: %v", kind, err)
		}
		if _, err := f.Bindings(); err != nil {
			t.Errorf("%s: Bindings: %v", kind, err)
		}
		if after, _ := os.ReadFile(f.Path); string(after) != string(before[kind]) {
			t.Errorf("%s's login file changed:\n%s\nthe release wrote\n%s", kind, after, before[kind])
		}
	}
}
