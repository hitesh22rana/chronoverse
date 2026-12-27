// Filesystem safety tests for the native binary and coverage helpers.
// These run without Docker: they exercise pruning, clearing and directory
// ownership directly against temporary trees.
package main_test

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func writeNativeTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("native test fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertNativePathExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("expected %s to be preserved: %v", path, err)
	}
}

func assertNativePathGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be removed, lstat err = %v", path, err)
	}
}

// deadNativePIDs returns count PIDs with no live process, scanning down
// from the usual Linux pid_max so real processes are not disturbed.
func deadNativePIDs(t *testing.T, count int) []int {
	t.Helper()
	pids := make([]int, 0, count)
	for pid := 1 << 22; pid > 1 && len(pids) < count; pid-- {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			pids = append(pids, pid)
		}
	}
	if len(pids) < count {
		t.Fatalf("found only %d dead PIDs, want %d", len(pids), count)
	}
	return pids
}

func liveNativePID() int {
	if pid := os.Getppid(); pid > 1 {
		return pid
	}
	return os.Getpid()
}

func TestPruneStaleNativeDirsPreservesUnrelatedAndLive(t *testing.T) {
	root := t.TempDir()
	dead := deadNativePIDs(t, 7)
	pidDir := func(tree string, pid int) string {
		return filepath.Join(root, "target", tree, strconv.Itoa(pid))
	}
	meta := "covmeta." + strings.Repeat("a", 32)
	counters := "covcounters." + strings.Repeat("a", 32) + ".123.456"

	// Expected layout left by dead processes: pruned.
	writeNativeTestFile(t, filepath.Join(pidDir("native-bin", dead[0]), "server"))
	writeNativeTestFile(t, filepath.Join(pidDir("native-bin", dead[0]), "analytics-service"))
	writeNativeTestFile(t, filepath.Join(pidDir("native-coverage", dead[1]), "server", meta))
	writeNativeTestFile(t, filepath.Join(pidDir("native-coverage", dead[1]), "server", counters))
	writeNativeTestFile(t, filepath.Join(pidDir("native-coverage", dead[1]), "server", "coverage.out"))

	// One unrelated entry vetoes the whole dead directory.
	writeNativeTestFile(t, filepath.Join(pidDir("native-bin", dead[2]), "server"))
	writeNativeTestFile(t, filepath.Join(pidDir("native-bin", dead[2]), "keep.txt"))
	writeNativeTestFile(t, filepath.Join(pidDir("native-coverage", dead[3]), "server", meta))
	writeNativeTestFile(t, filepath.Join(pidDir("native-coverage", dead[3]), "server", "covmeta.backup"))
	// Unknown command directory is not ours to delete.
	writeNativeTestFile(t, filepath.Join(pidDir("native-coverage", dead[4]), "unknown-command", meta))
	// A regular file named after a dead PID is not a PID directory.
	writeNativeTestFile(t, pidDir("native-bin", dead[5]))

	// Unrelated and non-canonical entries under both trees.
	writeNativeTestFile(t, filepath.Join(root, "target", "native-bin", "keep.txt"))
	writeNativeTestFile(t, filepath.Join(root, "target", "native-bin", "keep", "server"))
	writeNativeTestFile(t, filepath.Join(root, "target", "native-bin", "00123", "server"))
	writeNativeTestFile(t, filepath.Join(root, "target", "native-coverage", "server", meta))

	// A dead PID entry that is a symlink must not be followed or removed.
	victim := t.TempDir()
	writeNativeTestFile(t, filepath.Join(victim, "server"))
	link := pidDir("native-bin", dead[6])
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}

	// Live and own PID directories are preserved.
	writeNativeTestFile(t, filepath.Join(pidDir("native-bin", liveNativePID()), "server"))
	writeNativeTestFile(t, filepath.Join(pidDir("native-coverage", os.Getpid()), "server", meta))

	pruneStaleNativeDirs(root)

	assertNativePathGone(t, pidDir("native-bin", dead[0]))
	assertNativePathGone(t, pidDir("native-coverage", dead[1]))
	for _, path := range []string{
		filepath.Join(pidDir("native-bin", dead[2]), "server"),
		filepath.Join(pidDir("native-bin", dead[2]), "keep.txt"),
		filepath.Join(pidDir("native-coverage", dead[3]), "server", meta),
		filepath.Join(pidDir("native-coverage", dead[3]), "server", "covmeta.backup"),
		filepath.Join(pidDir("native-coverage", dead[4]), "unknown-command", meta),
		pidDir("native-bin", dead[5]),
		filepath.Join(root, "target", "native-bin", "keep.txt"),
		filepath.Join(root, "target", "native-bin", "keep", "server"),
		filepath.Join(root, "target", "native-bin", "00123", "server"),
		filepath.Join(root, "target", "native-coverage", "server", meta),
		link,
		filepath.Join(victim, "server"),
		filepath.Join(pidDir("native-bin", liveNativePID()), "server"),
		filepath.Join(pidDir("native-coverage", os.Getpid()), "server", meta),
	} {
		assertNativePathExists(t, path)
	}
}

