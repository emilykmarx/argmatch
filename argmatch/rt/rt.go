// Package rt is linked into the program being built by argmatch. The
// toolexec wrapper injects a call to Check at the top of each target
// function. Check walks the function's receiver and arguments without
// touching the program's data directly: it reads every value's bytes
// through /proc/self/mem, so a bad pointer or a value that's being written
// gives a read error or wrong bytes, not a crash, and decodes them using
// reflect only for type layout (sizes, field offsets, element types), which
// comes from the binary's read-only type descriptors. Maps are decoded from
// the runtime's map layout (see walkMap).
package rt

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/tools/gopls/conftamer/stacklog"

	"argmatch/settings"
)

// encoded is the program's run-time settings (settings.Settings.Encode),
// set by the wrapper with the linker's -X flag, so that changing them
// doesn't change the compiled packages.
var encoded string

var (
	// current is the settings in use, loaded by the first check (see
	// loadSettings); nil until then.
	current    atomic.Pointer[settings.Settings]
	settingsMu sync.Mutex

	outOnce  sync.Once
	outMu    sync.Mutex
	out      io.Writer     = os.Stderr
	callsOut io.Writer     = os.Stderr // see callsPath
	statsOut io.Writer     = os.Stderr // see statsPath
	nextCall atomic.Uint64             // the last call ID given out (see walker.call)

	active sync.Map // IDs of goroutines running Check, to detect re-entry

	memOnce sync.Once
	memErr  error
	selfMem *os.File
	// typesLo and typesHi bound the executable's read-only mappings, where
	// the type descriptors are. A type pointer read from the program's
	// memory is only used if it's in this range.
	typesLo, typesHi uintptr

	ignored       sync.Map // reflect.Type -> bool: whether its fields are skipped (see skipFields)
	ignoredFields sync.Map // reflect.Type -> map[int]bool: its fields IgnoreTypes names one by one (see skippedFields)
	listedTypes   sync.Map // reflect.Type -> bool: whether IgnoreTypes names it (see listed)

	unmarshalerOnce  sync.Once
	unmarshalerNames map[string]bool // Settings.Unmarshalers
	unmarshalerTypes sync.Map        // reflect.Type -> bool: whether it's one of them (see isUnmarshaler)
	ambiguousOnce    sync.Once
	ambiguousNeedles map[string]bool // Settings.Ambiguous ("<type> @ <needle>")

	lastCheck sync.Map // *uint32 (a function's call counter) -> *atomic.Int64: its last check's time, for CallInterval

	registerMu sync.Mutex
	registered []string // the instrumented functions (see Register)
	chans      []string // the chosen functions' channel parameters (see RegisterChans)
)

// Register records fns as instrumented functions. The wrapper makes each
// instrumented file call it from an init function, so that by the time the
// program's main runs, rt knows every instrumented function, including
// those never called. With Stats, the first check prints them. It may run
// before rt's own initialization, so it uses only zero-valued variables.
//
//go:linkname Register
func Register(fns []string) {
	registerMu.Lock()
	registered = append(registered, fns...)
	registerMu.Unlock()
}

// RegisterChans records the channel parameters of chosen functions (those
// -func or -stacklog names, instrumented or not), each as tab-separated
// fields: function, parameter, direction, element type, and the named types
// in the element type (see chanParams in the wrapper). Like Register, the
// wrapper makes each file call it from an init function. They're written to
// the chans output (see chansPath) when the outputs are opened.
//
//go:linkname RegisterChans
func RegisterChans(params []string) {
	registerMu.Lock()
	chans = append(chans, params...)
	registerMu.Unlock()
}

