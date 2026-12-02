package main

import (
	"encoding/csv"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// header is the output's header with the default -exact and
// -ignoreclosures, which leave out the haystack and closure columns.
const header = "needle,function,expression,types\n"

// wantF is the output for F with -match needle.
const wantF = header + `needle,main.ID.F,id_recvr,main.ID
needle,main.ID.F,id_arg,main.ID2
needle,main.ID.F,"h<key ""needle"">",main.Hier
needle,main.ID.F,in.Name,main.Named,main.ID3
needle,main.ID.F,o.P.Name,main.Outer,main.Inner,main.ID4
needle,main.ID.F,i,main.ID5 (implements main.Iface)
`

// TestExample builds testdata/example under argmatch with -match, runs it,
// and checks the matches reported for F.
func TestExample(t *testing.T) {
	got := runExample(t, "-func", "main.ID.F", "-match", "needle")
	if got != wantF {
		t.Errorf("matches:\n%s\nwant:\n%s", got, wantF)
	}
}

// TestRecvOnly checks that -recvonly checks the receiver but not the
// parameters.
func TestRecvOnly(t *testing.T) {
	got := runExample(t, "-func", "main.ID.F", "-match", "needle", "-recvonly")
	want := header + "needle,main.ID.F,id_recvr,main.ID\n"
	if got != want {
		t.Errorf("matches:\n%s\nwant:\n%s", got, want)
	}
}

// TestMaxElems checks that -maxelems limits how many map entries are
// loaded: with 0, the match in h's key isn't found.
func TestMaxElems(t *testing.T) {
	got := runExample(t, "-func", "main.ID.F", "-match", "needle", "-maxelems", "0")
	want := strings.Replace(wantF, "needle,main.ID.F,\"h<key \"\"needle\"\">\",main.Hier\n", "", 1)
	if want == wantF {
		t.Fatal("test bug: h row not in wantF")
	}
	if got != want {
		t.Errorf("matches:\n%s\nwant:\n%s", got, want)
	}
}

// TestMaxFields checks that -maxfields limits how many struct fields are
// loaded: with 0, the matches in in.Name and o.P.Name aren't found.
func TestMaxFields(t *testing.T) {
	got := runExample(t, "-func", "main.ID.F", "-match", "needle", "-maxfields", "0")
	want := wantF
	for _, row := range []string{
		"needle,main.ID.F,in.Name,main.Named,main.ID3\n",
		"needle,main.ID.F,o.P.Name,main.Outer,main.Inner,main.ID4\n",
	} {
		if !strings.Contains(want, row) {
			t.Fatalf("test bug: %q not in wantF", row)
		}
		want = strings.Replace(want, row, "", 1)
	}
	if got != want {
		t.Errorf("matches:\n%s\nwant:\n%s", got, want)
	}
}

// TestMaxTime checks that loading stops at -maxtime and the stop is
// reported: with 1ns, nothing is loaded. A generous limit changes nothing.
func TestMaxTime(t *testing.T) {
	got, stderr, stats := runExampleStats(t, "-func", "main.ID.F", "-match", "needle", "-maxtime", "1ns")
	if got != header {
		t.Errorf("matches:\n%s\nwant only the header", got)
	}
	if want := regexp.MustCompile(`main\.ID\.F: stopped at -maxtime after \S+ at \S*, in .+;`); !want.MatchString(stats) || stderr != "" {
		t.Errorf("stats output:\n%s\nstderr:\n%s\nwant a match for %q (the stop, and where it was) in the stats output only", stats, stderr, want)
	}
	if got, stderr := runExampleStderr(t, "-func", "main.ID.F", "-match", "needle", "-maxtime", "1m"); got != wantF || stderr != "" {
		t.Errorf("-maxtime 1m: matches:\n%s\nstderr:\n%s\nwant:\n%s", got, stderr, wantF)
	}
}

// TestStatsTypes checks that -stats also reports, per check, the types the
// most bytes were read under (the nearest named type on the path).
func TestStatsTypes(t *testing.T) {
	_, stderr, stats := runExampleStats(t, "-func", "main.ID.F", "-match", "needle", "-stats")
	for _, want := range []*regexp.Regexp{
		regexp.MustCompile(`(?m)^argmatch-instrumented: \d+ functions\nargmatch-instrumented: main\.ID\.F$`),
		regexp.MustCompile(`(?m)^argmatch-stats: main\.ID\.F \S+ reads=\d+ .* rows=6$`),
		regexp.MustCompile(`(?m)^argmatch-stats-types: main\.ID\.F main\.\S+ reads=\d+ bytes=\d+(; \S+.* reads=\d+ bytes=\d+)*$`),
	} {
		if !want.MatchString(stats) {
			t.Errorf("stats output:\n%s\nwant a line matching %q", stats, want)
		}
	}
	if stderr != "" {
		t.Errorf("stderr:\n%s\nwant none: the stats go to the stats output", stderr)
	}
}

// TestMaxMem checks that loading stops at -maxmem and the stop is
// reported, keeping the matches found so far. A generous limit changes
// nothing.
func TestMaxMem(t *testing.T) {
	got, _, stats := runExampleStats(t, "-func", "main.ID.F", "-match", "needle", "-maxmem", "1")
	if want := regexp.MustCompile(`main\.ID\.F: stopped at -maxmem after using \d+ MB in \S+ at \S*, in .+;`); !want.MatchString(stats) {
		t.Errorf("stats output:\n%s\nwant a match for %q (the stop, and where it was)", stats, want)
	}
	// What's found depends on when the limit was hit, but it's a prefix of
	// the full output.
	if !strings.HasPrefix(wantF, got) || !strings.HasPrefix(got, header) {
		t.Errorf("matches:\n%s\nwant a prefix of:\n%s", got, wantF)
	}
	if got, stderr := runExampleStderr(t, "-func", "main.ID.F", "-match", "needle", "-maxmem", "1GiB"); got != wantF || stderr != "" {
		t.Errorf("-maxmem 1GiB: matches:\n%s\nstderr:\n%s\nwant:\n%s", got, stderr, wantF)
	}
}

// TestEnvOverride checks that ARGMATCH_* environment variables override
// the run-time settings when the program runs, without a rebuild, and that
// the program says which ones it used.
func TestEnvOverride(t *testing.T) {
	e := buildExample(t, "-func", "main.ID.F", "-match", "needle")
	if got, stderr := e.run(t); got != wantF || stderr != "" {
		t.Fatalf("matches:\n%s\nstderr:\n%s\nwant:\n%s", got, stderr, wantF)
	}
	got, stderr := e.run(t, "ARGMATCH_MATCH=eedl", "ARGMATCH_EXACT=false", "ARGMATCH_MAXELEMS=0")
	want := "needle,haystack,function,expression,types\n" +
		"eedl,needle,main.ID.F,id_recvr,main.ID\n" +
		"eedl,needle,main.ID.F,id_arg,main.ID2\n" +
		"eedl,needle,main.ID.F,in.Name,main.Named,main.ID3\n" +
		"eedl,needle,main.ID.F,o.P.Name,main.Outer,main.Inner,main.ID4\n" +
		"eedl,needle,main.ID.F,i,main.ID5 (implements main.Iface)\n"
	if got != want {
		t.Errorf("with environment: matches:\n%s\nwant:\n%s", got, want)
	}
	if w := "argmatch: settings from the environment: ARGMATCH_MATCH, ARGMATCH_EXACT, ARGMATCH_MAXELEMS\n"; stderr != w {
		t.Errorf("with environment: stderr %q, want %q", stderr, w)
	}
}

// TestRunTimeFlagsDontRecompile checks that changing only run-time flags
// relinks the program without recompiling any package, and that the new
// values take effect.
func TestRunTimeFlagsDontRecompile(t *testing.T) {
	e := buildExample(t, "-func", "main.ID.F", "-match", "needle")
	stderr := e.goBuild(t, []string{"-x"}, "-func", "main.ID.F", "-match", "eedl", "-exact=false", "-maxelems", "0", "-depth", "7")
	var compiles, links int
	for _, line := range strings.Split(stderr, "\n") {
		switch {
		case strings.Contains(line, "/compile ") || strings.Contains(line, "/compile\""):
			compiles++
		case strings.Contains(line, "/link ") || strings.Contains(line, "/link\""):
			links++
		}
	}
	if compiles != 0 || links != 1 {
		t.Errorf("rebuild ran %d compiles and %d links, want 0 and 1", compiles, links)
	}
	if got, _ := e.run(t); !strings.HasPrefix(got, "needle,haystack,function,expression,types\needl,needle,") {
		t.Errorf("after rebuild: matches:\n%s\nwant eedl rows", got)
	}
	// Changing which functions are instrumented does recompile. The
	// function needn't exist; a name not used before keeps the build cache
	// from having the result already.
	fn := fmt.Sprintf("main.NotThere%d", time.Now().UnixNano())
	stderr = e.goBuild(t, []string{"-x"}, "-func", fn, "-match", "needle")
	if !strings.Contains(stderr, "/compile") {
		t.Error("changing -func didn't recompile")
	}
}

// TestIgnoreLibs checks that by default the fields of standard library
// structs aren't loaded: Lib's only match is in a url.URL's field.
func TestIgnoreLibs(t *testing.T) {
	if got := runExample(t, "-func", "main.Lib", "-match", "needle"); got != header {
		t.Errorf("matches:\n%s\nwant only the header", got)
	}
	got := runExample(t, "-func", "main.Lib", "-match", "needle", "-ignorelibs=false")
	if want := header + "needle,main.Lib,u.Host,net/url.URL\n"; got != want {
		t.Errorf("-ignorelibs=false: matches:\n%s\nwant:\n%s", got, want)
	}
}

// TestIgnoreTypes checks that the fields of -ignoretypes structs aren't
// loaded, whether given by full name or by the end after a slash.
func TestIgnoreTypes(t *testing.T) {
	got := runExample(t, "-func", "main.ID.F", "-match", "needle", "-ignoretypes", "main.Outer")
	want := strings.Replace(wantF, "needle,main.ID.F,o.P.Name,main.Outer,main.Inner,main.ID4\n", "", 1)
	if want == wantF {
		t.Fatal("test bug: o.P.Name row not in wantF")
	}
	if got != want {
		t.Errorf("-ignoretypes main.Outer: matches:\n%s\nwant:\n%s", got, want)
	}
	if got := runExample(t, "-func", "main.Lib", "-match", "needle", "-ignorelibs=false", "-ignoretypes", "main.Outer,url.URL"); got != header {
		t.Errorf("-ignoretypes url.URL: matches:\n%s\nwant only the header", got)
	}
	// A named map type: h (main.Hier) isn't walked
	want = strings.Replace(wantF, "needle,main.ID.F,\"h<key \"\"needle\"\">\",main.Hier\n", "", 1)
	if want == wantF {
		t.Fatal("test bug: h row not in wantF")
	}
	if got := runExample(t, "-func", "main.ID.F", "-match", "needle", "-ignoretypes", "main.Hier"); got != want {
		t.Errorf("-ignoretypes main.Hier: matches:\n%s\nwant:\n%s", got, want)
	}
	// One field of a struct type: in.Name (main.Named's) isn't walked; o.P.Name (main.Inner's) still is
	want = strings.Replace(wantF, "needle,main.ID.F,in.Name,main.Named,main.ID3\n", "", 1)
	if got := runExample(t, "-func", "main.ID.F", "-match", "needle", "-ignoretypes", "main.Named.Name"); got != want {
		t.Errorf("-ignoretypes main.Named.Name: matches:\n%s\nwant:\n%s", got, want)
	}
}

// TestMaxCalls checks that only the first -maxcalls calls of a function are
// checked (3 by default, 0 for all), and that -callinterval skips calls
// soon after a check: Repeat is called 5 times in quick succession.
func TestMaxCalls(t *testing.T) {
	const row = "needle,main.Repeat,in.Name,main.Named,main.ID3\n"
	for _, test := range []struct {
		flags []string
		rows  int
	}{
		{nil, 3},
		{[]string{"-maxcalls", "1"}, 1},
		{[]string{"-maxcalls", "0"}, 5},
		{[]string{"-maxcalls", "0", "-callinterval", "1h"}, 1},
		{[]string{"-maxcalls", "0", "-callinterval", "1ns"}, 5},
		{[]string{"-callinterval", "1h"}, 1},
	} {
		got := runExample(t, append([]string{"-func", "main.Repeat", "-match", "needle"}, test.flags...)...)
		if want := header + strings.Repeat(row, test.rows); got != want {
			t.Errorf("%q: matches:\n%s\nwant:\n%s", test.flags, got, want)
		}
	}
}

// TestAncestry checks the calls output for a function called in a
// goroutine: its call ID is the match's, the ancestry is the goroutine's ID
// and where it was created, with GODEBUG=tracebackancestors its creator's
// stack too, and the stack starts at the instrumented function, not
// argmatch's own code.
func TestAncestry(t *testing.T) {
	e := buildExample(t, "-func", "main.InGoroutine", "-match", "needle")
	raw, _ := e.runRaw(t, "GODEBUG=tracebackancestors=10")
	rows := readCSV(t, raw)
	if len(rows) != 2 {
		t.Fatalf("got %d rows; want a header and one match:\n%s", len(rows), raw)
	}
	if want := []string{"needle", "function", "expression", "call", "types"}; !slices.Equal(rows[0], want) {
		t.Fatalf("header %q, want %q", rows[0], want)
	}
	data, err := os.ReadFile(filepath.Join(e.tmp, "out.calls.txt"))
	if err != nil {
		t.Fatal(err)
	}
	calls := readCSV(t, string(data))
	if want := []string{"call", "function", "ancestry", "stack"}; len(calls) != 2 || !slices.Equal(calls[0], want) {
		t.Fatalf("calls output:\n%s\nwant header %q and one call", data, want)
	}
	if calls[1][0] != rows[1][3] || calls[1][1] != "main.InGoroutine" {
		t.Errorf("call %q of %s, want the match's call %q of main.InGoroutine", calls[1][0], calls[1][1], rows[1][3])
	}
	ancestry, stack := calls[1][2], calls[1][3]
	id, lineage, _ := strings.Cut(ancestry, "\n")
	if !strings.HasPrefix(id, "goroutine ") || strings.Contains(id, "[") ||
		!strings.HasPrefix(lineage, "created by main.main in goroutine 1\n") ||
		!strings.Contains(lineage, "\n[originating from goroutine 1]:\nmain.main(") {
		t.Errorf("ancestry:\n%s\nwant goroutine N, created by main.main in goroutine 1, then main's stack", ancestry)
	}
	if !strings.HasPrefix(stack, id+" [running]:\nmain.InGoroutine(") || strings.Contains(stack, "argmatch/rt.") ||
		strings.Contains(stack, "created by") {
		t.Errorf("stack:\n%s\nwant %s's running frames, starting at main.InGoroutine", stack, id)
	}
}

// TestIgnoreClosuresDefault checks that by default the variables captured
// by func values aren't checked: G's only matches are through closures.
func TestIgnoreClosuresDefault(t *testing.T) {
	if got := runExample(t, "-func", "main.G", "-match", "needle"); got != header {
		t.Errorf("matches:\n%s\nwant only the header", got)
	}
}

// TestClosuresUnsupported checks that -ignoreclosures=false is refused,
// since the type information from reflect doesn't describe the variables
// closures capture.
func TestClosuresUnsupported(t *testing.T) {
	tmp := t.TempDir()
	wrapper := filepath.Join(tmp, "argmatch")
	run(t, ".", "go", "build", "-o", wrapper, ".")
	cmd := exec.Command(wrapper, "-func", "main.G", "-match", "needle", "-ignoreclosures=false", "compile")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "-ignoreclosures=false isn't supported") {
		t.Errorf("argmatch -ignoreclosures=false: err %v, output %q; want an error saying it isn't supported", err, out)
	}
}