func TestPruneStaleNativeDirsRejectsSymlinkedRoots(t *testing.T) {
	dead := deadNativePIDs(t, 1)[0]
	meta := "covmeta." + strings.Repeat("b", 32)

	t.Run("symlinked target", func(t *testing.T) {
		root := t.TempDir()
		victim := t.TempDir()
		writeNativeTestFile(t, filepath.Join(victim, "native-bin", strconv.Itoa(dead), "server"))
		writeNativeTestFile(t, filepath.Join(victim, "native-coverage", strconv.Itoa(dead), "server", meta))
		if err := os.Symlink(victim, filepath.Join(root, "target")); err != nil {
			t.Fatal(err)
		}
		pruneStaleNativeDirs(root)
		assertNativePathExists(t, filepath.Join(victim, "native-bin", strconv.Itoa(dead), "server"))
		assertNativePathExists(t, filepath.Join(victim, "native-coverage", strconv.Itoa(dead), "server", meta))
	})

	t.Run("symlinked tree", func(t *testing.T) {
		root := t.TempDir()
		victim := t.TempDir()
		writeNativeTestFile(t, filepath.Join(victim, strconv.Itoa(dead), "server"))
		if err := os.MkdirAll(filepath.Join(root, "target"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, filepath.Join(root, "target", "native-bin")); err != nil {
			t.Fatal(err)
		}
		// The real coverage tree is still pruned.
		coverage := filepath.Join(root, "target", "native-coverage", strconv.Itoa(dead), "server", meta)
		writeNativeTestFile(t, coverage)
		pruneStaleNativeDirs(root)
		assertNativePathExists(t, filepath.Join(victim, strconv.Itoa(dead), "server"))
		assertNativePathGone(t, filepath.Join(root, "target", "native-coverage", strconv.Itoa(dead)))
	})
}

func TestClearNativeCoverageOnlyRemovesRegularCoverageFiles(t *testing.T) {
	cover := t.TempDir()
	meta := "covmeta." + strings.Repeat("c", 32)
	counters := "covcounters." + strings.Repeat("c", 32) + ".123.456"
	for _, name := range []string{"coverage.out", meta, counters} {
		writeNativeTestFile(t, filepath.Join(cover, name))
	}
	preserved := []string{
		"covmeta.backup",
		"covcounters.backup",
		meta + ".bak",
		"covmeta." + strings.Repeat("c", 31),
		"covcounters." + strings.Repeat("c", 32) + ".123",
		"keep.txt",
	}
	for _, name := range preserved {
		writeNativeTestFile(t, filepath.Join(cover, name))
	}
	writeNativeTestFile(t, filepath.Join(cover, "covmeta.backup.dir", "nested.txt"))

	if err := clearNativeCoverage(cover); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"coverage.out", meta, counters} {
		assertNativePathGone(t, filepath.Join(cover, name))
	}
	for _, name := range preserved {
		assertNativePathExists(t, filepath.Join(cover, name))
	}
	assertNativePathExists(t, filepath.Join(cover, "covmeta.backup.dir", "nested.txt"))
}

func TestClearNativeCoverageRejectsNonRegularExpectedEntries(t *testing.T) {
	meta := "covmeta." + strings.Repeat("d", 32)
	cases := map[string]func(t *testing.T, cover string) string{
		"symlinked profile": func(t *testing.T, cover string) string {
			t.Helper()
			victim := filepath.Join(t.TempDir(), "victim.out")
			writeNativeTestFile(t, victim)
			if err := os.Symlink(victim, filepath.Join(cover, "coverage.out")); err != nil {
				t.Fatal(err)
			}
			return victim
		},
		"directory with covmeta name": func(t *testing.T, cover string) string {
			t.Helper()
			nested := filepath.Join(cover, meta, "nested.txt")
			writeNativeTestFile(t, nested)
			return nested
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			cover := t.TempDir()
			preserved := setup(t, cover)
			// A valid file beside the bad entry is left in place too:
			// clearing validates everything before removing anything.
			valid := filepath.Join(cover, "covcounters."+strings.Repeat("d", 32)+".123.456")
			writeNativeTestFile(t, valid)
			if err := clearNativeCoverage(cover); err == nil {
				t.Fatal("clearNativeCoverage succeeded, want error")
			}
			assertNativePathExists(t, preserved)
			assertNativePathExists(t, valid)
		})
	}

	t.Run("symlinked coverage directory", func(t *testing.T) {
		victim := t.TempDir()
		writeNativeTestFile(t, filepath.Join(victim, meta))
		cover := filepath.Join(t.TempDir(), "cover")
		if err := os.Symlink(victim, cover); err != nil {
			t.Fatal(err)
		}
		if err := clearNativeCoverage(cover); err == nil {
			t.Fatal("clearNativeCoverage succeeded, want error")
		}
		assertNativePathExists(t, filepath.Join(victim, meta))
	})
}