// Check reports every string in args that equals one of the needles (or,
// if Exact is false, contains one), along with the named types and
// interfaces on the path down to it, as CSV rows (see header). The
// settings (settings.Settings) are loaded by the first call; see
// loadSettings. names[i] is the source name of the parameter whose address
// is boxed in args[i]. Output goes to the file Out, which the first call
// overwrites, or to stderr if Out is "", and so do the calls output
// (callsPath) and the stats output (statsPath: running out of budget, and
// -stats). Errors always go to stderr.
//
// Values are walked Depth levels deep (see walker.walk), and only the first
// MaxElems elements of each array, slice and map and the first MaxFields
// fields of each struct (-1 for all). The fields of the struct types that
// IgnoreLibs and IgnoreTypes select aren't walked (see skipFields). The
// variables captured by closures aren't walked. Walking stops once a check
// has taken MaxTime or the Go heap has grown by MaxMem bytes (0 for no
// limit), and the matches found by then are reported.
//
// calls counts the calls of fn so far (each instrumented function has its
// own counter). Once it reaches MaxCalls, Check returns at once, so later
// calls cost almost nothing. MaxCalls 0 means no limit. If CallInterval is
// set, calls within CallInterval of fn's last check aren't checked either,
// and don't count towards MaxCalls, so the checks are spread out in time.
//
// If guard is set, the target function may be called by Check itself, so
// calls made while checking are ignored. That's only possible for functions
// in the standard library, where rt's dependencies are; finding the
// goroutine ID for the guard is relatively slow.
//
// Checks don't share a lock: each runs on its caller's goroutine, so a slow
// check only delays the call it's checking.
//
// The push linkname lets the injected bodyless declaration in the target
// package (which can't import rt) refer to this function.
//
//go:linkname Check
func Check(calls *uint32, guard bool, fn string, names []string, args []any) {
	s := current.Load()
	if s != nil && !admit(calls, s) {
		return
	}
	if guard || s == nil {
		// Loading the settings calls the standard library too, so mark the
		// goroutine for that as well.
		gid := goid()
		if _, busy := active.LoadOrStore(gid, true); busy {
			return
		}
		defer active.Delete(gid)
	}
	if s == nil {
		settingsMu.Lock()
		if s = current.Load(); s == nil {
			s = loadSettings()
			current.Store(s)
		}
		settingsMu.Unlock()
		if !admit(calls, s) {
			return
		}
	}

	outOnce.Do(func() {
		if s.Out != "" {
			// Overwrite any output from an earlier run.
			for _, f := range []struct {
				w    *io.Writer
				path string
			}{{&out, s.Out}, {&callsOut, callsPath(s.Out)}, {&statsOut, statsPath(s.Out)}} {
				fd, err := os.OpenFile(f.path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
				if err != nil {
					fmt.Fprintf(os.Stderr, "argmatch: %v; writing to stderr instead\n", err)
				} else {
					*f.w = fd
				}
			}
		}
		outMu.Lock()
		writeCSV(out, [][]string{header(s)})
		writeCSV(callsOut, [][]string{callsHeader})
		outMu.Unlock()
		if s.Out != "" {
			writeChans(chansPath(s.Out))
		}
		if s.Stats {
			printRegistered()
		}
	})
	memOnce.Do(memInit)
	if memErr != nil {
		fmt.Fprintf(os.Stderr, "argmatch: %v\n", memErr)
		return
	}

	w := newWalker(s, fn)
	// The check's lines for the stats output (see statsPath): whether it ran
	// out of budget, and with Stats, its stats. They're written together
	// at the end, so that concurrent checks' lines don't interleave.
	var log strings.Builder
	reported := false // whether running out of budget was reported
	for i, arg := range args {
		if w.exceeded != "" {
			fmt.Fprintf(&log, "argmatch: %s: %s; reporting the matches found, which don't include %s\n",
				fn, w.exceeded, strings.Join(names[i:], ", "))
			reported = true
			break
		}
		// arg holds *T, where T is the parameter's static type, so that an
		// interface parameter stays an interface. arg is our own value, so
		// reading its pointer directly is safe; T's bytes are read raw.
		p := reflect.ValueOf(arg)
		if p.Kind() != reflect.Pointer || p.IsNil() {
			continue
		}
		t := p.Type().Elem()
		w.expr = append(w.expr[:0], names[i]...)
		w.walk(t, w.read(p.Pointer(), t.Size()), 0)
	}
	if len(w.rows) > 0 {
		// One write per call, so that calls' rows aren't interleaved.
		outMu.Lock()
		writeCSV(callsOut, [][]string{{w.call, fn, w.ancestry, w.stack}})
		writeCSV(out, w.rows)
		outMu.Unlock()
	}
	if w.exceeded != "" && !reported {
		fmt.Fprintf(&log, "argmatch: %s: %s; reporting the matches found\n", fn, w.exceeded)
	}
	if s.Stats {
		fmt.Fprintf(&log, "argmatch-stats: %s %v reads=%d bytes=%d readErrs=%d maps=%d badMaps=%d badTypes=%d rows=%d\n",
			fn, time.Since(w.started).Round(time.Microsecond), w.reads, w.bytes, w.readErrs, w.maps, w.badMaps, w.badTypes, len(w.rows))
		if ts := w.typeStats(5); len(ts) > 0 {
			fmt.Fprintf(&log, "argmatch-stats-types: %s %s\n", fn, strings.Join(ts, "; "))
		}
	}
	if log.Len() > 0 {
		outMu.Lock()
		io.WriteString(statsOut, log.String())
		outMu.Unlock()
	}
}

// printRegistered prints the instrumented functions registered so far to
// the stats output, one "argmatch-instrumented:" line each, preceded by
// their number.
func printRegistered() {
	registerMu.Lock()
	var b strings.Builder
	fmt.Fprintf(&b, "argmatch-instrumented: %d functions\n", len(registered))
	for _, fn := range registered {
		fmt.Fprintf(&b, "argmatch-instrumented: %s\n", fn)
	}
	registerMu.Unlock()
	outMu.Lock()
	io.WriteString(statsOut, b.String())
	outMu.Unlock()
}

// admit reports whether a call should be checked: whether fewer than
// s.MaxCalls calls have been checked (0 for no limit), and, if
// s.CallInterval is set, the last check was at least that long ago. If so,
// it counts the call in calls.
func admit(calls *uint32, s *settings.Settings) bool {
	// Load first, so the counter stops growing (and can't wrap) once the
	// limit is reached. Concurrent first calls may overshoot the limit
	// slightly. Calls of the function made by Check itself (if it's in the
	// standard library) count too.
	if s.MaxCalls > 0 && atomic.LoadUint32(calls) >= uint32(s.MaxCalls) {
		return false
	}
	if s.CallInterval > 0 {
		v, ok := lastCheck.Load(calls)
		if !ok {
			v, _ = lastCheck.LoadOrStore(calls, new(atomic.Int64))
		}
		last := v.(*atomic.Int64)
		now := time.Now().UnixNano()
		prev := last.Load()
		// Of concurrent calls, only the one that updates last is checked.
		if prev != 0 && now-prev < int64(s.CallInterval) || !last.CompareAndSwap(prev, now) {
			return false
		}
	}
	if s.MaxCalls > 0 {
		atomic.AddUint32(calls, 1)
	}
	return true
}

// loadSettings returns the settings the wrapper linked in (encoded),
// overridden by any ARGMATCH_* environment variables (see
// settings.Settings.FromEnv), and says on stderr which variables it used
// and any it couldn't.
func loadSettings() *settings.Settings {
	s := settings.Default()
	if encoded != "" {
		var err error
		if s, err = settings.Decode(encoded); err != nil {
			fmt.Fprintf(os.Stderr, "argmatch: decoding the linked-in settings: %v\n", err)
			s = settings.Default()
		}
	}
	used, err := s.FromEnv()
	if len(used) > 0 {
		fmt.Fprintf(os.Stderr, "argmatch: settings from the environment: %s\n", strings.Join(used, ", "))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "argmatch: ignoring %v\n", err)
	}
	if !s.IgnoreClosures {
		fmt.Fprintln(os.Stderr, "argmatch: ignoring ARGMATCH_IGNORECLOSURES=false: closures' captured variables can't be checked")
		s.IgnoreClosures = true
	}
	return &s
}

