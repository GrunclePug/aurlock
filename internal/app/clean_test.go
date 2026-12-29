package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func (h *harness) cache(elem ...string) string {
	return filepath.Join(append([]string{h.home, ".cache", "aurlock"}, elem...)...)
}

// put writes size bytes to a file in the cache.
func (h *harness) put(size int, elem ...string) {
	h.t.Helper()
	path := h.cache(elem...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// ls lists a directory in the cache.
func (h *harness) ls(elem ...string) []string {
	h.t.Helper()
	entries, err := os.ReadDir(h.cache(elem...))
	if err != nil && !os.IsNotExist(err) {
		h.t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func (h *harness) wantLs(want []string, elem ...string) {
	h.t.Helper()
	if got := h.ls(elem...); !slices.Equal(got, want) {
		h.t.Errorf("%s has %q, want %q", filepath.Join(elem...), got, want)
	}
}

// source adds an entry to the source array.
func source(entry string) pkgOpt {
	return func(p, i *string) {
		*p = strings.Replace(*p, "source=(", "source=('"+entry+"' ", 1)
		*p = strings.Replace(*p, "sha256sums=(", "sha256sums=('SKIP' ", 1)
		*i = strings.Replace(*i, "\tsource = ", "\tsource = "+entry+"\n\tsource = ", 1)
		*i = strings.Replace(*i, "\tsha256sums = ", "\tsha256sums = SKIP\n\tsha256sums = ", 1)
	}
}

// Installing an update takes the build directory and the old version's
// downloads with it, and nothing else.
func TestInstallCleansUp(t *testing.T) {
	h := newHarness(t)
	vcs, zip := source("foo-src::git+https://git.example.org/foo.git"), source("manual://engine.zip")
	h.publish("foo", "1.0-1", old, vcs, zip)
	if code, stdout, stderr := h.run("foo\n", true, "install", "foo"); code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	h.wantLs([]string{}, "build")
	h.wantLs([]string{"foo-1.0-1-x86_64.pkg.tar.zst"}, "pkg", "foo")

	h.put(3<<20, "src", "foo", "foo-1.0.tar.gz")
	h.put(1<<20, "src", "foo", "foo-1.1.tar.gz")
	h.put(10, "src", "foo", "foo-src", "HEAD")
	h.put(10, "src", "foo", "engine.zip")
	h.put(2048, "src", "foo", "my-notes.txt")
	h.put(10, "src", "other", "other-1.0.tar.gz")
	h.publish("foo", "1.1-1", old, vcs, zip)

	// Not while something can still go wrong.
	all := []string{"engine.zip", "foo-1.0.tar.gz", "foo-1.1.tar.gz", "foo-src", "my-notes.txt"}
	for _, fail := range []string{"fetch-fails", "build-fails", "install-fails"} {
		h.write(fail, "error: failed\n")
		if code, stdout, _ := h.run("foo\n", true, "upgrade"); code != 1 || strings.Contains(stdout, "removed") {
			t.Errorf("%s: exit %d\n%s", fail, code, stdout)
		}
		os.Remove(filepath.Join(h.state, fail))
		h.wantLs(all, "src", "foo")
		h.wantLs([]string{"foo"}, "build")
	}

	code, stdout, stderr := h.run("", true, "upgrade")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, ":: removed old sources of foo (3.0 MB)\n:: "+h.cache("src", "foo")+" has other files that foo doesn't use (2.0 KB): see aurlock clean\n") {
		t.Errorf("stdout:\n%s", stdout)
	}
	h.wantLs([]string{"engine.zip", "foo-1.1.tar.gz", "foo-src", "my-notes.txt"}, "src", "foo")
	h.wantLs([]string{"other-1.0.tar.gz"}, "src", "other")
	h.wantLs([]string{}, "build")
	h.wantLs([]string{"foo-1.1-1-x86_64.pkg.tar.zst"}, "pkg", "foo")
}

// Without asking, only what the replaced version downloaded goes: not a file
// the package once asked the owner for, nor one that only a version aurlock
// never installed would have downloaded.
func TestCleanUpKeepsPlacedFiles(t *testing.T) {
	h := newHarness(t)
	// Placed before the first install.
	h.put(10, "src", "foo", "never-installed.zip")
	h.publish("foo", "0.9-1", old, source("never-installed.zip::https://dl.example.org/x"))
	// The NUL makes this one binary to git.
	h.publish("foo", "0.9.1-1", old, source("manual://engine-1.zip"), func(_, i *string) { *i += "# \x00\n" })
	c1 := h.publish("foo", "1.0-1", old, source("engine-1.zip::https://dl.example.org/y"), func(_, i *string) {
		// Nothing downloads this on another architecture.
		*i = strings.Replace(*i, "\n\npkgname", "\n\tsource_mips = mips.zip::https://dl.example.org/z\n\tsha256sums_mips = SKIP\n\npkgname", 1)
	})
	h.approve("foo", c1, "1.0-1", false)
	if code, _, stderr := h.run("", false, "install", "foo"); code != 0 {
		t.Fatal(stderr)
	}
	h.put(10, "src", "foo", "engine-1.zip")
	h.put(10, "src", "foo", "mips.zip")
	h.put(10, "src", "foo", "foo-1.0.tar.gz")
	h.publish("foo", "1.2-1", old, source("manual://engine-2.zip"))
	if code, stdout, stderr := h.run("foo\n", true, "upgrade"); code != 0 || !strings.Contains(stdout, " has other files that foo doesn't use (30 B)") {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	h.wantLs([]string{"engine-1.zip", "mips.zip", "never-installed.zip"}, "src", "foo")
	// Nor does clean offer the other architecture's file as a download. The
	// never installed version is in the history of an approved one, though.
	if code, stdout, _ := h.run("", false, "clean"); code != 2 || !strings.Contains(stdout[strings.Index(stdout, "not in use either"):], "src/foo/mips.zip") {
		t.Errorf("exit %d\n%s", code, stdout)
	}
}

func TestUnusedSources(t *testing.T) {
	dir := t.TempDir()
	for _, tt := range []struct {
		file        string
		used, past  []string
		old, byHand bool
	}{
		{"a.zip", nil, []string{"https://x.org/a.zip"}, true, false},
		{"a.zip", []string{"https://x.org/a.zip"}, []string{"https://x.org/a.zip"}, false, false},
		{"a.zip", nil, nil, false, true},
		{"a.zip", nil, []string{"https://x.org/a.zip", "manual://a.zip"}, false, true},
		{"a.zip", nil, []string{"a.zip"}, false, true},
		// The same file under another spelling, or in a directory.
		{"a.zip", []string{"./a.zip::manual://a.zip"}, []string{"https://x.org/a.zip"}, false, false},
		{"a.zip", nil, []string{"https://x.org/a.zip", ".//a.zip::manual://a.zip"}, false, true},
		{"sub", []string{"sub/a.zip::https://x.org/a.zip"}, []string{"sub::git+https://x.org/sub"}, false, false},
		{"sub", nil, []string{"sub/a.zip::https://x.org/a.zip"}, false, true},
		{"a.zip", nil, []string{"../a.zip::https://x.org/a.zip"}, false, true},
		{"a.zip", []string{"../foo/a.zip::manual://a.zip"}, []string{"https://x.org/a.zip"}, false, false},
		{".part", nil, []string{"https://x.org/"}, false, true},
		// Interrupted downloads.
		{"a.zip.part", nil, []string{"https://x.org/a.zip"}, true, false},
		{"a.zip.part", []string{"https://x.org/a.zip"}, nil, false, false},
		{"a.zip.part", nil, []string{"https://x.org/a.zip", "manual://a.zip.part"}, false, true},
		{"a.zip.part", nil, []string{"https://x.org/a.zip.part", "manual://a.zip"}, false, true},
	} {
		path := filepath.Join(dir, tt.file)
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		used, past := newSources(), newSources()
		used.add(tt.used...)
		past.add(tt.past...)
		old, byHand, err := unusedSources(dir, used, past)
		if err != nil || (len(old) == 1) != tt.old || (len(byHand) == 1) != tt.byHand {
			t.Errorf("%s, used %q, past %q: old %v, by hand %v, %v", tt.file, tt.used, tt.past, old, byHand, err)
		}
		os.Remove(path)
	}
	// makepkg makes no directory of that name.
	if err := os.Mkdir(filepath.Join(dir, "a.zip.part"), 0o755); err != nil {
		t.Fatal(err)
	}
	past := newSources()
	past.add("https://x.org/a.zip")
	if old, byHand, err := unusedSources(dir, newSources(), past); err != nil || len(old) != 0 || len(byHand) != 1 {
		t.Errorf("a.zip.part/: old %v, by hand %v, %v", old, byHand, err)
	}
}

// cleanHarness has foo 1.1-1 installed, bar known but not installed, and
// something of everything in the cache.
func cleanHarness(t *testing.T) *harness {
	h := newHarness(t)
	h.publish("foo", "1.0-1", old)
	bar := h.publish("bar", "1.0-1", old, source("manual://engine.zip"))
	if code, stdout, stderr := h.run("\nn\n", true, "install", "foo", "bar"); code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	h.publish("foo", "1.1-1", old)
	if code, stdout, stderr := h.run("\n", true, "upgrade"); code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	h.put(1<<20, "src", "foo", "foo-1.0.tar.gz")
	h.put(1<<20, "src", "foo", "foo-1.1.tar.gz")
	h.put(10, "src", "foo", "by-hand.zip")
	h.put(1<<20, "build", "foo", "src", "x.o")
	h.put(1<<20, "src", "bar", "bar-1.0.tar.gz")
	h.put(10, "src", "bar", "engine.zip")
	h.put(1<<20, "pkg", "bar", "bar-1.0-1-x86_64.pkg.tar.zst")
	// A removed package keeps its approval.
	h.approve("bar", bar, "1.0-1", false)
	return h
}

const (
	cleanFirst = "    1.0 MB  pkg/bar  (not installed)\n" +
		"    1.0 MB  src/bar/bar-1.0.tar.gz  (not installed)\n" +
		"    1.0 MB  build/foo\n" +
		"    1.0 MB  src/foo/foo-1.0.tar.gz\n"
	cleanSecond = "      10 B  src/bar/engine.zip  (not installed)\n" +
		"      10 B  src/foo/by-hand.zip\n"
)

func TestClean(t *testing.T) {
	for _, tt := range []struct {
		name, in string
		foo, bar []string
		build    []string
		freed    string
		pkgBar   bool
	}{
		{"enter twice", "\n\n", []string{"by-hand.zip", "foo-1.1.tar.gz"}, []string{"engine.zip"}, []string{}, "freed 4.0 MB\n", false},
		{"yes twice", "y\ny\n", []string{"foo-1.1.tar.gz"}, []string{}, []string{}, "freed 4.0 MB\n", false},
		{"no twice", "n\nn\n", []string{"by-hand.zip", "foo-1.0.tar.gz", "foo-1.1.tar.gz"}, []string{"bar-1.0.tar.gz", "engine.zip"}, []string{"foo"}, "freed 0 B\n", true},
		{"no, yes", "n\ny\n", []string{"foo-1.0.tar.gz", "foo-1.1.tar.gz"}, []string{"bar-1.0.tar.gz"}, []string{"foo"}, "freed 20 B\n", true},
		{"end of input", "", []string{"by-hand.zip", "foo-1.0.tar.gz", "foo-1.1.tar.gz"}, []string{"bar-1.0.tar.gz", "engine.zip"}, []string{"foo"}, "freed 0 B\n", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := cleanHarness(t)
			h.stubs.ResetLog()
			code, stdout, stderr := h.run(tt.in, true, "clean")
			if code != 0 || stderr != "" {
				t.Errorf("exit %d %q", code, stderr)
			}
			want := "no longer needed in " + h.cache() + ":\n" + cleanFirst + "delete all of this (4.0 MB)? [Y/n] "
			if !strings.HasPrefix(stdout, want) || !strings.Contains(stdout, "to fetch them again:\n"+cleanSecond+"delete all of this (20 B)? [y/N] ") || !strings.HasSuffix(stdout, tt.freed) {
				t.Errorf("stdout:\n%s", stdout)
			}
			h.wantLs(tt.foo, "src", "foo")
			h.wantLs(tt.bar, "src", "bar")
			h.wantLs(tt.build, "build")
			if got := len(h.ls("pkg", "bar")) > 0; got != tt.pkgBar {
				t.Errorf("pkg/bar left: %v", got)
			}
			// What a reinstall and the next review need stays.
			h.wantLs([]string{"foo-1.1-1-x86_64.pkg.tar.zst"}, "pkg", "foo")
			h.wantLs([]string{"bar.git", "bar.git.lock", "foo.git", "foo.git.lock"}, "repos")
			if calls := h.logLines("sudo"); len(calls) != 0 {
				t.Errorf("sudo: %v", calls)
			}
		})
	}
}

func TestCleanAgain(t *testing.T) {
	h := cleanHarness(t)
	if code, _, stderr := h.run("y\ny\n", true, "clean"); code != 0 {
		t.Fatalf("exit %d %s", code, stderr)
	}
	h.wantLs([]string{"foo"}, "src")
	if code, stdout, stderr := h.run("", true, "clean"); code != 0 || stdout != "nothing to clean\n" || stderr != "" {
		t.Errorf("exit %d\n%s\n%s", code, stdout, stderr)
	}
}

// Without a terminal it only lists.
func TestCleanNotATerminal(t *testing.T) {
	h := cleanHarness(t)
	code, stdout, stderr := h.run("y\ny\n", false, "clean")
	if code != 2 || !strings.Contains(stdout, cleanFirst) || !strings.Contains(stdout, cleanSecond) || strings.Contains(stdout, "delete") || !strings.Contains(stderr, "stdin isn't a terminal") {
		t.Errorf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	h.wantLs([]string{"by-hand.zip", "foo-1.0.tar.gz", "foo-1.1.tar.gz"}, "src", "foo")
	h.wantLs([]string{"foo"}, "build")
}

func TestCleanLeavesAlone(t *testing.T) {
	h := cleanHarness(t)
	// A file put there before the package's first install: no mirror yet.
	h.put(10, "src", "unreal-engine-bin", "Linux_Unreal_Engine_5.7.1.zip")
	// An installed package whose mirror is gone: nothing says what it needs.
	h.markInstalled("nomirror", "nomirror", strings.Repeat("a", 40), "1.0-1")
	h.put(10, "src", "nomirror", "nomirror-1.0.tar.gz")
	// Another aurlock is building bar.
	lock, err := acquireBuildLock(h.cache(), "bar")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	// Yet another has just made its directory.
	os.MkdirAll(h.cache("src", "building"), 0o755)
	building, err := acquireBuildLock(h.cache(), "building")
	if err != nil {
		t.Fatal(err)
	}
	defer building.Close()
	// Nor does the history of a package that was never approved say anything.
	h.publish("declined", "1.0-1", old, source("engine.zip::https://dl.example.org/x"))
	if code, _, stderr := h.run("n\n", true, "install", "declined"); code != 0 {
		t.Fatal(stderr)
	}
	h.put(10, "src", "declined", "engine.zip")
	// Only an update the owner hasn't approved would download this one.
	h.put(10, "src", "foo", "next.zip")
	h.publish("foo", "2.0-1", old, source("next.zip::https://dl.example.org/x"))
	h.publish("foo", "2.1-1", old)
	if code, _, stderr := h.run("n\n", true, "upgrade"); code != 0 {
		t.Fatal(stderr)
	}

	code, stdout, stderr := h.run("\n\n", true, "clean")
	if code != 0 {
		t.Errorf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if strings.Contains(stdout, "bar") || strings.Contains(stdout, "nomirror") || !strings.Contains(stderr, "nomirror: can't tell what is in use, leaving it alone") || !strings.Contains(stderr, "leaving it alone") {
		t.Errorf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	h.wantLs([]string{"Linux_Unreal_Engine_5.7.1.zip"}, "src", "unreal-engine-bin")
	h.wantLs([]string{"nomirror-1.0.tar.gz"}, "src", "nomirror")
	h.wantLs([]string{"bar-1.0.tar.gz", "engine.zip"}, "src", "bar")
	h.wantLs([]string{"by-hand.zip", "foo-1.1.tar.gz", "next.zip"}, "src", "foo")
	h.wantLs([]string{"bar", "building", "declined", "foo", "nomirror", "unreal-engine-bin"}, "src")
}

// If pacman can't say what is installed, nothing looks uninstalled.
func TestCleanQueryFails(t *testing.T) {
	h := cleanHarness(t)
	h.write("query-fails", "")
	if code, stdout, stderr := h.run("y\ny\n", true, "clean"); code == 0 || stdout != "" || !strings.Contains(stderr, "pacman -Q") {
		t.Errorf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	h.wantLs([]string{"foo-1.1-1-x86_64.pkg.tar.zst"}, "pkg", "foo")
}

// The sources of an approved or fetched update that isn't installed yet are
// in use.
func TestCleanKeepsPendingUpdate(t *testing.T) {
	h := newHarness(t)
	h.publish("foo", "1.0-1", old)
	if code, _, stderr := h.run("\n", true, "install", "foo"); code != 0 {
		t.Fatal(stderr)
	}
	h.publish("foo", "1.1-1", old)
	h.write("build-fails", "error: failed\n")
	if code, _, _ := h.run("\n", true, "upgrade"); code != 1 {
		t.Fatal("build didn't fail")
	}
	h.put(10, "src", "foo", "foo-1.0.tar.gz")
	h.put(10, "src", "foo", "foo-1.1.tar.gz.part")
	if code, stdout, stderr := h.run("\n\n", true, "clean"); code != 0 || strings.Contains(stdout, "src/foo") {
		t.Errorf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	h.wantLs([]string{"foo-1.0.tar.gz", "foo-1.1.tar.gz.part"}, "src", "foo")

	// So is a file the owner placed for an update still to be approved.
	h.publish("foo", "1.2-1", old, source("manual://engine.zip"))
	if code, _, stderr := h.run("n\n", true, "upgrade"); code != 0 {
		t.Fatal(stderr)
	}
	h.put(10, "src", "foo", "engine.zip")
	if code, stdout, stderr := h.run("y\ny\n", true, "clean"); code != 0 || strings.Contains(stdout, "engine.zip") {
		t.Errorf("exit %d\n%s\n%s", code, stdout, stderr)
	}
}

func TestHuman(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KB", 1536: "1.5 KB", 1 << 20: "1.0 MB", 5 << 30: "5.0 GB", 5 << 40: "5120.0 GB"} {
		if got := human(n); got != want {
			t.Errorf("human(%d) = %s, want %s", n, got, want)
		}
	}
}
