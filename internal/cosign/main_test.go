package cosign

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// withCheckout is configFiles with a real devvm checkout at its pinned
// commit, which devvm-cosign check reads, and more's change.
func withCheckout(t *testing.T, more func(string) string) (string, string) {
	t.Helper()
	checkout, _, pinned := buildRepos(t, newTagKey(t))
	return configFiles(t, func(s string) string {
		s = regexp.MustCompile(`checkout = ".*"`).ReplaceAllString(s, `checkout = "`+checkout+`"`)
		s = strings.Replace(s, strings.Repeat("a", 40), pinned, 1)
		if more != nil {
			s = more(s)
		}
		return s
	})
}

// devvm-cosign's command line: a usage error exits 2, help 0, and a
// failure 1, saying why.
func TestCommandLine(t *testing.T) {
	path, dir := withCheckout(t, nil)
	for name, tc := range map[string]struct {
		args []string
		code int
		want string
	}{
		"help":           {[]string{"-h"}, 0, "devvm-cosign [-config FILE] run"},
		"another flag":   {[]string{"-x"}, 2, ""},
		"no such":        {[]string{"-config", path, "sign"}, 2, "not a command: sign"},
		"two commands":   {[]string{"-config", path, "run", "init"}, 2, "] init"},
		"retry, no tag":  {[]string{"-config", path, "retry"}, 2, "not a command: retry"},
		"ack, two tags":  {[]string{"-config", path, "ack", "v1.0.0", "v1.0.1"}, 2, "not a command"},
		"no config":      {[]string{"-config", "/nowhere/config.toml", "check"}, 1, "nowhere"},
		"run, no state":  {[]string{"-config", path}, 1, "devvm-cosign init"},
		"retry, none":    {[]string{"-config", path, "retry", "v1.0.0"}, 1, "devvm-cosign init"},
		"check":          {[]string{"-config", path, "check"}, 0, "checks out"},
		"releases":       {[]string{"-config", path, "releases"}, 1, "devvm-cosign init"},
		"withdraw":       {[]string{"-config", path, "withdraw", "0123456789ab"}, 1, "devvm-cosign init"},
		"withdraw, none": {[]string{"-config", path, "withdraw"}, 2, "not a command: withdraw"},
		"release-now":    {[]string{"-config", path, "release-now", "0.3.0"}, 1, "devvm-cosign init"},
		"a missing repo": {[]string{"-config", path + "x", "init"}, 1, ""},
	} {
		var log bytes.Buffer
		if code := Main(t.Context(), tc.args, Env{}, &log); code != tc.code || !strings.Contains(log.String(), tc.want) {
			t.Errorf("%s: %d, want %d with %q\n%s", name, code, tc.code, tc.want, log.String())
		}
	}
	// Under its unit, check reads the keys from systemd's credentials.
	creds := t.TempDir()
	for _, name := range []string{"release.key", "base.key", "app.pem"} {
		if err := os.Rename(filepath.Join(dir, name), filepath.Join(creds, name)); err != nil {
			t.Fatal(err)
		}
	}
	var log bytes.Buffer
	if code := Main(t.Context(), []string{"-config", path, "check"}, Env{Credentials: creds}, &log); code != 0 {
		t.Errorf("check from the credentials: %d\n%s", code, log.String())
	}
	// retry and ack read no key file: the co-signer's user runs them, and
	// can't read the keys, which are root's.
	if err := (Store{Path: filepath.Join(dir, "state.json")}).Save(newState("0.2.0", 0)); err != nil {
		t.Fatal(err)
	}
	log.Reset()
	if code := Main(t.Context(), []string{"-config", path, "ack", "v0.3.0"}, Env{}, &log); code != 1 || !strings.Contains(log.String(), "no alert") {
		t.Errorf("ack with no key files: %d\n%s", code, log.String())
	}
}

// A run that fails records what failed; devvm-cosign failed, which the
// units' OnFailure= runs for any failure, killed or not, runs the
// config's notify command with it on its stdin and an environment of its
// own, none of the co-signer's, even once its own context is over.
func TestNotify(t *testing.T) {
	out := t.TempDir()
	script := filepath.Join(t.TempDir(), "notify")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat > '"+out+"/stdin'\nenv > '"+out+"/env'\necho notified\n"), 0o700); err != nil { //nolint:gosec // a test's script
		t.Fatal(err)
	}
	path, dir := configFiles(t, func(s string) string { return "notify = [\"" + script + "\"]\n" + s })
	t.Setenv("DEVVM_COSIGN_SECRET", "x")
	var log bytes.Buffer
	if code := Main(t.Context(), []string{"-config", path, "run"}, Env{}, &log); code != 1 || strings.Contains(log.String(), "notified") {
		t.Fatalf("run: %d\n%s", code, log.String())
	}
	if last, err := os.ReadFile(filepath.Join(dir, lastFailure("run"))); err != nil || !strings.Contains(string(last), "devvm-cosign init") { //nolint:gosec // the test's own file
		t.Errorf("the last failure: %q %v", last, err)
	}
	// A releases-only run records its own, and leaves run's.
	if code := Main(t.Context(), []string{"-config", path, "releases"}, Env{}, &log); code != 1 {
		t.Fatalf("releases: %d\n%s", code, log.String())
	}
	if _, err := os.Stat(filepath.Join(dir, lastFailure("releases"))); err != nil {
		t.Errorf("releases' failure: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	log.Reset()
	if code := Main(ctx, []string{"-config", path, "failed"}, Env{}, &log); code != 0 || !strings.Contains(log.String(), "notified") {
		t.Fatalf("failed: %d\n%s", code, log.String())
	}
	stdin, _ := os.ReadFile(filepath.Join(out, "stdin")) //nolint:gosec // the test's own file
	env, _ := os.ReadFile(filepath.Join(out, "env"))     //nolint:gosec // the test's own file
	if !strings.Contains(string(stdin), "journalctl") || !strings.Contains(string(stdin), "devvm-cosign init") ||
		strings.Contains(string(env), "DEVVM_COSIGN_SECRET") || !strings.Contains(string(env), "DEVVM_COSIGN_EVENT=failed") {
		t.Errorf("notify's stdin %q, env %q", stdin, env)
	}
	// A notify that fails fails devvm-cosign failed, which the journal shows.
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 3\n"), 0o700); err != nil { //nolint:gosec // a test's script
		t.Fatal(err)
	}
	log.Reset()
	if code := Main(t.Context(), []string{"-config", path, "failed"}, Env{}, &log); code != 1 || !strings.Contains(log.String(), "notify") {
		t.Errorf("a failing notify: %d\n%s", code, log.String())
	}
	// With no notify command, there's nothing to tell.
	plain, _ := configFiles(t, nil)
	if code := Main(t.Context(), []string{"-config", plain, "failed"}, Env{}, io.Discard); code != 0 {
		t.Errorf("failed with no notify: %d", code)
	}
}