// memInit opens /proc/self/mem and finds the executable's read-only
// mappings in /proc/self/maps.
func memInit() {
	selfMem, memErr = os.Open("/proc/self/mem")
	if memErr != nil {
		return
	}
	exe, err := os.Readlink("/proc/self/exe")
	if err != nil {
		memErr = err
		return
	}
	f, err := os.Open("/proc/self/maps")
	if err != nil {
		memErr = err
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// e.g. "00400000-01a3e000 r--p 00000000 08:02 1234 /bin/prometheus"
		fields := strings.Fields(sc.Text())
		if len(fields) < 6 || fields[5] != exe || !strings.HasPrefix(fields[1], "r") || fields[1][1] == 'w' {
			continue
		}
		lo, hi, _ := strings.Cut(fields[0], "-")
		l, err1 := strconv.ParseUint(lo, 16, 64)
		h, err2 := strconv.ParseUint(hi, 16, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		if typesLo == 0 || uintptr(l) < typesLo {
			typesLo = uintptr(l)
		}
		if uintptr(h) > typesHi {
			typesHi = uintptr(h)
		}
	}
	if typesHi == 0 {
		memErr = fmt.Errorf("no read-only mapping of %s in /proc/self/maps", exe)
	}
}

func writeCSV(out io.Writer, rows [][]string) {
	var buf bytes.Buffer
	c := csv.NewWriter(&buf)
	c.WriteAll(rows)
	out.Write(buf.Bytes())
}

// header returns the names of the output's columns. call identifies the
// call that found the match, described in the calls output (see callsPath).
// Each row has one more column per step of the path from the argument down
// to the match: a named type, or an interface ("concrete (implements
// interface)"). Rows have different lengths, so the last header names the
// first of them. With exact matching the haystack column is left out, since
// it would always equal the needle.
func header(s *settings.Settings) []string {
	h := []string{"needle"}
	if !s.Exact {
		h = append(h, "haystack")
	}
	return append(h, "function", "expression", "call", "types")
}

// callsHeader names the columns of the calls output: one row per call that
// found matches, written before them, giving its call ID and the goroutine
// that made it (see splitStack).
var callsHeader = []string{"call", "function", "ancestry", "stack"}

// chansHeader is the header of the chans output (see RegisterChans).
var chansHeader = []string{"function", "parameter", "direction", "element", "named_types"}

// writeChans writes the registered channel parameters to path, as CSV,
// overwriting it. Without an output file (Out), they aren't written.
func writeChans(path string) {
	fd, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "argmatch: %v; no chans output\n", err)
		return
	}
	defer fd.Close()
	registerMu.Lock()
	rows := [][]string{chansHeader}
	for _, c := range chans {
		rows = append(rows, strings.Split(c, "\t"))
	}
	registerMu.Unlock()
	writeCSV(fd, rows)
}

// chansPath returns the file the chans output goes to when the matches go
// to out: out with ".chans" before its extension (matches.chans.csv).
func chansPath(out string) string {
	ext := filepath.Ext(out)
	return strings.TrimSuffix(out, ext) + ".chans" + ext
}

// statsPath returns the file the stats output goes to when the matches go to
// out: out with its extension replaced by ".stats.log" (matches.stats.log for
// matches.csv). It has, for each check, a line if it ran out of budget
// (-maxtime, -maxmem) and with Stats its stats lines, and with Stats, the
// instrumented functions first. They'd otherwise go to stderr, which is the
// program's log: a check per instrumented call adds up (2026-11-29: 6 of
// Grafana's 10 MB pod log in a run, near kubelet's 10 MB rotation). Without
// an output file, they go to stderr.
func statsPath(out string) string {
	return strings.TrimSuffix(out, filepath.Ext(out)) + ".stats.log"
}

// callsPath returns the file the calls output goes to when the matches go to
// out: out with ".calls" before its extension (matches.calls.csv for
// matches.csv). Without an output file, both go to stderr.
func callsPath(out string) string {
	ext := filepath.Ext(out)
	return strings.TrimSuffix(out, ext) + ".calls" + ext
}

// goroutineStack returns runtime.Stack's output for the calling goroutine,
// whole.
func goroutineStack() string {
	buf := make([]byte, 64<<10)
	for {
		n := runtime.Stack(buf, false)
		if n < len(buf) {
			return string(buf[:n])
		}
		buf = make([]byte, 2*len(buf))
	}
}

// splitStack splits s, runtime.Stack's output for one goroutine, into the
// goroutine's ancestry and its stack, and leaves out the frames at the top
// of the stack whose function skip reports true (the caller's own logging
// frames).
//
// The ancestry is the goroutine's ID line without its state ("goroutine 8"),
// followed by the rest of s from its "created by" line: where the goroutine
// was created, and, with GODEBUG=tracebackancestors=N, the stacks of its
// ancestors when they created their children ("[originating from goroutine
// 7]:" sections). It's the same at every point in the goroutine, so it can
// be used to join records made in the same goroutine. The stack is s's
// first line and the frames before "created by", i.e. what the goroutine is
// running.
//
// The ConfTamer patch to net/http (conftamer/contexttrack/go-inlibrary.patch,
// conftamerSplitStack) splits its events' stacks in the same way, so the
// ancestries in the two outputs can be compared; keep the two in step.
func splitStack(s string, skip func(fn string) bool) (ancestry, stack string) {
	first, rest, _ := strings.Cut(s, "\n")
	id, _, _ := strings.Cut(first, " [")
	frames, lineage := rest, ""
	if i := strings.Index("\n"+rest, "\ncreated by "); i >= 0 {
		frames, lineage = rest[:i], rest[i:]
	}
	// Each frame is a function line, e.g. "main.f(0x1, ...)", then a file
	// line.
	for frames != "" {
		fn, after, _ := strings.Cut(frames, "\n")
		if i := strings.LastIndex(fn, "("); i >= 0 {
			fn = fn[:i]
		}
		if !skip(fn) {
			break
		}
		_, frames, _ = strings.Cut(after, "\n")
	}
	ancestry = id
	if lineage = strings.TrimRight(lineage, "\n"); lineage != "" {
		ancestry += "\n" + lineage
	}
	return ancestry, first + "\n" + strings.TrimRight(frames, "\n")
}

