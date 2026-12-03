package cosign

import (
	"os"
	"strings"
	"testing"
)

// The timers start a run and a releases-only run, each hourly: the
// first stays active while a base builds, so the second publishes
// releases then; install.sh installs both.
func TestTimers(t *testing.T) {
	for file, unit := range map[string]string{"devvm-cosign.timer": "devvm-cosign@run.service", "devvm-cosign-releases.timer": "devvm-cosign@releases.service"} {
		data, err := os.ReadFile("../../packaging/cosign/" + file) //nolint:gosec // the repo's own unit
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "\nUnit="+unit+"\n") || !strings.Contains(string(data), "\nOnCalendar=") {
			t.Errorf("%s doesn't start %s on a calendar", file, unit)
		}
	}
	install, err := os.ReadFile("../../packaging/cosign/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(install), "devvm-cosign-releases.timer") {
		t.Error("install.sh doesn't install the releases timer")
	}
}

// The podman service starts with nothing of the last run's: the user's
// podman files in /dev/shm, which no folder it empties holds and which
// outlive it, its lock's among them, go first, before podman reads them.
func TestPodmanUnitStartsClean(t *testing.T) {
	data, err := os.ReadFile("../../packaging/cosign/devvm-cosign-podman.service")
	if err != nil {
		t.Fatal(err)
	}
	var pre []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if cmd, ok := strings.CutPrefix(line, "ExecStartPre="); ok {
			pre = append(pre, cmd)
		}
	}
	want := "/usr/bin/find /dev/shm -maxdepth 1 -user devvm-cosign -name libpod* -delete"
	if len(pre) == 0 || pre[0] != want {
		t.Errorf("the podman unit's first ExecStartPre is %q, want %q", pre, want)
	}
}