// TestStackLog checks that the functions in the stacks of -stacklog are
// checked. testdata/stacks.log has F, a closure in F (which means F),
// main.main and standard library functions, which are all ignored, so the
// output is the same as for -func main.ID.F.
func TestStackLog(t *testing.T) {
	stacks, err := filepath.Abs(filepath.Join("testdata", "stacks.log"))
	if err != nil {
		t.Fatal(err)
	}
	got := runExample(t, "-stacklog", `"`+stacks+`"`, "-match", "needle")
	if got != wantF {
		t.Errorf("matches:\n%s\nwant:\n%s", got, wantF)
	}
}

// TestChans builds testdata/chans with a stack log naming its functions and
// -recvonly, and checks the chans output: every chosen function's channel
// parameters, including Send's, which -recvonly leaves uninstrumented, with
// the named types in their element types resolved through the file's
// imports, and none for a predeclared type or a type parameter.
func TestChans(t *testing.T) {
	frames := ""
	for _, fn := range []string{"main.R.Run", "main.Send", "main.Plain", "main.Gen[...]"} {
		frames += fn + "(0x0)\\n\\t/src/main.go:1 +0x1\\n"
	}
	stacks := filepath.Join(t.TempDir(), "stacks.log")
	line := `x msg="conn.log (send isConnected true): BEGIN STACKS\nCONN: {}\ngoroutine 1 [running]:\n` +
		frames + `main.main()\n\t/src/main.go:1 +0x1\nCONTENTS: needle\nconn.log: END STACKS"` + "\n"
	if err := os.WriteFile(stacks, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	e := buildIn(t, "chans", "-stacklog", `"`+stacks+`"`, "-match", "needle", "-recvonly")
	e.runRaw(t)
	data, err := os.ReadFile(filepath.Join(e.tmp, "out.chans.txt"))
	if err != nil {
		t.Fatal(err)
	}
	got := readCSV(t, string(data))
	slices.SortFunc(got[1:], func(a, b []string) int { return strings.Compare(strings.Join(a, ","), strings.Join(b, ",")) })
	want := [][]string{
		{"function", "parameter", "direction", "element", "named_types"},
		{"main.Gen", "ch", "both", "T", ""}, // (argmatch names a generic function without [...])
		{"main.Plain", "a", "both", "int", ""},
		{"main.Plain", "d", "both", "time.Duration", "time.Duration"},
		{"main.R.Run", "in", "recv", "map[string][]*tgp.Group", "example.com/chans/tg.Group"},
		{"main.R.Run", "out", "send", "Local", "main.Local"},
		{"main.Send", "ch", "both", "[]tgp.Group", "example.com/chans/tg.Group"},
	}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("chans output:\n%q\nwant:\n%q", got, want)
	}
}