// isRT reports whether fn, a function named as in a stack trace, is in this
// package (Check, the walker), which the instrumented function called.
func isRT(fn string) bool {
	return strings.HasPrefix(fn, "argmatch/rt.")
}

const (
	ptrSize = 8
	// maxStringLen bounds how much of a string or byte slice is read, so a
	// garbage length from a torn read can't make us read gigabytes.
	maxStringLen = 1 << 20
	// maxSliceBytes bounds one read of a slice's elements, for the same
	// reason.
	maxSliceBytes = 64 << 20
	// heapCheckReads is how often (in reads) the heap size is checked for
	// MaxMem. Reading it costs about as much as half a read of
	// /proc/self/mem; the clock is checked on every read.
	heapCheckReads = 16
	// maxRead is the most bytes one read takes: a type can be far larger
	// than its value, e.g. bbolt's DB.data, a *[0xFFFFFFFFFFFF]byte over its
	// mmap (etcd), which would otherwise be allocated whole and crash.
	maxRead = 1 << 26
)

// A walker walks one call's arguments, reading their bytes through
// /proc/self/mem. expr and path are stacks: each level of the walk appends
// to them, and truncates them back when done.
type walker struct {
	*settings.Settings
	fn string

	expr []byte // source expression of the current value, e.g. o.P.Name
	path []step // named types and interfaces on the path to it
	rows [][]string

	// The call's ID, unique in the process, and its goroutine (see
	// splitStack), found when the first match is reported.
	call, ancestry, stack string

	// The budget (MaxTime, MaxMem). Once exceeded is set, every read fails.
	started  time.Time
	deadline time.Time // zero for no limit
	baseHeap int64
	exceeded string // why the budget ran out, or "" if it hasn't

	reads, bytes, readErrs, maps, badMaps, badTypes int

	// With Stats: the reads and bytes read, by the nearest named type (or
	// interface) on the path to what was read (where).
	typeReads map[string]*[2]int

	// probing is set while walking a value of an unmarshaler type (see
	// probe), and probeHit once that value has held a match: every read
	// then fails, so the walk unwinds without reading more.
	probing, probeHit bool
	probeNeedle       string // the needle of probeHit's match
	probeType         string // the type of the value being probed (typeName), for ambiguous
	typeRows          int    // the type rows reported (see probe)
}

// where names the nearest named type (or interface, with its concrete type)
// on the path to the value being walked, as the matches' types column does.
func (w *walker) where() string {
	if len(w.path) == 0 {
		return "(a parameter's own value)"
	}
	return w.path[len(w.path)-1].String()
}

// at says where the walk is, for a message about stopping there: the current
// expression and where's type, e.g. "at r.cfg.Host, in k8s.io/client-go/rest.Config".
func (w *walker) at() string {
	return fmt.Sprintf("at %s, in %s", w.expr, w.where())
}

// typeStats returns the types that took the most bytes (typeReads), at most
// n, as "type reads=R bytes=B" each.
func (w *walker) typeStats(n int) []string {
	keys := make([]string, 0, len(w.typeReads))
	for k := range w.typeReads {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if c := w.typeReads[b][1] - w.typeReads[a][1]; c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	var out []string
	for _, k := range keys[:min(n, len(keys))] {
		out = append(out, fmt.Sprintf("%s reads=%d bytes=%d", k, w.typeReads[k][0], w.typeReads[k][1]))
	}
	return out
}

func newWalker(s *settings.Settings, fn string) *walker {
	w := &walker{Settings: s, fn: fn, started: time.Now()}
	if s.MaxTime > 0 {
		w.deadline = w.started.Add(s.MaxTime)
	}
	if s.MaxMem > 0 {
		w.baseHeap = heapBytes()
	}
	return w
}

// A step is a named type on the path to a match, or an interface (typ) with
// its concrete type.
type step struct {
	typ, concrete reflect.Type
}

func (s step) String() string {
	if s.concrete != nil {
		return typeName(s.concrete) + " (implements " + typeName(s.typ) + ")"
	}
	return typeName(s.typ)
}

// heapSample is reused to read the heap size.
var heapSample = []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}

// heapBytes returns the bytes of heap objects: live ones, and dead ones the
// garbage collector hasn't freed yet. It covers the whole program, not just
// this check.
func heapBytes() int64 {
	metrics.Read(heapSample)
	if heapSample[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return int64(heapSample[0].Value.Uint64())
}

// read returns size bytes at addr, or nil if they can't be read or the
// budget has run out.
func (w *walker) read(addr uintptr, size uintptr) []byte {
	if w.exceeded != "" || w.probeHit {
		return nil
	}
	if !w.deadline.IsZero() {
		if now := time.Now(); now.After(w.deadline) {
			w.exceeded = fmt.Sprintf("stopped at -maxtime after %v %s", now.Sub(w.started).Round(time.Millisecond), w.at())
			return nil
		}
	}
	if w.MaxMem > 0 && w.reads%heapCheckReads == 0 {
		// The heap's growth covers the whole program, and only changes a
		// span at a time; the bytes this check has read are what it has
		// allocated for values, so count whichever is larger.
		if grown := max(heapBytes()-w.baseHeap, int64(w.bytes)); grown > w.MaxMem {
			w.exceeded = fmt.Sprintf("stopped at -maxmem after using %d MB in %v %s",
				grown/1e6, time.Since(w.started).Round(time.Millisecond), w.at())
			return nil
		}
	}
	if size == 0 {
		return []byte{}
	}
	if size > maxRead {
		w.readErrs++
		return nil
	}
	b := make([]byte, size)
	w.reads++
	n, err := selfMem.ReadAt(b, int64(addr))
	w.bytes += n
	if w.Stats {
		if w.typeReads == nil {
			w.typeReads = map[string]*[2]int{}
		}
		k := w.where()
		if w.typeReads[k] == nil {
			w.typeReads[k] = &[2]int{}
		}
		w.typeReads[k][0]++
		w.typeReads[k][1] += n
	}
	if err != nil || uintptr(n) != size {
		w.readErrs++
		return nil
	}
	return b
}

func word(b []byte) uintptr { return uintptr(binary.LittleEndian.Uint64(b)) }

// typeAt returns the type whose descriptor is at p, if p is in the
// executable's read-only mappings and aligned. That rules out most garbage
// pointers (e.g. from a freed and reused object), but not all: a garbage
// pointer that happens to point into read-only data that isn't a type
// descriptor can make reflect read nonsense, and crash the program with a
// fault or a runtime throw. That's the one way left for this walker to
// crash the program; it hasn't been seen.
func (w *walker) typeAt(p uintptr) (reflect.Type, bool) {
	if p < typesLo || p >= typesHi || p%ptrSize != 0 {
		w.badTypes++
		return nil, false
	}
	var e any
	(*[2]uintptr)(unsafe.Pointer(&e))[0] = p
	return reflect.TypeOf(e), true
}

// isDirectIface reports whether an interface holding a t holds the value
// itself in its data word rather than a pointer to it: pointer-shaped types,
// as the compiler decides (cmd/compile/internal/types.IsDirectIface).
func isDirectIface(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.UnsafePointer, reflect.Map, reflect.Chan, reflect.Func:
		return true
	case reflect.Array:
		return t.Len() == 1 && isDirectIface(t.Elem())
	case reflect.Struct:
		return t.NumField() == 1 && isDirectIface(t.Field(0).Type)
	}
	return false
}

