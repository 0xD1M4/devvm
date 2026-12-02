package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/devvmhq/devvm/internal/stubtest/stubstate"
)

// mise stands in for the host's mise (DEVVM_HOST_MISE). It logs every
// call to $STUB_LOG, when that's set. mise lock writes $MISE_STUB_LOCK as
// ./mise.lock, or $MISE_STUB_OLDER_LOCK for a mise.toml listing versions
// (the step back's), whose mise.toml it copies to $MISE_STUB_OLDER_CONFIG
// when that's set; with MISE_STUB_FAIL set, it fails like mise
// offline, or, set to untrusted, like mise refusing a server's
// certificate, which it logs to $MISE_LOG_FILE too, or, set to 404, like
// mise when node's newest version has no musl download yet (lockMissing),
// and when one of the step back's versions has none either, so only a
// step back's lock of one version writes its lock. mise lock copies the
// bundles $MISE_EXTRA_CA_CERTS and $SSL_CERT_FILE name, when they're set,
// to $STUB_DIR/mise-ca.pem and $STUB_DIR/mise-roots.pem. mise ls-remote
// prints $MISE_STUB_VERSIONS, one a line. Anything else succeeds.
func mise(c *call) int {
	c.log()
	switch c.arg(0) {
	case "ls-remote":
		c.print(strings.Join(strings.Fields(c.getenv("MISE_STUB_VERSIONS")), "\n") + "\n")
		return 0
	case "lock":
	default:
		return 0
	}
	for name, to := range map[string]string{"MISE_EXTRA_CA_CERTS": "mise-ca.pem", "SSL_CERT_FILE": "mise-roots.pem"} {
		if f := c.getenv(name); f != "" {
			b, err := readFile(f)
			if err == nil {
				err = c.put(to, b)
			}
			if err != nil {
				return c.status(err)
			}
		}
	}
	config, err := readFile("mise.toml")
	older := err == nil && bytes.Contains(config, []byte("= ["))
	switch c.getenv("MISE_STUB_FAIL") {
	case "":
	case "untrusted":
		line := "mise WARN  Remote versions cannot be fetched for pnpm/pnpm: error sending request: client error (Connect): invalid peer certificate: UnknownIssuer"
		c.say(line)
		c.logLine(c.getenv("MISE_LOG_FILE"), line)
		return 1
	case "404":
		if !older {
			return c.lockMissing()
		}
		if bytes.Contains(config, []byte(`","`)) {
			return c.notFound()
		}
	default:
		c.say("mise ERROR failed to fetch versions: offline")
		return 1
	}
	lock := c.getenv("MISE_STUB_LOCK")
	if older {
		lock = c.getenv("MISE_STUB_OLDER_LOCK")
		if keep := c.getenv("MISE_STUB_OLDER_CONFIG"); keep != "" {
			if err := writeFile(keep, config); err != nil {
				return c.status(err)
			}
		}
	}
	b, err := readFile(lock)
	if err != nil {
		return c.status(err)
	}
	return c.status(writeFile("mise.lock", b))
}

// lockMissing is mise lock (--platform first) when node's newest version
// has no musl download yet: a lock that takes in node on a musl platform
// fails whole, as mise's does on a 404, which it logs to $MISE_LOG_FILE
// too, and a lock of the tools it names adds their entries from
// $MISE_STUB_LOCK, with only the platforms --platform names, to
// ./mise.lock, keeping the other tools' and the platforms already there,
// as mise 2026.11.14 does. A lock naming $MISE_STUB_OFFLINE_TOOL fails
// like mise offline.
func (c *call) lockMissing() int {
	platforms := strings.Split(c.after("--platform"), ",")
	tools := c.args[min(3, len(c.args)):]
	if off := c.getenv("MISE_STUB_OFFLINE_TOOL"); off != "" && slices.Contains(tools, off) {
		c.say("mise ERROR failed to fetch versions: offline")
		return 1
	}
	musl := slices.ContainsFunc(platforms, func(p string) bool { return strings.HasSuffix(p, "-musl") })
	if musl && (len(tools) == 0 || slices.Contains(tools, "node")) {
		return c.notFound()
	}
	var from, to map[string]any
	if _, err := toml.DecodeFile(c.getenv("MISE_STUB_LOCK"), &from); err != nil {
		return c.status(err)
	}
	if _, err := toml.DecodeFile("mise.lock", &to); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return c.status(err)
	}
	if to == nil {
		to = map[string]any{"lockfile_version": from["lockfile_version"]}
	}
	have, _ := to["tools"].(map[string]any)
	if have == nil {
		have = map[string]any{}
		to["tools"] = have
	}
	all, _ := from["tools"].(map[string]any)
	for _, tool := range tools {
		es, _ := all[tool].([]map[string]any)
		if len(es) == 0 {
			return c.status(errors.New("no " + tool + " in $MISE_STUB_LOCK"))
		}
		e := map[string]any{}
		if old, ok := have[tool].([]map[string]any); ok {
			e = old[0]
		}
		for k, v := range es[0] {
			if p, ok := strings.CutPrefix(k, "platforms."); !ok || slices.Contains(platforms, p) {
				e[k] = v
			}
		}
		have[tool] = []map[string]any{e}
	}
	var out bytes.Buffer
	if err := toml.NewEncoder(&out).Encode(to); err != nil {
		return c.status(err)
	}
	return c.status(writeFile("mise.lock", out.Bytes()))
}

