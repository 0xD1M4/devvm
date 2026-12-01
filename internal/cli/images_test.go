package cli

import (
	"testing"

	"github.com/devvmhq/devvm/internal/build"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/tools"
	"github.com/devvmhq/devvm/internal/ui"
	"github.com/devvmhq/devvm/internal/vm"
)

// devvm images --json gives each image its record's layout, legacy for a
// record without one, and an unfinished build, which has no record, none.
func TestImagesJSONLayout(t *testing.T) {
	out := imagesJSON([]vm.ListedImage{
		{Listed: build.Listed{Image: build.Image{Key: "a", Name: "base"}}},
		{Listed: build.Listed{Image: build.Image{Key: "b", Name: "base", Layout: state.SlimLayout}}},
		{Listed: build.Listed{Image: build.Image{Key: "c"}, State: build.StateUnfinished}},
	}, nil, nixCacheJSON{})
	got := map[string]string{}
	for _, j := range out.Images {
		got[j.Key] = j.Layout
	}
	if got["a"] != "legacy" || got["b"] != "slim" || got["c"] != "" {
		t.Errorf("layouts %v", got)
	}
}

// The tool table: each build's C library, as its record says, and - for
// what a row lacks, a tool that isn't built included.
func TestWriteImagesTools(t *testing.T) {
	ts := []tools.Listed{
		{
			Name: "node", Tool: "node", Version: "24.22.2", File: "a", Built: true, Size: 4096, VMs: 1, State: tools.StateCurrent,
			Backend: "lima", Target: tools.Target{Libc: "gnu"}, Targeted: true,
		},
		{Name: "node", Tool: "node", Version: "24.22.2", File: "b", Built: true, Size: 4096, State: tools.StateCurrent},
		{Name: "go", Tool: "go", Version: "1.27.2", State: tools.StateNotBuilt},
	}
	got, colored := tables(t, func(tab *ui.Table) error { return writeImages(tab, nil, ts) })
	want := "IMAGE  FROM  DIGEST  KEY  STATE  SIZE\n\n" +
		"NAME  TOOL  VERSION  LIBC  SIZE  VMS  STATE\n" +
		"node  node  24.22.2  gnu   4.0K  1    current\n" +
		"node  node  24.22.2  -     4.0K  0    current\n" +
		"go    go    1.27.2   -     -     -    not built\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	wantCodes(t, colored, "\033[32mcurrent\033[0m", "\033[33mnot built\033[0m")
}

func TestHumanSize(t *testing.T) {
	for n, want := range map[int64]string{
		0:               "0B",
		1023:            "1023B",
		4096:            "4.0K",
		10 << 20:        "10M",
		2254857830:      "2.1G",
		1 << 40:         "1.0T",
		1<<30 - 1<<20/2: "1.0G",
		10433331:        "9.9M",
		10438000:        "10M",
	} {
		if got := humanSize(n); got != want {
			t.Errorf("humanSize(%d) = %q, want %q", n, got, want)
		}
	}
}