// walk checks the value of type t whose bytes are b (nil if unreadable)
// and what it contains, adding t to the path if it's a named type or an
// interface. level counts nesting the way delve does when loading a
// variable with MaxVariableRecurse = Depth, which is what -depth meant when
// argmatch used delve:
//   - a struct's fields and a map's keys and values are walked only while
//     level <= Depth, and are one level deeper; a struct's scalar fields
//     (isScalar) are walked before its others;
//   - an array's or slice's elements are always walked, one level deeper;
//   - a pointer's target is at the same level, unless it's a pointer or an
//     interface, which are one level deeper (and a pointer target is only
//     walked while level <= Depth);
//   - an interface's dynamic value is at the same level, walked only while
//     level <= Depth;
//   - strings are always checked.
func (w *walker) walk(t reflect.Type, b []byte, level int) {
	if b == nil {
		return
	}
	n := len(w.path)
	defer func() { w.path = w.path[:n] }()
	switch {
	case t.Kind() == reflect.Interface:
		tab, data := word(b), word(b[ptrSize:])
		if tab == 0 || level > w.Depth {
			return
		}
		typ := tab
		if t.NumMethod() > 0 {
			// tab is an *abi.ITab: Inter, then Type.
			itab := w.read(tab+ptrSize, ptrSize)
			if itab == nil {
				return
			}
			typ = word(itab)
		}
		dt, ok := w.typeAt(typ)
		if !ok {
			return
		}
		var val []byte
		if isDirectIface(dt) {
			val = b[ptrSize : 2*ptrSize]
		} else {
			val = w.read(data, dt.Size())
		}
		// Report the interface together with its dynamic type, then
		// continue below the dynamic value so it isn't reported twice.
		w.path = append(w.path, step{t, dt})
		w.walkValue(dt, val, level)
		return
	case isNamed(t):
		w.path = append(w.path, step{typ: t})
	}
	w.walkValue(t, b, level)
}

// walkValue checks the value of type t whose bytes are b, whose type is
// already accounted for in the path, then walks its contents.
func (w *walker) walkValue(t reflect.Type, b []byte, level int) {
	if b == nil {
		return
	}
	if !w.probing && w.isUnmarshaler(t) {
		w.probe(t, b, level)
		return
	}
	if s, ok := w.stringValue(t, b); ok {
		if len(w.path) > 0 {
			for _, needle := range w.Needles {
				if w.matches(s, needle) {
					w.report(s, needle)
				}
			}
		}
		return
	}
	n := len(w.expr)
	defer func() { w.expr = w.expr[:n] }()
	switch t.Kind() {
	case reflect.Pointer:
		p := word(b)
		if p == 0 {
			return
		}
		e := t.Elem()
		switch e.Kind() {
		case reflect.Interface:
			w.walk(e, w.read(p, e.Size()), level+1)
		case reflect.Pointer:
			if level <= w.Depth {
				w.walk(e, w.read(p, e.Size()), level+1)
			}
		default:
			w.walk(e, w.read(p, e.Size()), level)
		}
	case reflect.Struct:
		if level > w.Depth || w.skipFields(t) {
			return
		}
		// Scalar fields first, then the rest, each in declaration order: a
		// check stopped by -maxtime or -maxmem has then seen a struct's own
		// values before whatever its other fields lead to (e.g. a large
		// client in an earlier field).
		skipped := w.skippedFields(t)
		for _, scalars := range []bool{true, false} {
			for i := range t.NumField() {
				if w.MaxFields >= 0 && i >= w.MaxFields {
					break
				}
				f := t.Field(i)
				if isScalar(f.Type) != scalars || skipped[i] {
					continue
				}
				w.expr = append(append(w.expr[:n], '.'), f.Name...)
				w.walk(f.Type, b[f.Offset:f.Offset+f.Type.Size()], level+1)
			}
		}
	case reflect.Map:
		if level <= w.Depth && word(b) != 0 && !w.listed(t) {
			w.walkMap(t, word(b), level)
		}
	case reflect.Array:
		e := t.Elem()
		for i := range min(t.Len(), w.MaxElems) {
			off := uintptr(i) * e.Size()
			w.expr = append(strconv.AppendInt(append(w.expr[:n], '['), int64(i), 10), ']')
			w.walk(e, b[off:off+e.Size()], level+1)
		}
	case reflect.Slice:
		e := t.Elem()
		p, length := word(b), int(word(b[ptrSize:]))
		if p == 0 || length <= 0 || e.Size() == 0 || w.listed(t) {
			return
		}
		count := min(length, w.MaxElems, int(maxSliceBytes/e.Size()))
		if count <= 0 {
			return
		}
		elems := w.read(p, uintptr(count)*e.Size())
		if elems == nil {
			return
		}
		for i := range count {
			off := uintptr(i) * e.Size()
			w.expr = append(strconv.AppendInt(append(w.expr[:n], '['), int64(i), 10), ']')
			w.walk(e, elems[off:off+e.Size()], level+1)
		}
	}
}