// notFound fails as mise does on a download that isn't there, a 404,
// which it logs to $MISE_LOG_FILE too.
func (c *call) notFound() int {
	line := "mise ERROR HTTP status client error (404 Not Found) for url (https://unofficial-builds.nodejs.org/download/release/v24.21.0.1/node-v24.21.0.1-linux-arm64-musl.tar.gz)"
	c.say(line)
	c.logLine(c.getenv("MISE_LOG_FILE"), line)
	return 1
}

// open stands in for macOS's open: it never opens anything. It logs
// every call to $STUB_LOG, and fails with $STUB_DIR/open-fails.
func open(c *call) int {
	c.log()
	if c.on("open-fails") {
		return 1
	}
	return 0
}

// editor stands in for VS Code's code command and the Cursor editor's
// cursor command: never the real editor. It logs every call to $STUB_LOG,
// and the SSH agent it was given ($SSH_AUTH_SOCK, or "unset") to
// $STUB_DIR/<command>-agent.
func editor(c *call) int {
	c.log()
	return c.status(c.put(c.name+"-agent", []byte(c.agent()+"\n")))
}

// qemuImg stands in for qemu-img. It logs every call to $STUB_LOG. info
// says the disk's format, as JSON: raw for a file that's there without
// qcow2's magic (a slim base's disk, which the limactl stub copies),
// else qcow2, backed by the file named in $STUB_DIR/backing-<instance>
// (the disk's folder's name), if any, else by the one its own bytes name
// after the magic; create makes the file, qcow2's magic and the backing
// file it names (-b), as qemu-img's header would, so a copy the limactl
// stub imports keeps it, and when that file is an instance's disk,
// records the backing file as that instance's too.
func qemuImg(c *call) int {
	c.log()
	switch c.arg(0) {
	case "info":
		format, backing := "qcow2", ""
		if b, err := readFile(c.last()); err == nil {
			if after, ok := strings.CutPrefix(string(b), qcow2Magic); ok {
				backing = after
			} else {
				format = "raw"
			}
		}
		if b, ok := c.text("backing-" + filepath.Base(filepath.Dir(c.last()))); ok {
			backing = b
		}
		info := `{"format":"` + format + `"}`
		if backing != "" {
			info = `{"format":"` + format + `","backing-filename":"` + backing + `"}`
		}
		c.print(info + "\n")
	case "create":
		var backing string
		if i := slices.Index(c.args, "-b"); i >= 0 && i+1 < len(c.args) {
			backing = c.args[i+1]
		}
		if backing != "" && filepath.Base(c.last()) == "disk" {
			if err := c.put("backing-"+filepath.Base(filepath.Dir(c.last())), []byte(backing)); err != nil {
				return c.status(err)
			}
		}
		return c.status(writeFile(c.last(), []byte(qcow2Magic+backing)))
	}
	return 0
}

// qcow2Magic starts a qcow2 file.
const qcow2Magic = "QFI\xfb"

// swVers stands in for macOS's sw_vers: -productVersion prints
// $STUB_SW_VERS when that's set. Anything else runs the real sw_vers.
func swVers(c *call) int {
	if v := c.getenv("STUB_SW_VERS"); c.arg(0) == "-productVersion" && v != "" {
		c.print(v + "\n")
		return 0
	}
	return c.real([]string{"/usr/bin"}, "sw_vers")
}

// uname stands in for uname: -s prints $STUB_UNAME_S and -m prints
// $STUB_UNAME_M, when they're set. Anything else runs the real uname.
func uname(c *call) int {
	v := map[string]string{"-s": c.getenv("STUB_UNAME_S"), "-m": c.getenv("STUB_UNAME_M")}[c.arg(0)]
	if v != "" {
		c.print(v + "\n")
		return 0
	}
	return c.real([]string{"/usr/bin", "/bin"}, "uname")
}

// real runs the real command name, from the first of dirs that has it.
func (c *call) real(dirs []string, name string) int {
	for _, d := range dirs {
		p := filepath.Join(d, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode()&0o111 != 0 {
			return c.replace(append([]string{p}, c.args...), nil)
		}
	}
	c.say(name + ": not found")
	return 127
}

// tmutil stands in for macOS's tmutil, so tests never change the real
// Time Machine settings: isexcluded PATH says "[Excluded]" for a folder
// the state leaves out, else "[Included]"; addexclusion PATH logs the
// call to $STUB_LOG and leaves PATH out.
func tmutil(c *call) int {
	switch c.arg(0) {
	case "isexcluded":
		st, err := c.state()
		if err != nil {
			return c.status(err)
		}
		mark := "[Included]"
		if slices.Contains(st.Excluded, c.arg(1)) {
			mark = "[Excluded]"
		}
		c.print(mark + "    " + c.arg(1) + "\n")
	case "addexclusion":
		c.log()
		return c.status(c.update(func(st *stubstate.State) error {
			st.Excluded = append(st.Excluded, c.arg(1))
			return nil
		}))
	}
	return 0
}