func TestNativeCoverageDirKeepsSharedLayoutAndRejectsSymlinks(t *testing.T) {
	base := filepath.Join(t.TempDir(), "command-native")
	t.Setenv("CHRONOVERSE_COMMAND_COVERAGE_DIR", base)
	cover, err := nativeCoverageDir(t.TempDir(), "server")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(base, "server"); cover != want {
		t.Fatalf("coverage dir = %s, want shared layout %s", cover, want)
	}
	writeNativeTestFile(t, filepath.Join(cover, "covmeta.backup"))
	if err := clearNativeCoverage(cover); err != nil {
		t.Fatal(err)
	}
	assertNativePathExists(t, filepath.Join(cover, "covmeta.backup"))

	t.Run("symlinked base", func(t *testing.T) {
		victim := t.TempDir()
		link := filepath.Join(t.TempDir(), "command-native")
		if err := os.Symlink(victim, link); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CHRONOVERSE_COMMAND_COVERAGE_DIR", link)
		if _, err := nativeCoverageDir(t.TempDir(), "server"); err == nil {
			t.Fatal("nativeCoverageDir succeeded with symlinked base, want error")
		}
		assertNativePathGone(t, filepath.Join(victim, "server"))
	})

	t.Run("symlinked command directory", func(t *testing.T) {
		shared := t.TempDir()
		victim := t.TempDir()
		if err := os.Symlink(victim, filepath.Join(shared, "server")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CHRONOVERSE_COMMAND_COVERAGE_DIR", shared)
		if _, err := nativeCoverageDir(t.TempDir(), "server"); err == nil {
			t.Fatal("nativeCoverageDir succeeded with symlinked command dir, want error")
		}
	})

	t.Run("relative base", func(t *testing.T) {
		t.Setenv("CHRONOVERSE_COMMAND_COVERAGE_DIR", "relative/coverage")
		if _, err := nativeCoverageDir(t.TempDir(), "server"); err == nil {
			t.Fatal("nativeCoverageDir succeeded with relative base, want error")
		}
	})
}

func TestEnsureNativeDirChainRejectsSymlinkedComponent(t *testing.T) {
	root := t.TempDir()
	victim := t.TempDir()
	if err := os.Symlink(victim, filepath.Join(root, "target")); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureNativeDirChain(root, "target", "native-bin", strconv.Itoa(os.Getpid())); err == nil {
		t.Fatal("ensureNativeDirChain succeeded through symlinked target, want error")
	}
	assertNativePathGone(t, filepath.Join(victim, "native-bin"))

	realRoot := t.TempDir()
	dir, err := ensureNativeDirChain(realRoot, "target", "native-bin", strconv.Itoa(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	if !isRealDir(dir) {
		t.Fatalf("created %s is not a real directory", dir)
	}
}

func TestNativeBuildCacheRetriesAfterError(t *testing.T) {
	cached := &nativeBuild{}
	attempts := 0
	buildFn := func() (string, string, error) {
		attempts++
		if attempts == 1 {
			return "", "", errors.New("transient build failure")
		}
		return "/bin/server", "/cover/server", nil
	}
	if _, _, err := cached.load(buildFn); err == nil {
		t.Fatal("first load succeeded, want error")
	}
	binary, cover, err := cached.load(buildFn)
	if err != nil {
		t.Fatalf("retry after error failed: %v", err)
	}
	if binary != "/bin/server" || cover != "/cover/server" {
		t.Fatalf("retry returned %q, %q", binary, cover)
	}
	// Success is cached: concurrent callers share it without rebuilding.
	var group sync.WaitGroup
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			if _, _, loadErr := cached.load(buildFn); loadErr != nil {
				t.Errorf("cached load failed: %v", loadErr)
			}
		}()
	}
	group.Wait()
	if attempts != 2 {
		t.Fatalf("build attempts = %d, want 2 (one failure, one retry)", attempts)
	}
}