// matches reports whether s matches needle.
func (w *walker) matches(s, needle string) bool {
	if w.Exact {
		return s == needle
	}
	return strings.Contains(s, needle)
}

func (w *walker) report(val, needle string) {
	if w.probeHit {
		return
	}
	w.addRow(needleColumn(needle), val)
	if w.probing && !w.ambiguous(needle) {
		w.probeHit, w.probeNeedle = true, needle
	}
}

// ambiguous reports whether needle can't say where in the config the value
// being probed is (Settings.Ambiguous for its type, by its full name or, for
// a generic type, its name without type arguments), so its match doesn't
// end the probe.
func (w *walker) ambiguous(needle string) bool {
	if len(w.Ambiguous) == 0 {
		return false
	}
	ambiguousOnce.Do(func() {
		ambiguousNeedles = map[string]bool{}
		for _, a := range w.Ambiguous {
			ambiguousNeedles[a] = true
		}
	})
	base, _, _ := strings.Cut(w.probeType, "[")
	return ambiguousNeedles[w.probeType+" @ "+needle] || ambiguousNeedles[base+" @ "+needle]
}

// probe walks a value of type t, one of the config's types (Unmarshalers,
// e.g. Prometheus' TLSConfig), whose bytes are b, only until it holds a
// match (reported as usual), then reports the value itself: a row whose
// needle column is UnmarshalerPrefix, t's name, " @ " and that match's
// needle (e.g. "argmatch-unmarshaler:github.com/prometheus/common/
// config.TLSConfig @ ccfg-remote-write-tls-config-server-name"), with its expression
// and the types column as for a match. Which config keys the value holds is
// then known from the config's keys: the needle's key says where in the
// config the value is (e.g. remote_write.tls_config, not another
// TLSConfig), and the config's types which of its keys are under t there
// (paramtrack's step 7 expands the row), so the rest of it needn't be
// walked. A value with no match isn't reported: it may not come from the
// config (e.g. a default TLSConfig the program builds). The types inside
// it, unmarshaler types too, are walked as any others until the match, so
// a type row's type is the outermost unmarshaler type on its path.
//
// A match of a needle the match file says is ambiguous for t
// (Settings.Ambiguous: its config keys put a value of t in several places,
// e.g. a TLSConfig holding a CA file several of the config's TLS configs
// have) is reported as usual, but the walk goes on, to the next match. A
// value with only such matches isn't reported: where it is can't be told.
func (w *walker) probe(t reflect.Type, b []byte, level int) {
	w.probing, w.probeType = true, typeName(t)
	defer func() { w.probing, w.probeHit, w.probeNeedle, w.probeType = false, false, "", "" }()
	w.walkValue(t, b, level)
	if !w.probeHit {
		return
	}
	w.addRow(settings.UnmarshalerPrefix+typeName(t)+" @ "+needleColumn(w.probeNeedle), "")
	w.typeRows++
}

// addRow adds an output row (see header) for the current expression and
// path, with needle in the needle column (and val as the haystack, without
// Exact).
func (w *walker) addRow(needle, val string) {
	r := []string{needle}
	if !w.Exact {
		r = append(r, escape(val))
	}
	if w.call == "" {
		w.call = strconv.FormatUint(nextCall.Add(1), 10)
		w.ancestry, w.stack = splitStack(goroutineStack(), isRT)
	}
	r = append(r, w.fn, string(w.expr), w.call)
	for _, s := range w.path {
		r = append(r, s.String())
	}
	w.rows = append(w.rows, r)
}

// skipFields reports whether the fields of struct type t aren't walked:
// with IgnoreLibs, if its package is in the standard library or generic
// message plumbing (Plumbing: settings.IsPlumbing), unless it's one of the
// config's types (Unmarshalers, e.g. github.com/prometheus/common/config's,
// which are plumbing), and if it's in IgnoreTypes, each a full type name or its end after a slash
// (config.Config for github.com/prometheus/prometheus/config.Config).
func (w *walker) skipFields(t reflect.Type) bool {
	if !isNamed(t) || !w.IgnoreLibs && len(w.IgnoreTypes) == 0 {
		return false
	}
	if skip, ok := ignored.Load(t); ok {
		return skip.(bool)
	}
	name := typeName(t)
	// A generic type's arguments may contain slashes and dots too.
	base, _, _ := strings.Cut(name, "[")
	pkg := stacklog.Pkg(base)
	skip := w.IgnoreLibs && (isStdPkg(pkg) || settings.IsPlumbing(pkg, w.Plumbing)) && !w.isUnmarshaler(t)
	for _, it := range w.IgnoreTypes {
		skip = skip || name == it || base == it || strings.HasSuffix(name, "/"+it) || strings.HasSuffix(base, "/"+it)
	}
	ignored.Store(t, skip)
	return skip
}

// listed reports whether IgnoreTypes names t (a full type name or its end
// after a slash, as in skipFields): for a named map or slice type, e.g.
// Alertmanager's notify.RoutingStage (map[string]Stage), whose elements
// then aren't walked. (Not -ignorelibs: a library's named maps and slices,
// e.g. net/http.Header, can hold config values.)
func (w *walker) listed(t reflect.Type) bool {
	if len(w.IgnoreTypes) == 0 || !isNamed(t) {
		return false
	}
	if v, ok := listedTypes.Load(t); ok {
		return v.(bool)
	}
	name := typeName(t)
	base, _, _ := strings.Cut(name, "[")
	is := false
	for _, it := range w.IgnoreTypes {
		is = is || name == it || base == it || strings.HasSuffix(name, "/"+it) || strings.HasSuffix(base, "/"+it)
	}
	listedTypes.Store(t, is)
	return is
}

