package kernel

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/safefile"
)

// What a layer declares of the kernel (design.md's "The kernel's
// modules"): the options it needs, on lines of its script of their own,
// "# devvm-kernel: CONFIG_WIREGUARD CONFIG_IP_VS". devvm checks each
// against the current bundle's config before it builds the layer: one the
// kernel doesn't build is refused, and one it builds as a module outside
// the subset needs the full set of modules, which devvm builds then. The
// layer's script is in its key, so the key hashes its lines, and the
// kernel's version stays out of it.

// declarePrefix starts a layer's line that declares kernel options.
const declarePrefix = "# devvm-kernel:"

// The most a layer declares, and the most of a bundle's config and module
// map devvm reads: Ubuntu's config is about 300 KB, its map smaller.
const (
	declaredMax = 64
	featuresMax = 4 << 20
)

// option is a kernel option's name, as a config has it.
var option = regexp.MustCompile(`^CONFIG_[A-Z0-9_]{1,96}$`)

// DeclarationError is a layer's devvm-kernel line that isn't one: its
// line number, from 1, and its text, at most 120 bytes of it.
type DeclarationError struct {
	Line int
	Text string
}

func (e *DeclarationError) Error() string {
	return "line " + strconv.Itoa(e.Line) + " isn't a devvm-kernel line: " + strconv.Quote(e.Text)
}

// Declarations reads the kernel options a layer's script declares, in
// order, each once: every line that starts with "# devvm-kernel:" must
// name at least one option, each CONFIG_ and capitals, digits and _, and
// a script declares at most 64. Anything else is a DeclarationError.
func Declarations(script []byte) ([]string, error) {
	var opts []string
	sc := bufio.NewScanner(bytes.NewReader(script))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimRight(sc.Text(), " \t\r")
		rest, ok := strings.CutPrefix(line, declarePrefix)
		if !ok {
			continue
		}
		bad := &DeclarationError{Line: n, Text: line[:min(len(line), 120)]}
		words := strings.Fields(rest)
		if len(words) == 0 {
			return nil, bad
		}
		for _, w := range words {
			if !option.MatchString(w) {
				return nil, bad
			}
			if !slices.Contains(opts, w) {
				opts = append(opts, w)
			}
		}
		if len(opts) > declaredMax {
			return nil, bad
		}
	}
	return opts, sc.Err()
}

// Features is what a kernel bundle builds: each option its config sets
// to y or m, and each option it builds as a module, with a module of it
// and whether the subset has every module it builds (its modules.map).
type Features struct {
	config  map[string]string
	modules map[string]Module
}

// Module is a module a kernel option builds, by its name, and whether the
// bundle's subset of modules has it.
type Module struct {
	Name   string
	Subset bool
}

// ReadFeatures reads the bundle with key's config and module map, kept
// on this machine, through safefile, at most 4 MiB of each. A map's line
// without its set is a module the subset may not have.
func ReadFeatures(d paths.Dirs, key string) (Features, error) {
	f := Features{config: map[string]string{}, modules: map[string]Module{}}
	err := readLines(d.KernelFile(key, paths.KernelConfigFile), func(line string) {
		k, v, ok := strings.Cut(line, "=")
		if ok && option.MatchString(k) && (v == "y" || v == "m") {
			f.config[k] = v
		}
	})
	if err != nil {
		return Features{}, err
	}
	err = readLines(d.KernelFile(key, paths.KernelMapFile), func(line string) {
		w := strings.Fields(line)
		if len(w) < 2 || len(w) > 3 || !option.MatchString(w[0]) {
			return
		}
		m := Module{Name: w[1], Subset: len(w) == 3 && w[2] == "subset"}
		// An option that builds more than one module is in the subset
		// only when each of them is.
		if was, ok := f.modules[w[0]]; ok && !was.Subset {
			m = was
		}
		f.modules[w[0]] = m
	})
	return f, err
}

// readLines calls each with each line of path, a regular file that isn't
// a link, at most featuresMax of it.
func readLines(path string, each func(string)) error {
	file, err := safefile.Open(path, safefile.Opts{})
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, featuresMax+1))
	if err != nil {
		return err
	}
	if len(data) > featuresMax {
		return errors.New(path + " is over " + strconv.Itoa(featuresMax>>20) + " MiB")
	}
	for line := range strings.Lines(string(data)) {
		each(strings.TrimRight(line, "\r\n"))
	}
	return nil
}

// Need is what options ask of the kernel f describes: missing, the first
// one it doesn't build, which no module set can give a layer, and
// otherwise full, whether one of them is a module outside the subset, or
// one whose module the map doesn't name, which only the full set has.
func (f Features) Need(options []string) (missing string, full bool) {
	for _, o := range options {
		switch f.config[o] {
		case "y":
		case "m":
			if m, ok := f.modules[o]; !ok || !m.Subset {
				full = true
			}
		default:
			return o, false
		}
	}
	return "", full
}