// TestMultiFile builds testdata/multifile with a stack log naming a
// function in each of its first two files, and checks that both are
// instrumented (argmatch once skipped the file after the first one it
// edited in a package), and that a struct's scalar field is walked before
// its pointer field, though declared after it.
func TestMultiFile(t *testing.T) {
	frames := ""
	for _, fn := range []string{"main.A.F", "main.Mixed.G"} {
		frames += fn + "(0x0)\\n\\t/src/main.go:1 +0x1\\n"
	}
	stacks := filepath.Join(t.TempDir(), "stacks.log")
	line := `x msg="conn.log (send isConnected true): BEGIN STACKS\nCONN: {}\ngoroutine 1 [running]:\n` +
		frames + `main.main()\n\t/src/main.go:1 +0x1\nCONTENTS: needle\nconn.log: END STACKS"` + "\n"
	if err := os.WriteFile(stacks, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	e := buildIn(t, "multifile", "-stacklog", `"`+stacks+`"`, "-match", "needle", "-recvonly")
	got, stderr := e.run(t)
	want := header + `needle,main.A.F,a,main.A
needle,main.Mixed.G,m.Name,main.Mixed
needle,main.Mixed.G,m.P.Name,main.Mixed,main.Inner
`
	if got != want || stderr != "" {
		t.Errorf("matches:\n%s\nstderr:\n%s\nwant:\n%s", got, stderr, want)
	}
}

// TestExactDefault checks that by default a value must equal the match
// string: "eedl" is in "needle" but isn't reported.
func TestExactDefault(t *testing.T) {
	if got := runExample(t, "-func", "main.ID.F", "-match", "eedl"); got != header {
		t.Errorf("matches:\n%s\nwant only the header", got)
	}
}

// TestMatchFile checks that every value is checked against every string in
// -matchfile, and that each match names the string it matched. It uses
// -exact=false, so that partial matches are reported too.
func TestMatchFile(t *testing.T) {
	matches := filepath.Join(t.TempDir(), "matches.txt")
	// A partial match, the whole value, a string that never matches, and a
	// blank line and a comment, which are ignored.
	if err := os.WriteFile(matches, []byte("# comment\needl\nneedle\n\nnot present\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := runExample(t, "-func", "main.ID.F", "-matchfile", `"`+matches+`"`, "-exact=false")
	var want strings.Builder
	want.WriteString("needle,haystack,function,expression,types\n")
	for _, m := range []string{
		`id_recvr,main.ID`,
		`id_arg,main.ID2`,
		`"h<key ""needle"">",main.Hier`,
		`in.Name,main.Named,main.ID3`,
		`o.P.Name,main.Outer,main.Inner,main.ID4`,
		`i,main.ID5 (implements main.Iface)`,
	} {
		want.WriteString("eedl,needle,main.ID.F," + m + "\n")
		want.WriteString("needle,needle,main.ID.F," + m + "\n")
	}
	if got != want.String() {
		t.Errorf("matches:\n%s\nwant:\n%s", got, want.String())
	}
}

// TestUnmarshalers checks the match file's unmarshaler types: a value of one
// is walked until its first match, which is reported, and then reported
// itself, as a row whose needle column names its type and that match's
// needle; one with no match isn't; a needle the match file says is
// ambiguous for the type doesn't end the walk or name the row;
// -ignoretypes wins over them; and with -ignorelibs, a library type that's
// an unmarshaler type is still walked.
func TestUnmarshalers(t *testing.T) {
	file := func(lines ...string) string {
		path := filepath.Join(t.TempDir(), "matches.txt")
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return `"` + path + `"`
	}
	for _, test := range []struct {
		name, fn string
		lines    []string
		want     string
	}{
		{"nested: only the outermost is reported", "main.ID.F",
			[]string{"needle", "argmatch-unmarshaler:main.Outer", "argmatch-unmarshaler:main.Inner"},
			strings.Replace(wantF, "needle,main.ID.F,o.P.Name,main.Outer,main.Inner,main.ID4\n",
				"needle,main.ID.F,o.P.Name,main.Outer,main.Inner,main.ID4\n"+
					"argmatch-unmarshaler:main.Outer @ needle,main.ID.F,o,main.Outer\n", 1)},
		{"no match: not reported", "main.ID.F",
			[]string{"not present", "argmatch-unmarshaler:main.Outer"}, header},
		{"-ignoretypes wins (e.g. a config's root, though an unmarshaler type): not walked or reported", "main.ID.F",
			[]string{"needle", "argmatch-unmarshaler:main.Outer"},
			strings.Replace(wantF, "needle,main.ID.F,o.P.Name,main.Outer,main.Inner,main.ID4\n", "", 1)},
		{"an ambiguous needle (argmatch-ambiguous:) doesn't end the walk; a value with only such matches isn't reported",
			"main.ID.F", []string{"needle", "argmatch-unmarshaler:main.Outer", "argmatch-ambiguous:main.Outer @ needle"},
			wantF},
		{"after an ambiguous needle, the next match ends the walk and names the row", "main.ID.F",
			[]string{"needle", "kind", "argmatch-unmarshaler:main.Outer", "argmatch-ambiguous:main.Outer @ kind"},
			strings.Replace(wantF, "needle,main.ID.F,o.P.Name,main.Outer,main.Inner,main.ID4\n",
				"kind,main.ID.F,o.Kind,main.Outer\n"+
					"needle,main.ID.F,o.P.Name,main.Outer,main.Inner,main.ID4\n"+
					"argmatch-unmarshaler:main.Outer @ needle,main.ID.F,o,main.Outer\n", 1)},
		{"a library type is walked", "main.Lib",
			[]string{"needle", "argmatch-unmarshaler:net/url.URL"},
			header + "needle,main.Lib,u.Host,net/url.URL\nargmatch-unmarshaler:net/url.URL @ needle,main.Lib,u,net/url.URL\n"},
	} {
		flags := []string{"-func", test.fn, "-matchfile", file(test.lines...)}
		if strings.HasPrefix(test.name, "-ignoretypes") {
			flags = append(flags, "-ignoretypes", "main.Outer")
		}
		got := runExample(t, flags...)
		if got != test.want {
			t.Errorf("%s: matches:\n%s\nwant:\n%s", test.name, got, test.want)
		}
	}
}

// TestLoadNeedles checks which lines of -matchfile are used.
func TestLoadNeedles(t *testing.T) {
	matches := filepath.Join(t.TempDir(), "matches.txt")
	data := "# a comment\n#needle\n a\n\nb\r\na\nb # not a comment\nb\n"
	if err := os.WriteFile(matches, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	defer func(n, m string) { *needle, *matchFile = n, m }(*needle, *matchFile)
	*needle, *matchFile = "a", matches
	got := loadNeedles()
	want := []string{"a", " a", "b", "b # not a comment"}
	if !slices.Equal(got, want) {
		t.Errorf("loadNeedles() = %q, want %q", got, want)
	}
}

// runExample builds testdata/example under argmatch with the given wrapper
// flags, runs it, and returns the matches it reports, failing if the
// program printed anything to stderr.
func runExample(t *testing.T, flags ...string) string {
	t.Helper()
	got, stderr := runExampleStderr(t, flags...)
	if stderr != "" {
		t.Errorf("stderr:\n%s", stderr)
	}
	return got
}

// runExampleStderr is like runExample, but returns the program's stderr
// too.
func runExampleStderr(t *testing.T, flags ...string) (matches, stderr string) {
	t.Helper()
	e := buildExample(t, flags...)
	return e.run(t)
}

// runExampleStats is like runExampleStderr, but also returns the stats
// output (rt's statsPath next to the matches).
func runExampleStats(t *testing.T, flags ...string) (matches, stderr, stats string) {
	t.Helper()
	e := buildExample(t, flags...)
	matches, stderr = e.run(t)
	b, err := os.ReadFile(strings.TrimSuffix(e.out, filepath.Ext(e.out)) + ".stats.log")
	if err != nil {
		t.Fatal(err)
	}
	return matches, stderr, string(b)
}

// example is testdata/example built under argmatch.
type example struct {
	tmp, wrapper, rtDir string
	exe, out            string // the program and the file it writes matches to
	dir                 string // the program's directory under testdata
}

// buildExample builds the wrapper and then testdata/example under it with
// the given wrapper flags.
func buildExample(t *testing.T, flags ...string) *example {
	t.Helper()
	return buildIn(t, "example", flags...)
}

// buildIn builds the wrapper and then testdata/<dir> under it with the
// given wrapper flags.
func buildIn(t *testing.T, dir string, flags ...string) *example {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("rt reads /proc/self")
	}
	if testing.Short() {
		t.Skip("builds the standard library without optimizations")
	}
	rtDir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	e := &example{tmp: tmp, wrapper: filepath.Join(tmp, "argmatch"), rtDir: rtDir,
		exe: filepath.Join(tmp, "example"), out: filepath.Join(tmp, "out.txt"), dir: dir}
	run(t, rtDir, "go", "build", "-o", e.wrapper, ".")
	e.build(t, flags...)
	return e
}

// build (re)builds the example under the wrapper with the given flags, and
// returns the go command's stderr.
func (e *example) build(t *testing.T, flags ...string) string {
	t.Helper()
	return e.goBuild(t, nil, flags...)
}

// goBuild runs go build under the wrapper with the given go build flags
// (e.g. -x) and wrapper flags, and returns the go command's stderr.
func (e *example) goBuild(t *testing.T, goFlags []string, flags ...string) string {
	t.Helper()
	toolexec := strings.Join(append([]string{`"` + e.wrapper + `"`,
		"-out", `"` + e.out + `"`, "-rtdir", `"` + e.rtDir + `"`}, flags...), " ")
	args := append(append([]string{"build", "-toolexec", toolexec}, goFlags...), "-o", e.exe, ".")
	_, stderr := runStderr(t, filepath.Join(e.rtDir, "testdata", e.dir), "go", args...)
	return stderr
}

// run runs the example, with env added to its environment, and returns
// the matches it wrote and its stderr.
func (e *example) run(t *testing.T, env ...string) (matches, stderr string) {
	t.Helper()
	raw, stderr := e.runRaw(t, env...)
	return withoutCall(t, raw), stderr
}

// readCSV parses CSV data whose rows can differ in length.
func readCSV(t *testing.T, data string) [][]string {
	t.Helper()
	r := csv.NewReader(strings.NewReader(data))
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		t.Fatalf("not CSV: %v\n%s", err, data)
	}
	return rows
}

// withoutCall returns the CSV matches without the call column, whose IDs
// depend on the order of calls. TestAncestry checks it.
func withoutCall(t *testing.T, matches string) string {
	t.Helper()
	rows := readCSV(t, matches)
	if len(rows) == 0 {
		return matches
	}
	drop := slices.Index(rows[0], "call")
	if drop < 0 {
		t.Fatalf("no call column in header %q", rows[0])
	}
	var b strings.Builder
	w := csv.NewWriter(&b)
	for _, row := range rows {
		w.Write(slices.Delete(row, drop, drop+1))
	}
	w.Flush()
	return b.String()
}

// runRaw is like run, but leaves the call column in.
func (e *example) runRaw(t *testing.T, env ...string) (matches, stderr string) {
	t.Helper()
	cmd := exec.Command(e.exe)
	cmd.Dir = e.tmp
	cmd.Env = append(os.Environ(), env...)
	var errb strings.Builder
	cmd.Stderr = &errb
	got, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v\n%s", e.exe, err, errb.String())
	}
	if string(got) != "done\n" {
		t.Errorf("example printed %q, want %q", got, "done\n")
	}
	data, err := os.ReadFile(e.out)
	if err != nil {
		t.Fatal(err)
	}
	return string(data), errb.String()
}

// run runs a command in dir and returns its stdout, failing the test if
// the command fails.
func run(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	out, _ := runStderr(t, dir, name, args...)
	return out
}

// runStderr is like run, but returns the command's stderr too.
func runStderr(t *testing.T, dir, name string, args ...string) (stdout, stderr string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var errb strings.Builder
	cmd.Stderr = &errb
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, errb.String())
	}
	return string(out), errb.String()
}