// skippedFields returns the fields of struct type t (by index) that
// IgnoreTypes names one by one, as <type>.<field> with the type as in
// skipFields: e.g. go.etcd.io/bbolt.DB.dataref (bbolt's memory-mapped
// database file, but not the rest of its DB, which holds config values).
func (w *walker) skippedFields(t reflect.Type) map[int]bool {
	if len(w.IgnoreTypes) == 0 || !isNamed(t) {
		return nil
	}
	if v, ok := ignoredFields.Load(t); ok {
		return v.(map[int]bool)
	}
	name := typeName(t)
	base, _, _ := strings.Cut(name, "[")
	var out map[int]bool
	for _, it := range w.IgnoreTypes {
		i := strings.LastIndex(it, ".")
		if i < 0 {
			continue
		}
		tn, fn := it[:i], it[i+1:]
		if name != tn && base != tn && !strings.HasSuffix(name, "/"+tn) && !strings.HasSuffix(base, "/"+tn) {
			continue
		}
		if f, ok := t.FieldByName(fn); ok && len(f.Index) == 1 {
			if out == nil {
				out = map[int]bool{}
			}
			out[f.Index[0]] = true
		}
	}
	ignoredFields.Store(t, out)
	return out
}

// isUnmarshaler reports whether t is one of the config's types
// (Unmarshalers), by its full name, or for a generic type, its name
// without type arguments.
func (w *walker) isUnmarshaler(t reflect.Type) bool {
	if len(w.Unmarshalers) == 0 || !isNamed(t) {
		return false
	}
	if is, ok := unmarshalerTypes.Load(t); ok {
		return is.(bool)
	}
	unmarshalerOnce.Do(func() {
		unmarshalerNames = map[string]bool{}
		for _, u := range w.Unmarshalers {
			unmarshalerNames[u] = true
		}
	})
	name := typeName(t)
	base, _, _ := strings.Cut(name, "[")
	is := unmarshalerNames[name] || unmarshalerNames[base]
	unmarshalerTypes.Store(t, is)
	return is
}

// isStdPkg reports whether pkg is in the standard library, using the go
// command's rule: the first element of the path has no dot. main is the
// exception.
func isStdPkg(pkg string) bool {
	first, _, _ := strings.Cut(pkg, "/")
	return pkg != "main" && !strings.Contains(first, ".")
}

// mapType mirrors internal/abi.MapType, the type descriptor of a map type
// (Go 1.24 and later), which is in the binary's read-only data.
type mapType struct {
	typ                          [48]byte // abi.Type
	key, elem, group, hasher     uintptr
	groupSize, slotSize, elemOff uintptr
	flags                        uint32
}

// Map layout constants from internal/abi and internal/runtime/maps.
const (
	mapIndirectKey  = 1 << 2 // abi.MapIndirectKey: slots hold *key
	mapIndirectElem = 1 << 3 // abi.MapIndirectElem: slots hold *elem
	groupSlots      = 8      // abi.MapGroupSlots
	slotsOffset     = 8      // maps.groupSlotsOffset: slots follow the 8 control bytes
	ctrlEmpty       = 0x80   // a control byte with the top bit set is an empty or deleted slot
	mapHeaderSize   = 32     // maps.Map up to and including dirLen
	tableSize       = 32     // maps.table up to and including groups
	maxDirLen       = 1 << 16
	maxGroups       = 1 << 20
)

// typePtr returns the address of t's type descriptor.
func typePtr(t reflect.Type) uintptr { return (*[2]uintptr)(unsafe.Pointer(&t))[1] }

// mapTypeOf returns the descriptor of map type t, if its layout is the one
// mapType mirrors: its key and elem must be t's.
func mapTypeOf(t reflect.Type) (*mapType, bool) {
	mt := (*mapType)(unsafe.Pointer(typePtr(t)))
	ok := mt.key == typePtr(t.Key()) && mt.elem == typePtr(t.Elem()) &&
		mt.groupSize == slotsOffset+groupSlots*mt.slotSize && mt.elemOff < mt.slotSize
	return mt, ok
}

// walkMap walks the first MaxElems entries of the map of type t whose
// runtime header (internal/runtime/maps.Map) is at addr, in memory order,
// as delve does: a small map (dirLen 0) is one group of 8 slots at dirPtr;
// otherwise dirPtr is an array of dirLen table pointers (several entries
// may share a table), and each table has lengthMask+1 groups. A slot is
// full if its control byte's top bit is clear. A map whose type descriptor
// doesn't have the expected layout (another Go version) is skipped and
// counted in badMaps.
func (w *walker) walkMap(t reflect.Type, addr uintptr, level int) {
	mt, ok := mapTypeOf(t)
	if !ok {
		w.badMaps++
		return
	}
	hdr := w.read(addr, mapHeaderSize)
	if hdr == nil {
		return
	}
	w.maps++
	dirPtr, dirLen := word(hdr[16:]), int(word(hdr[24:]))
	entries := 0
	group := func(g uintptr) bool { // walks group g's full slots; false once MaxElems are done
		b := w.read(g, mt.groupSize)
		if b == nil {
			return w.exceeded == ""
		}
		for i := range uintptr(groupSlots) {
			if b[i]&ctrlEmpty != 0 {
				continue
			}
			if entries >= w.MaxElems {
				return false
			}
			slot := b[slotsOffset+i*mt.slotSize:][:mt.slotSize]
			w.entry(t, mt, slot, entries, level)
			entries++
		}
		return entries < w.MaxElems
	}
	if dirLen == 0 {
		if dirPtr != 0 {
			group(dirPtr)
		}
		return
	}
	if dirLen < 0 || dirLen > maxDirLen {
		w.badMaps++
		return
	}
	dir := w.read(dirPtr, uintptr(dirLen)*ptrSize)
	if dir == nil {
		return
	}
	seen := map[uintptr]bool{}
	for i := range dirLen {
		tab := word(dir[i*ptrSize:])
		if tab == 0 || seen[tab] {
			continue
		}
		seen[tab] = true
		tb := w.read(tab, tableSize)
		if tb == nil {
			continue
		}
		groups, n := word(tb[16:]), word(tb[24:])+1
		if n > maxGroups {
			w.badMaps++
			continue
		}
		for g := range n {
			if !group(groups + g*mt.groupSize) {
				return
			}
		}
	}
}

