package settings

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestByteSize checks how -maxmem sizes are parsed.
func TestByteSize(t *testing.T) {
	for s, want := range map[string]int64{
		"0": 0, "123": 123, "2KB": 2000, "512MB": 512e6, "1GB": 1e9,
		"1KiB": 1024, "3MiB": 3 << 20, "2GiB": 2 << 30, "7B": 7, "1 GiB": 1 << 30,
	} {
		var b ByteSize
		if err := b.Set(s); err != nil || int64(b) != want {
			t.Errorf("Set(%q) = %d, %v; want %d", s, b, err, want)
		}
	}
	for _, s := range []string{"", "x", "-1", "1TB", "1.5GB", "99999999999GiB"} {
		var b ByteSize
		if err := b.Set(s); err == nil {
			t.Errorf("Set(%q) = %d, want an error", s, b)
		}
	}
}

// TestEncode checks that settings survive Encode and Decode.
func TestEncode(t *testing.T) {
	s := Default()
	s.Needles = []string{"a", "b,c", "\"q\"\n"}
	s.IgnoreTypes = []string{"config.Config"}
	s.MaxTime = 10 * time.Second
	s.MaxMem = 1e9
	s.Out = "/out.csv"
	got, err := Decode(s.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if got.Encode() != s.Encode() {
		t.Errorf("Decode(Encode(%+v)) = %+v", s, got)
	}
}

// TestFromEnv checks that environment variables override settings, and
// that a bad value is reported but doesn't stop the others.
func TestFromEnv(t *testing.T) {
	t.Setenv("ARGMATCH_MATCH", "x")
	t.Setenv("ARGMATCH_DEPTH", "20")
	t.Setenv("ARGMATCH_EXACT", "false")
	t.Setenv("ARGMATCH_MAXMEM", "1GB")
	t.Setenv("ARGMATCH_MAXTIME", "nope")
	t.Setenv("ARGMATCH_IGNORETYPES", "a.T, b.U")
	s := Default()
	s.Needles = []string{"old"}
	used, err := s.FromEnv()
	if err == nil {
		t.Error("no error for ARGMATCH_MAXTIME=nope")
	}
	if len(used) != 6 {
		t.Errorf("used = %q, want all 6 variables", used)
	}
	want := Default()
	want.Needles = []string{"x"}
	want.Depth = 20
	want.Exact = false
	want.MaxMem = 1e9
	want.IgnoreTypes = []string{"a.T", "b.U"}
	if s.Encode() != want.Encode() {
		t.Errorf("got %+v, want %+v", s, want)
	}
}

// TestLoadNeedles checks that a -matchfile line's literal \n stands for a
// newline, and the other lines are used as is.
func TestLoadNeedles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "matches.txt")
	data := "# comment\nplain\n\n-----BEGIN CERT-----\\nAAA\\n-----END CERT-----\\n\nprombench-(\\d+)\r\nplain\n"
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := LoadNeedles("m", path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"m", "plain", "-----BEGIN CERT-----\nAAA\n-----END CERT-----\n", `prombench-(\d+)`}
	if !slices.Equal(got, want) {
		t.Errorf("LoadNeedles: %q, want %q", got, want)
	}
}

func TestPlumbing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plumbing.json")
	if err := os.WriteFile(path, []byte(`{"_comment": "x", "runtime": {"net/http": false, "google.golang.org/grpc": true},
		"extra": {"github.com/grpc-ecosystem": ["github.com/grpc-ecosystem"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	patterns, err := LoadPlumbing(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"github.com/grpc-ecosystem/...", "google.golang.org/grpc/...", "net/http"}; !slices.Equal(patterns, want) {
		t.Errorf("LoadPlumbing: %q, want %q", patterns, want)
	}
	for pkg, want := range map[string]bool{
		"net/http": true, "net/http/httputil": false, "google.golang.org/grpc": true,
		"google.golang.org/grpc/internal/transport": true, "google.golang.org/grpcx": false,
		"github.com/grpc-ecosystem/go-grpc-prometheus": true, "k8s.io/client-go/rest": false,
	} {
		if got := IsPlumbing(pkg, patterns); got != want {
			t.Errorf("IsPlumbing(%q) = %t, want %t", pkg, got, want)
		}
	}
	if _, err := LoadPlumbing(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Error("LoadPlumbing of a missing file: no error")
	}
}