// TestMaps checks that maps are decoded from the runtime's map layout:
// small maps, maps big enough for tables, indirect (over 128-byte) keys and
// values, basic and struct keys, nested maps and a map in an interface. The
// expected rows are what reflect's own map iteration found (see the
// reflect-port branch); all entries fit in -maxelems, so the order in which
// entries are walked doesn't matter.
func TestMaps(t *testing.T) {
	if testing.Short() {
		t.Skip("rebuilds the standard library under argmatch")
	}
	rtDir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	wrapper := filepath.Join(tmp, "argmatch")
	run(t, rtDir, "go", "build", "-o", wrapper, ".")
	out := filepath.Join(tmp, "out.txt")
	toolexec := strings.Join([]string{`"` + wrapper + `"`, "-out", `"` + out + `"`, "-rtdir", `"` + rtDir + `"`,
		"-func", "main.(*Holder).F", "-match", "needle", "-maxelems", "100", "-depth", "10"}, " ")
	prog := filepath.Join(tmp, "maps")
	run(t, filepath.Join(rtDir, "testdata", "maps"), "go", "build", "-toolexec", toolexec, "-o", prog, ".")
	run(t, tmp, prog)
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(withoutCall(t, string(data))), "\n")
	slices.Sort(got)
	want := []string{
		`needle,function,expression,types`,
		`needle,main.(*Holder).F,h.Any[-3],main.Holder,map[int8]main.Name (implements interface {}),main.Name`,
		`needle,main.(*Holder).F,h.BigKey[<key 0>],main.Holder,main.Name`,
		`needle,main.(*Holder).F,"h.BigVal[""k""].Name",main.Holder,main.Big,main.Name`,
		`needle,main.(*Holder).F,h.Bools[true].Name,main.Holder,main.Big,main.Name`,
		`needle,main.(*Holder).F,h.Large[-5],main.Holder,main.Name`,
		`needle,main.(*Holder).F,"h.Nested[""outer""][65535]",main.Holder,main.Name`,
		`needle,main.(*Holder).F,h.SK[<key 0>],main.Holder,main.Name`,
		`needle,main.(*Holder).F,"h.Small[""a""]",main.Holder,main.Name`,
		`needle,main.(*Holder).F,"h.Strs<key ""needle"">",main.Holder,main.Name`,
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("matches:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
