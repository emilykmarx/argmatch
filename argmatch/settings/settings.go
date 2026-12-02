// Package settings holds argmatch's run-time settings: those that change
// only what rt does while the program runs, not which code is
// instrumented. The wrapper passes them to the linker rather than compiling
// them into the instrumented packages, so changing them relinks the
// program without recompiling it. The program can also override them with
// ARGMATCH_* environment variables when it starts (see FromEnv).
package settings

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Settings are argmatch's run-time settings. See the wrapper's flags of the
// same names for what each one means.
type Settings struct {
	Needles        []string
	Exact          bool
	IgnoreClosures bool
	IgnoreLibs     bool
	IgnoreTypes    []string
	Unmarshalers   []string // the config's types (see SplitUnmarshalers): walked only until a needle, then reported as a type row
	Ambiguous      []string // "<type> @ <needle>": needles that don't end the walk of a value of the type (see SplitUnmarshalers)
	Plumbing       []string // generic message plumbing's packages (LoadPlumbing), for IgnoreLibs
	Depth          int
	MaxElems       int
	MaxFields      int
	MaxCalls       int
	CallInterval   time.Duration
	MaxTime        time.Duration
	MaxMem         int64
	Out            string // "" for stderr
	Stats          bool   // print each check's time and read counts to stderr
}

// Default returns the default settings, with no needles.
func Default() Settings {
	return Settings{
		Exact:          true,
		IgnoreClosures: true,
		IgnoreLibs:     true,
		Depth:          5,
		MaxElems:       64,
		MaxFields:      -1,
		MaxCalls:       3,
	}
}

// Encode returns s as a string of base64 characters, which can be passed
// in a linker -X flag without any quoting.
func (s Settings) Encode() string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err) // can't happen: s has only plain fields
	}
	return base64.StdEncoding.EncodeToString(b)
}

// Decode returns the settings Encode encoded as enc.
func Decode(enc string) (Settings, error) {
	b, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return Settings{}, err
	}
	s := Default()
	err = json.Unmarshal(b, &s)
	return s, err
}

// FromEnv overrides s with the ARGMATCH_* environment variables that are
// set to a non-empty value, as the wrapper reads them: ARGMATCH_MATCH and
// ARGMATCH_MATCHFILE (which, if either is set, replace the needles),
// ARGMATCH_EXACT, ARGMATCH_IGNORECLOSURES, ARGMATCH_IGNORELIBS,
// ARGMATCH_IGNORETYPES, ARGMATCH_DEPTH, ARGMATCH_MAXELEMS,
// ARGMATCH_MAXFIELDS, ARGMATCH_MAXCALLS, ARGMATCH_CALLINTERVAL,
// ARGMATCH_MAXTIME, ARGMATCH_MAXMEM,
// ARGMATCH_OUT and ARGMATCH_STATS. It returns the names of the variables it used, and an
// error for the first one it couldn't use; the others are still applied.
func (s *Settings) FromEnv() (used []string, err error) {
	fail := func(name string, e error) {
		if err == nil {
			err = fmt.Errorf("%s: %v", name, e)
		}
	}
	get := func(name string) (string, bool) {
		v := os.Getenv(name)
		if v != "" {
			used = append(used, name)
		}
		return v, v != ""
	}
	setBool := func(name string, p *bool) {
		if v, ok := get(name); ok {
			b, e := strconv.ParseBool(v)
			if e != nil {
				fail(name, e)
				return
			}
			*p = b
		}
	}
	setInt := func(name string, p *int) {
		if v, ok := get(name); ok {
			n, e := strconv.Atoi(v)
			if e != nil {
				fail(name, e)
				return
			}
			*p = n
		}
	}
	match, hasMatch := get("ARGMATCH_MATCH")
	file, hasFile := get("ARGMATCH_MATCHFILE")
	if hasMatch || hasFile {
		needles, e := LoadNeedles(match, file)
		if e != nil {
			fail("ARGMATCH_MATCHFILE", e)
		} else {
			s.Needles, s.Unmarshalers, s.Ambiguous = SplitUnmarshalers(needles)
		}
	}
	setBool("ARGMATCH_EXACT", &s.Exact)
	setBool("ARGMATCH_IGNORECLOSURES", &s.IgnoreClosures)
	setBool("ARGMATCH_IGNORELIBS", &s.IgnoreLibs)
	if v, ok := get("ARGMATCH_IGNORETYPES"); ok {
		s.IgnoreTypes = SplitList(v)
	}
	setInt("ARGMATCH_DEPTH", &s.Depth)
	setInt("ARGMATCH_MAXELEMS", &s.MaxElems)
	setInt("ARGMATCH_MAXFIELDS", &s.MaxFields)
	setInt("ARGMATCH_MAXCALLS", &s.MaxCalls)
	setDuration := func(name string, p *time.Duration) {
		if v, ok := get(name); ok {
			d, e := time.ParseDuration(v)
			if e != nil {
				fail(name, e)
				return
			}
			*p = d
		}
	}
	setDuration("ARGMATCH_CALLINTERVAL", &s.CallInterval)
	setDuration("ARGMATCH_MAXTIME", &s.MaxTime)
	if v, ok := get("ARGMATCH_MAXMEM"); ok {
		var b ByteSize
		if e := b.Set(v); e != nil {
			fail("ARGMATCH_MAXMEM", e)
		} else {
			s.MaxMem = int64(b)
		}
	}
	if v, ok := get("ARGMATCH_OUT"); ok {
		s.Out = v
	}
	setBool("ARGMATCH_STATS", &s.Stats)
	return used, err
}

