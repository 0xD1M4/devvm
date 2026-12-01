package ubuntu

import (
	"bufio"
	"errors"
	"io"
	"strconv"
	"strings"
)

// The one reader of Ubuntu's package lists (a suite's Packages): its
// entries, separated by blank lines, and each entry's fields. Base's
// recorded packages and the daily kernel check read lists through it.

// ErrEntry is a package list's entry devvm can't read: a line that's
// neither a field nor a field's continuation, or an entry over its cap.
var ErrEntry = errors.New("not a package list's entry")

// Fields reads one entry of a package list: each field's line, "Field:
// value" or "Field:", by its name, its value without the spaces around
// it. A continuation line (one that starts with a space or a tab) is its
// field's, and skipped. Any other line is ErrEntry, naming it.
func Fields(entry string) (map[string]string, error) {
	f := map[string]string{}
	for line := range strings.Lines(entry) {
		line = strings.TrimSuffix(line, "\n")
		if line == "" || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}
		k, v, ok := strings.Cut(line, ": ")
		if !ok {
			k, ok = strings.CutSuffix(line, ":")
		}
		if !ok {
			return nil, errors.Join(ErrEntry, errors.New("not an entry's line: "+strconv.Quote(line)))
		}
		f[k] = strings.TrimSpace(v)
	}
	return f, nil
}

// Entries reads r, a package list, an entry at a time, and calls each with
// its text and its fields (Fields), lines at most maxLine long and entries
// at most maxEntry, or ErrEntry. each's error ends the read.
func Entries(r io.Reader, maxLine, maxEntry int, each func(text string, fields map[string]string) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, maxLine)
	var entry strings.Builder
	end := func() error {
		if entry.Len() == 0 {
			return nil
		}
		text := entry.String()
		entry.Reset()
		f, err := Fields(text)
		if err != nil {
			return err
		}
		return each(text, f)
	}
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			if err := end(); err != nil {
				return err
			}
			continue
		}
		if entry.WriteString(line + "\n"); entry.Len() > maxEntry {
			return errors.Join(ErrEntry, errors.New("an entry over "+strconv.Itoa(maxEntry>>10)+" KiB"))
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return end()
}

// Newer reports whether version a is newer than b, as dpkg orders them,
// and for b "", whether a is a version at all; never for an a that isn't
// one.
func Newer(a, b string) bool {
	if b == "" {
		_, err := CompareVersions(a, a)
		return err == nil
	}
	c, err := CompareVersions(a, b)
	return err == nil && c > 0
}