// entry walks the key and value in a map slot, the i'th entry walked.
func (w *walker) entry(t reflect.Type, mt *mapType, slot []byte, i, level int) {
	kt, et := t.Key(), t.Elem()
	key := slot[:min(kt.Size(), uintptr(len(slot)))]
	if mt.flags&mapIndirectKey != 0 {
		key = w.read(word(slot), kt.Size())
	}
	elem := slot[mt.elemOff:][:min(et.Size(), mt.slotSize-mt.elemOff)]
	if mt.flags&mapIndirectElem != 0 {
		elem = w.read(word(slot[mt.elemOff:]), et.Size())
	}
	if key == nil || uintptr(len(key)) != kt.Size() || elem == nil || uintptr(len(elem)) != et.Size() {
		return
	}
	// Name the entry by its key if it's a basic value, otherwise by its
	// position in memory order.
	n := len(w.expr)
	keyExpr, valExpr := "<key "+strconv.Itoa(i)+">", ""
	if lit, ok := w.keyLiteral(kt, key); ok {
		keyExpr, valExpr = "<key "+lit+">", "["+lit+"]"
	} else {
		valExpr = "[" + keyExpr + "]"
	}
	w.expr = append(w.expr[:n], keyExpr...)
	w.walk(kt, key, level+1)
	w.expr = append(w.expr[:n], valExpr...)
	w.walk(et, elem, level+1)
	w.expr = w.expr[:n]
}

// keyLiteral returns a map key of type t whose bytes are b as a Go literal,
// e.g. "config.file" or 42, if it's a string, integer or bool.
func (w *walker) keyLiteral(t reflect.Type, b []byte) (string, bool) {
	switch t.Kind() {
	case reflect.String:
		s, ok := w.stringValue(t, b)
		return strconv.Quote(s), ok
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(signExtend(b), 10), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		var u uint64
		for i := len(b) - 1; i >= 0; i-- {
			u = u<<8 | uint64(b[i])
		}
		return strconv.FormatUint(u, 10), true
	case reflect.Bool:
		return strconv.FormatBool(b[0] != 0), true
	}
	return "", false
}

// signExtend returns the little-endian signed integer in b.
func signExtend(b []byte) int64 {
	var u uint64
	for i := len(b) - 1; i >= 0; i-- {
		u = u<<8 | uint64(b[i])
	}
	shift := 64 - 8*uint(len(b))
	return int64(u<<shift) >> shift
}

// stringValue returns the contents of a string, byte slice or byte array
// of type t whose bytes are b, reading them if needed (up to maxStringLen).
func (w *walker) stringValue(t reflect.Type, b []byte) (string, bool) {
	switch t.Kind() {
	case reflect.String, reflect.Slice:
		if t.Kind() == reflect.Slice && t.Elem().Kind() != reflect.Uint8 {
			return "", false
		}
		p, length := word(b), int(word(b[ptrSize:]))
		if p == 0 || length <= 0 {
			return "", true
		}
		data := w.read(p, uintptr(min(length, maxStringLen)))
		if data == nil {
			return "", false
		}
		return string(data), true
	case reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return string(b), true
		}
	}
	return "", false
}

// escape returns s with non-printable characters, invalid UTF-8 and
// backslashes escaped as in a Go string literal (e.g. \x00, \n, \\), so
// that a haystack from a binary buffer stays readable text. Printable
// characters, including non-ASCII ones and quotes, are left as is.
// needleColumn is a needle as the output names it: as -matchfile writes it,
// with each newline a literal \n (settings.LoadNeedles).
func needleColumn(needle string) string {
	return strings.ReplaceAll(needle, "\n", `\n`)
}

func escape(s string) string {
	var b strings.Builder
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		switch {
		case r == '"':
			b.WriteByte('"') // CSV quoting takes care of it
		case r == utf8.RuneError && size == 1, r == '\\', !strconv.IsPrint(r):
			q := strconv.Quote(s[:size])
			b.WriteString(q[1 : len(q)-1])
		default:
			b.WriteString(s[:size])
		}
		s = s[size:]
	}
	return b.String()
}

// isNamed reports whether t is a defined type other than a predeclared one,
// e.g. main.ID or net/http.Header, as opposed to string, error or a type
// literal such as []string or *main.Outer.
// isScalar reports whether a field of type t holds a value of its own
// rather than leading to others: a bool, number or string, or a byte slice
// or array (matched like a string).
func isScalar(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128, reflect.String:
		return true
	case reflect.Slice, reflect.Array:
		return t.Elem().Kind() == reflect.Uint8
	}
	return false
}

func isNamed(t reflect.Type) bool {
	return t.Name() != "" && t.PkgPath() != ""
}

// typeName returns t's name with full package paths, e.g. net/http.Header
// or *main.Outer, as DWARF (and so delve) names it.
func typeName(t reflect.Type) string {
	if t.Name() != "" {
		if t.PkgPath() == "" {
			return t.Name() // predeclared
		}
		// Type arguments of generic types are already fully qualified.
		return t.PkgPath() + "." + t.Name()
	}
	switch t.Kind() {
	case reflect.Pointer:
		return "*" + typeName(t.Elem())
	case reflect.Slice:
		return "[]" + typeName(t.Elem())
	case reflect.Array:
		return "[" + strconv.Itoa(t.Len()) + "]" + typeName(t.Elem())
	case reflect.Map:
		return "map[" + typeName(t.Key()) + "]" + typeName(t.Elem())
	case reflect.Chan:
		switch t.ChanDir() {
		case reflect.RecvDir:
			return "<-chan " + typeName(t.Elem())
		case reflect.SendDir:
			return "chan<- " + typeName(t.Elem())
		}
		return "chan " + typeName(t.Elem())
	}
	return t.String() // func, struct and interface literals
}

func goid() int64 {
	var buf [64]byte
	b := bytes.TrimPrefix(buf[:runtime.Stack(buf[:], false)], []byte("goroutine "))
	var id int64
	for _, c := range b {
		if c < '0' || c > '9' {
			break
		}
		id = id*10 + int64(c-'0')
	}
	return id
}