// UnmarshalerPrefix marks a match file line that names one of the config's
// types (an unmarshaler type, e.g.
// "argmatch-unmarshaler:github.com/prometheus/common/config.TLSConfig")
// rather than a string to look for. It also starts the needle column of the
// row reporting a value of such a type, followed by the type, " @ " and the
// needle found in it (see rt's walker.probe).
const UnmarshalerPrefix = "argmatch-unmarshaler:"

// AmbiguousPrefix marks a match file line naming a needle that can't say
// where in the config a value of an unmarshaler type is, e.g.
// "argmatch-ambiguous:github.com/prometheus/common/config.TLSConfig @
// /var/run/secrets/kubernetes.io/serviceaccount/ca.crt" (a value 4 of the
// config's TLS configs have): a match of it in a value of the type is
// reported as usual, but doesn't end the walk of the value (see rt's
// walker.probe).
const AmbiguousPrefix = "argmatch-ambiguous:"

// SplitUnmarshalers separates LoadNeedles' lines into the strings to look
// for, the unmarshaler types (UnmarshalerPrefix lines, without the prefix):
// full type names, as rt names types (package path, ".", name), and the
// ambiguous needles (AmbiguousPrefix lines, without the prefix: "<type> @
// <needle>").
func SplitUnmarshalers(lines []string) (needles, types, ambiguous []string) {
	for _, l := range lines {
		if t, ok := strings.CutPrefix(l, UnmarshalerPrefix); ok {
			types = append(types, t)
		} else if a, ok := strings.CutPrefix(l, AmbiguousPrefix); ok {
			ambiguous = append(ambiguous, a)
		} else {
			needles = append(needles, l)
		}
	}
	return needles, types, ambiguous
}

// LoadNeedles returns match and the lines of the file at path (if path
// isn't "") that are neither blank nor comments (starting with #), without
// duplicates. Each line is used as is, apart from a trailing \r and a
// literal \n, which stands for a newline (so that a line can hold a
// multi-line string, as paramtrack's configkeys writes them). path must be
// absolute.
func LoadNeedles(match, path string) ([]string, error) {
	var ns []string
	if match != "" {
		ns = append(ns, match)
	}
	if path != "" {
		if !strings.HasPrefix(path, "/") {
			return nil, fmt.Errorf("match file %s must be an absolute path", path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			line = strings.ReplaceAll(strings.TrimSuffix(line, "\r"), `\n`, "\n")
			if line != "" && !strings.HasPrefix(line, "#") && !slices.Contains(ns, line) {
				ns = append(ns, line)
			}
		}
	}
	if len(ns) == 0 {
		return nil, fmt.Errorf("no strings to match")
	}
	return ns, nil
}

// SplitList returns the non-empty, space-trimmed elements of a
// comma-separated list.
func SplitList(s string) []string {
	var list []string
	for e := range strings.SplitSeq(s, ",") {
		if e = strings.TrimSpace(e); e != "" {
			list = append(list, e)
		}
	}
	return list
}

// ByteSize is a number of bytes, written as a plain number or with a unit:
// KB, MB, GB (powers of 1000) or KiB, MiB, GiB (powers of 1024). It's a
// flag.Value.
type ByteSize int64

var byteUnits = []struct {
	suffix string
	size   int64
}{
	{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30},
	{"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"B", 1},
}

func (b *ByteSize) Set(s string) error {
	mult := int64(1)
	for _, u := range byteUnits {
		if t, ok := strings.CutSuffix(s, u.suffix); ok {
			s, mult = strings.TrimSpace(t), u.size
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt64/mult {
		return fmt.Errorf("invalid size %q", s)
	}
	*b = ByteSize(n * mult)
	return nil
}

func (b *ByteSize) String() string { return strconv.FormatInt(int64(*b), 10) }

// LoadPlumbing reads the packages contexttrack treats as generic message plumbing when it names a message's API ID
// (conftamer/contexttrack/analysis/plumbing.json: the runtime's own list, as the net/http patch has it, and the extra
// packages match_messages.py skips), as patterns for IsPlumbing: "pkg" for a package alone, "pkg/..." for a package
// and its subpackages. E.g. {"runtime": {"net/http": false, "google.golang.org/grpc": true}, "extra": {"x":
// ["github.com/grpc-ecosystem"]}} => ["net/http", "google.golang.org/grpc/...", "github.com/grpc-ecosystem/..."].
func LoadPlumbing(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f struct {
		Runtime map[string]bool     `json:"runtime"`
		Extra   map[string][]string `json:"extra"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	var out []string
	for pkg, subpkgs := range f.Runtime {
		if subpkgs {
			pkg += "/..."
		}
		out = append(out, pkg)
	}
	for _, pkgs := range f.Extra {
		for _, pkg := range pkgs {
			out = append(out, pkg+"/...")
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// IsPlumbing reports whether package pkg matches one of LoadPlumbing's patterns, as contexttrack's _is_plumbing
// (match_messages.py) does: "p" matches p, and "p/..." matches p and the packages under p/.
func IsPlumbing(pkg string, patterns []string) bool {
	for _, p := range patterns {
		if base, sub := strings.CutSuffix(p, "/..."); sub {
			if pkg == base || strings.HasPrefix(pkg, base+"/") {
				return true
			}
		} else if pkg == p {
			return true
		}
	}
	return false
}
