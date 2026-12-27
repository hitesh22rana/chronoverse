// Native startup tests exercise the shipped commands in real processes.
package main_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
)

const module = "github.com/hitesh22rana/chronoverse"

func TestMain(m *testing.M) {
	testkit.Run(m, testkit.WithPostgres(), testkit.WithRedis(), testkit.WithClickHouse(), testkit.WithMeilisearch(), testkit.WithKafka())
}

// Each command is built once per test process and reused by every native
// test: the same race and coverage instrumented binary previously relinked
// for each test group. Binaries live in a PID-scoped directory under the
// gitignored target directory, so concurrent test processes in one worktree
// cannot overwrite each other. Directories left by dead test processes are
// pruned on first build, but only when their contents exactly match the
// layout this file creates: unrelated entries, symlinks and directories
// owned by live processes are always preserved, so a planted or accidental
// entry under target can never turn pruning into a recursive delete of
// someone else's files. Instrument main and its application dependencies,
// including os.Exit. The coverage directory is stable per command so
// counters from every launch accumulate; it is cleared on first use in this
// process so a previous run cannot mask missing counters. When
// CHRONOVERSE_COMMAND_COVERAGE_DIR is set, the shared base/name layout is
// kept for the CI coverage artifact and only regular covdata files inside
// it are cleared.
var nativeCommandNames = []string{
	"analytics-processor", "analytics-service", "database-migration", "execution-worker", "joblogs-processor",
	"jobs-service", "notifications-service", "outbox-relay", "runtime-agent", "scheduling-worker",
	"server", "users-service", "workflow-worker", "workflows-service",
}

func isNativeCommandName(name string) bool {
	return slices.Contains(nativeCommandNames, name)
}

type nativeBuild struct {
	mu     sync.Mutex
	binary string
	cover  string
	built  bool
}

// load caches only a successful build. A failed attempt is returned to its
// caller and the next caller retries, so one transient failure (or one
// canceled test) cannot poison the command for the whole test process.
func (b *nativeBuild) load(buildFn func() (binary, coverage string, err error)) (binary, coverage string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.built {
		return b.binary, b.cover, nil
	}
	binary, coverage, err = buildFn()
	if err != nil {
		return "", "", err
	}
	b.binary, b.cover, b.built = binary, coverage, true
	return binary, coverage, nil
}

var (
	nativeBuildsMu sync.Mutex
	nativeBuilds   = map[string]*nativeBuild{}
	// Bounds concurrent race/coverage links on many-core machines; the
	// reject and lifecycle processes themselves stay parallel.
	nativeBuildSlots = make(chan struct{}, 4)
)

func build(t *testing.T, name string) (binary, coverage string) {
	t.Helper()
	if !isNativeCommandName(name) {
		t.Fatalf("unknown native command %q", name)
	}
	nativeBuildsMu.Lock()
	cached, ok := nativeBuilds[name]
	if !ok {
		cached = &nativeBuild{}
		nativeBuilds[name] = cached
	}
	nativeBuildsMu.Unlock()
	binary, coverage, err := cached.load(func() (string, string, error) {
		return buildNativeCommand(name)
	})
	if err != nil {
		t.Fatal(err)
	}
	return binary, coverage
}

var pruneNativeDirsOnce sync.Once

// isRealDir reports whether path is a directory itself, not a symlink to
// one. Every directory this file creates, prunes or clears must pass it.
func isRealDir(path string) bool {
	// #nosec G703 -- Owned-tree or runner-selected path; this Lstat is the symlink check itself.
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

func isRegularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// ensureNativeDir creates parent/name if needed and refuses to use it when
// it already exists as a symlink or a non-directory, so builds and coverage
// writes never follow a planted link out of the owned tree.
func ensureNativeDir(parent, name string) (string, error) {
	path := filepath.Join(parent, name)
	// #nosec G703 -- Parent is the owned tree or runner-selected base; name is a validated component.
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	if !isRealDir(path) {
		return "", fmt.Errorf("refusing to use %s: not a real directory", path)
	}
	return path, nil
}

func ensureNativeDirChain(root string, names ...string) (string, error) {
	dir := root
	var err error
	for _, name := range names {
		dir, err = ensureNativeDir(dir, name)
		if err != nil {
			return "", err
		}
	}
	return dir, nil
}

// pruneStaleNativeDirs removes PID-scoped binary and coverage directories
// left by test processes that no longer exist. It removes a directory only
// when every entry inside it matches the expected layout; anything else
// (unrelated names, symlinks, live or own PID, non-canonical PID names,
// pre-PID layout) is left untouched for a human to inspect.
func pruneStaleNativeDirs(root string) {
	target := filepath.Join(root, "target")
	if !isRealDir(target) {
		return
	}
	for _, tree := range []string{"native-bin", "native-coverage"} {
		base := filepath.Join(target, tree)
		if !isRealDir(base) {
			continue
		}
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			pid, ok := parseNativePID(entry.Name())
			if !ok || pid == os.Getpid() || processExists(pid) {
				continue
			}
			path := filepath.Join(base, entry.Name())
			if !isRealDir(path) {
				continue
			}
			if tree == "native-bin" {
				removeStaleNativeBinDir(path)
			} else {
				removeStaleNativeCoverageDir(path)
			}
		}
	}
}

// parseNativePID accepts only the canonical decimal form strconv.Itoa
// produces for a real PID, rejecting names like "00123", "+123", "0" and
// "-5" that this file would never create.
func parseNativePID(name string) (int, bool) {
	pid, err := strconv.Atoi(name)
	if err != nil || pid <= 1 || strconv.Itoa(pid) != name {
		return 0, false
	}
	return pid, true
}

func processExists(pid int) bool {
	return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// removeStaleNativeBinDir deletes path only when it contains nothing but
// regular files named after known commands. Entries are removed one by
// one with os.Remove, never recursively, so an unexpected entry appearing
// mid-prune stops the removal instead of being swept up by it.
func removeStaleNativeBinDir(path string) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !isNativeCommandName(entry.Name()) || !isRegularFile(filepath.Join(path, entry.Name())) {
			return
		}
	}
	for _, entry := range entries {
		if err := os.Remove(filepath.Join(path, entry.Name())); err != nil {
			return
		}
	}
	_ = os.Remove(path)
}

// removeStaleNativeCoverageDir deletes path only when it contains nothing
// but known-command directories holding regular covdata files.
func removeStaleNativeCoverageDir(path string) {
	commands, err := os.ReadDir(path)
	if err != nil {
		return
	}
	type coverageDir struct {
		path  string
		files []string
	}
	dirs := make([]coverageDir, 0, len(commands))
	for _, command := range commands {
		if !isNativeCommandName(command.Name()) {
			return
		}
		dir := filepath.Join(path, command.Name())
		if !isRealDir(dir) {
			return
		}
		entries, readErr := os.ReadDir(dir)
		if readErr != nil {
			return
		}
		files := make([]string, 0, len(entries))
		for _, entry := range entries {
			file := filepath.Join(dir, entry.Name())
			if !isNativeCoverageFileName(entry.Name()) || !isRegularFile(file) {
				return
			}
			files = append(files, file)
		}
		dirs = append(dirs, coverageDir{path: dir, files: files})
	}
	for _, dir := range dirs {
		for _, file := range dir.files {
			if err := os.Remove(file); err != nil {
				return
			}
		}
		if err := os.Remove(dir.path); err != nil {
			return
		}
	}
	_ = os.Remove(path)
}

// isNativeCoverageFileName matches exactly the files Go covdata emits
// (covmeta.<32 hex>, covcounters.<32 hex>.<pid>.<unixnano>) plus the
// converted profile, so lookalikes such as covmeta.backup are preserved.
func isNativeCoverageFileName(name string) bool {
	if name == "coverage.out" {
		return true
	}
	if hash, ok := strings.CutPrefix(name, "covmeta."); ok {
		return isLowerHex(hash, 32)
	}
	if rest, ok := strings.CutPrefix(name, "covcounters."); ok {
		parts := strings.Split(rest, ".")
		return len(parts) == 3 && isLowerHex(parts[0], 32) && isDecimal(parts[1]) && isDecimal(parts[2])
	}
	return false
}

func isLowerHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for _, digit := range value {
		if (digit < '0' || digit > '9') && (digit < 'a' || digit > 'f') {
			return false
		}
	}
	return true
}

func isDecimal(value string) bool {
	if value == "" {
		return false
	}
	for _, digit := range value {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}

// clearNativeCoverage removes only regular covdata files from cover. An
// expected name occupied by a symlink or directory is an error rather than
// a silent skip, because later coverage writes would otherwise follow it.
func clearNativeCoverage(cover string) error {
	if !isRealDir(cover) {
		return fmt.Errorf("refusing to clear %s: not a real directory", cover)
	}
	entries, err := os.ReadDir(cover)
	if err != nil {
		return err
	}
	var remove []string
	for _, entry := range entries {
		if !isNativeCoverageFileName(entry.Name()) {
			continue
		}
		path := filepath.Join(cover, entry.Name())
		if !isRegularFile(path) {
			return fmt.Errorf("refusing to clear non-regular native coverage entry %s", path)
		}
		remove = append(remove, path)
	}
	for _, path := range remove {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

// nativeCoverageDir resolves the per-command coverage directory, keeping
// the shared CHRONOVERSE_COMMAND_COVERAGE_DIR base/name layout the CI
// artifact expects while refusing symlinked base or command directories.
func nativeCoverageDir(root, name string) (string, error) {
	if base := os.Getenv("CHRONOVERSE_COMMAND_COVERAGE_DIR"); base != "" {
		if !filepath.IsAbs(base) {
			return "", errors.New("native coverage directory must be absolute")
		}
		// #nosec G703 -- Runner-selected shared base; symlinked base and command dirs are rejected below.
		if err := os.MkdirAll(base, 0o700); err != nil {
			return "", err
		}
		if !isRealDir(base) {
			return "", fmt.Errorf("refusing to use native coverage directory %s: not a real directory", base)
		}
		return ensureNativeDir(base, name)
	}
	return ensureNativeDirChain(root, "target", "native-coverage", strconv.Itoa(os.Getpid()), name)
}

func buildNativeCommand(name string) (binary, coverage string, buildErr error) {
	root, rootErr := filepath.Abs("../..")
	if rootErr != nil {
		return "", "", rootErr
	}
	nativeBuildSlots <- struct{}{}
	defer func() { <-nativeBuildSlots }()
	pruneNativeDirsOnce.Do(func() { pruneStaleNativeDirs(root) })
	binDir, err := ensureNativeDirChain(root, "target", "native-bin", strconv.Itoa(os.Getpid()))
	if err != nil {
		return "", "", err
	}
	bin := filepath.Join(binDir, name)
	// Never let the linker write through a planted symlink or hardlink at
	// the output path: a stale regular binary is unlinked first, anything
	// else is refused.
	if info, statErr := os.Lstat(bin); statErr == nil {
		if !info.Mode().IsRegular() {
			return "", "", fmt.Errorf("refusing to overwrite non-regular native binary path %s", bin)
		}
		if removeErr := os.Remove(bin); removeErr != nil {
			return "", "", removeErr
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", "", statErr
	}
	svc := module + "/internal/pkg/svc."
	ld := "-X " + svc + "name=" + name + " -X " + svc + "authPrivateKeyPath=auth.ed -X " + svc + "authPublicKeyPath=auth.ed.pub"
	// The build is shared by every caller, so it must not inherit the first
	// caller's test context: one canceled test would otherwise fail the
	// build for all of them. A background context with its own timeout
	// bounds the link without coupling it to any single test.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-race", "-cover", "-covermode=atomic",
		"-coverpkg="+module+"/cmd/...,"+module+"/internal/...,"+module+"/pkg/...", "-ldflags", ld, "-o", bin, "./cmd/"+name)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("build %s: %w\n%s", name, err, out)
	}
	cover, err := nativeCoverageDir(root, name)
	if err != nil {
		return "", "", err
	}
	if clearErr := clearNativeCoverage(cover); clearErr != nil {
		return "", "", clearErr
	}
	return bin, cover, nil
}

func environment(cover string, changes ...string) []string {
	values := map[string]string{
		"ENV": "development", "CRYPTO_SECRET": strings.Repeat("a", 32), "SERVER_CSRF_HMAC_SECRET": strings.Repeat("b", 32),
		"WORKFLOW_PAYLOAD_ENCRYPTION_SECRET": strings.Repeat("c", 32),
		"GRPC_PORT":                          "8080", "KAFKA_BROKERS": "localhost:9092", "KAFKA_CONSUMER_GROUP": "startup-test", "SERVER_HOST": "127.0.0.1", "MEILISEARCH_MASTER_KEY": "startup-test",
		"USERS_SERVICE_HOST": "localhost", "USERS_SERVICE_PORT": "8081", "WORKFLOWS_SERVICE_HOST": "localhost", "WORKFLOWS_SERVICE_PORT": "8082",
		"JOBS_SERVICE_HOST": "localhost", "JOBS_SERVICE_PORT": "8083", "NOTIFICATIONS_SERVICE_HOST": "localhost", "NOTIFICATIONS_SERVICE_PORT": "8084",
		"ANALYTICS_SERVICE_HOST": "localhost", "ANALYTICS_SERVICE_PORT": "8085", "GOCOVERDIR": cover,
		"OTEL_SDK_DISABLED": "true",
		"RUNTIME_AGENT_ID":  "startup-test", "RUNTIME_AGENT_NODE_NAME": "startup-test", "RUNTIME_AGENT_DOCKER_ENDPOINT": "tcp://127.0.0.1:2376",
	}
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "TMP", "TEMP", "GORACE", "GODEBUG"} {
		if v, ok := os.LookupEnv(key); ok {
			values[key] = v
		}
	}
	for _, entry := range changes {
		key, value, _ := strings.Cut(entry, "=")
		values[key] = value
	}
	result := make([]string, 0, len(values))
	for key, value := range values {
		result = append(result, key+"="+value)
	}
	return result
}

func keys(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	write := func(path string, data []byte) {
		t.Helper()
		if writeErr := os.WriteFile(filepath.Join(dir, path), data, 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	write("auth.ed", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
	write("auth.ed.pub", pubPEM)
	if mkdirErr := os.MkdirAll(filepath.Join(dir, "certs", "issuers"), 0o700); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}
	bundle, err := json.Marshal(map[string]map[string]string{"startup-key": {"iss": name, "pub": string(pubPEM)}})
	if err != nil {
		t.Fatal(err)
	}
	write("certs/issuers/trusted.json", bundle)
	return dir
}

func reject(t *testing.T, bin, dir, cover, want string, changes ...string) {
	t.Helper()
	// Bounded headroom for a native process that fails to terminate.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Dir = dir
	cmd.Env = environment(cover, changes...)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("startup did not terminate: %v\n%s", ctx.Err(), out)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("exit = %v, want status 1\n%s", err, out)
	}
	if !strings.Contains(string(out), want) {
		t.Fatalf("missing original dependency error %q:\n%s", want, out)
	}
}

// Supported configuration errors must make it through main as a real nonzero
// OS exit. Valid signing fixtures then reach actual dependency constructors.
//
//nolint:tparallel // Subtests parallelize; parents stay sequential over shared stores and coverage dirs.
func TestIntegrationNativeStartupFailures(t *testing.T) {
	if testing.Short() {
		t.Skip("native binary startup integration")
	}
	for _, name := range nativeCommandNames {
		t.Run(name, func(t *testing.T) {
			// Independent commands, keys and coverage directories; the
			// shared binary cache is synchronized per command.
			t.Parallel()
			bin, cover := build(t, name)
			dir := keys(t, name)
			configKey := "POSTGRES_PORT"
			if name == "execution-worker" || name == "workflow-worker" || name == "server" {
				configKey = "REDIS_PORT"
			}
			reject(t, bin, dir, cover, configKey, configKey+"=invalid")
			switch name {
			case "database-migration":
				for _, tls := range []bool{false, true} {
					reject(t, bin, dir, cover, "failed to load client key pair",
						"CLICKHOUSE_TLS_ENABLED=true", "CLICKHOUSE_TLS_CERT_FILE=missing-client.pem", "CLICKHOUSE_TLS_KEY_FILE=missing-client.key",
						fmt.Sprintf("POSTGRES_TLS_ENABLED=%t", tls), "POSTGRES_TLS_CA_FILE=ca path.pem",
						"POSTGRES_TLS_CERT_FILE=cert path.pem", "POSTGRES_TLS_KEY_FILE=key path.pem")
				}
			case "joblogs-processor", "workflow-worker":
				reject(t, bin, dir, cover, "missing-client.pem", "REDIS_TLS_ENABLED=true", "REDIS_TLS_CERT_FILE=missing-client.pem", "REDIS_TLS_KEY_FILE=missing-client.key")
			case "server":
				for _, service := range []string{"USERS", "WORKFLOWS", "JOBS", "NOTIFICATIONS", "ANALYTICS"} {
					reject(t, bin, dir, cover, "missing-ca.pem", service+"_SERVICE_TLS_ENABLED=true", service+"_SERVICE_TLS_CA_FILE=missing-ca.pem")
				}
				reject(t, bin, dir, cover, "missing-client.pem", "REDIS_TLS_ENABLED=true", "REDIS_TLS_CERT_FILE=missing-client.pem", "REDIS_TLS_KEY_FILE=missing-client.key")
			case "execution-worker":
				reject(t, bin, dir, cover, "missing-client.pem", "KAFKA_TLS_ENABLED=true", "KAFKA_TLS_CERT_FILE=missing-client.pem", "KAFKA_TLS_KEY_FILE=missing-client.key")
				reject(t, bin, dir, cover, "invalid NAT64 prefix", "EXECUTION_WORKER_HEARTBEAT_NAT64_PREFIXES=10.0.0.0/8")
				reject(t, bin, dir, cover, "missing-client.pem", "REDIS_TLS_ENABLED=true", "REDIS_TLS_CERT_FILE=missing-client.pem", "REDIS_TLS_KEY_FILE=missing-client.key")
			default:
				reject(t, bin, dir, cover, "missing-ca.pem", "POSTGRES_TLS_ENABLED=true", "POSTGRES_TLS_CA_FILE=missing-ca.pem")
			}
			if name == "notifications-service" {
				reject(t, bin, dir, cover, "missing-ca.pem", "USERS_SERVICE_TLS_ENABLED=true", "USERS_SERVICE_TLS_CA_FILE=missing-ca.pem")
			}
			if commandUsesAuth(name) {
				reject(t, bin, t.TempDir(), cover, "failed to read private key")
			}
			assertCoverage(t, cover, name)
		})
	}
}

func commandUsesAuth(name string) bool {
	switch name {
	case "analytics-service", "execution-worker", "jobs-service", "notifications-service", "server", "users-service", "workflow-worker", "workflows-service":
		return true
	default:
		return false
	}
}

// Native os.Exit writes covdata independently of the go test driver. Verify the
// artifacts explicitly, so a green subprocess test cannot silently lose them.
func assertCoverage(t *testing.T, cover, name string) {
	t.Helper()
	//nolint:gosec // Fixed Go subcommand; the coverage directory is a separate, runner-selected argument.
	cmd := exec.CommandContext(t.Context(), "go", "tool", "covdata", "func", "-i="+cover)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("covdata: %v\n%s", err, out)
	}
	mainFound, runFound := false, false
	commandMain := "/cmd/" + name + "/main.go:"
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || !strings.Contains(fields[0], commandMain) {
			continue
		}
		switch fields[len(fields)-2] {
		case "main":
			mainFound = fields[len(fields)-1] == "100.0%"
		case "run":
			runFound = fields[len(fields)-1] != "0.0%"
		}
	}
	if !mainFound || !runFound {
		t.Fatalf("native %s main/run missing execution counters:\n%s", name, out)
	}
	profile := filepath.Join(cover, "coverage.out")
	//nolint:gosec // Fixed conversion command with separate validated coverage-path arguments.
	cmd = exec.CommandContext(t.Context(), "go", "tool", "covdata", "textfmt", "-i="+cover, "-o="+profile)
	if converted, convertErr := cmd.CombinedOutput(); convertErr != nil {
		t.Fatalf("convert native profile: %v\n%s", convertErr, converted)
	}
	t.Logf("native command coverage: %s", profile)
}

type outputBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (b *outputBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.Write(p)
}
func (b *outputBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.data.String() }

func postgresEnv(t *testing.T) []string {
	t.Helper()
	u, err := url.Parse(testkit.PostgresDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	password, _ := u.User.Password()
	return []string{"POSTGRES_HOST=" + u.Hostname(), "POSTGRES_PORT=" + u.Port(), "POSTGRES_USER=" + u.User.Username(), "POSTGRES_PASSWORD=" + password, "POSTGRES_DB=" + strings.TrimPrefix(u.Path, "/")}
}

//nolint:tparallel // Subtests parallelize; parents stay sequential over shared stores and coverage dirs.
func TestIntegrationNativePostgresLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("real PostgreSQL integration")
	}
	pg := postgresEnv(t)
	for _, name := range []string{"analytics-service", "notifications-service", "scheduling-worker", "users-service", "workflows-service", "server"} {
		t.Run(name, func(t *testing.T) {
			// Dynamic ports and per-command keys; shared stores only.
			t.Parallel()
			bin, cover := build(t, name)
			dir := keys(t, name)
			dependencies := append([]string{}, pg...)
			switch name {
			case "server":
				dependencies = append(dependencies, redisEnv(t)...)
			case "users-service", "workflows-service":
				// These services must start even with unusable Redis settings.
				dependencies = append(dependencies, unavailableRedisTLS...)
			}
			port, releasePort := availableCommandPort(t, name, bin, dir, cover, dependencies)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin)
			cmd.Dir = dir
			changes := append(append([]string{}, dependencies...), commandPortSetting(name)+"="+strconv.Itoa(port), "SCHEDULING_WORKER_POLL_INTERVAL=50ms")
			cmd.Env = environment(cover, changes...)
			var output outputBuffer
			cmd.Stdout = &output
			cmd.Stderr = &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			defer func() {
				if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					t.Errorf("stop native command during cleanup: %v", err)
				}
			}()
			waitNativeReady(ctx, t, name, port, done, &output)
			releasePort()
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("graceful shutdown: %v\n%s", err, output.String())
				}
			case <-ctx.Done():
				t.Fatalf("shutdown timed out\n%s", output.String())
			}
			assertCoverage(t, cover, name)
		})
	}
}

// nativePortMu serializes port reservation through process readiness:
// closing the reservation listener frees the port, and a parallel subtest
// could otherwise be handed the same ephemeral port and race to bind it.
var nativePortMu sync.Mutex

// Holding the socket while the native process starts verifies a real bind
// failure. Closing it then allows the same command to prove successful
// startup. The caller releases the reservation once the process is ready
// (and therefore bound), or on failure paths via the returned func.
func availableCommandPort(t *testing.T, name, bin, dir, cover string, pg []string) (port int, release func()) {
	t.Helper()
	nativePortMu.Lock()
	release = sync.OnceFunc(nativePortMu.Unlock)
	t.Cleanup(release)
	listenAddress := ":0"
	if name == "server" {
		listenAddress = "127.0.0.1:0"
	}
	// #nosec G102 -- Match production binds so occupied-port checks work for IPv4 and IPv6.
	listener, err := net.Listen("tcp", listenAddress)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := listener.Close(); err != nil {
			t.Errorf("close reserved socket: %v", err)
		}
	}()
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatal("TCP listener returned a different address type")
	}
	port = address.Port
	if name != "scheduling-worker" {
		message := "failed to create listener"
		if name == "server" {
			message = "address already in use"
		}
		reject(t, bin, dir, cover, message, append(append([]string{}, pg...), commandPortSetting(name)+"="+strconv.Itoa(port))...)
	}
	return port, release
}

var unavailableRedisTLS = []string{
	"REDIS_TLS_ENABLED=true", "REDIS_TLS_CERT_FILE=missing-client.pem", "REDIS_TLS_KEY_FILE=missing-client.key",
}

// Jobs acquires a valid database before the Redis certificate error. This
// exercises partial startup and the production database defer.
func TestIntegrationNativePartialAcquisitionFailure(t *testing.T) {
	if testing.Short() {
		t.Skip("real PostgreSQL integration")
	}
	const name = "jobs-service"
	pg := postgresEnv(t)
	bin, cover := build(t, name)
	reject(t, bin, keys(t, name), cover, "missing-client.pem", append(pg, unavailableRedisTLS...)...)
	assertCoverage(t, cover, name)
}

func waitReady(ctx context.Context, t *testing.T, done <-chan error, out *outputBuffer, ready func() bool) {
	t.Helper()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if ready() {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("command exited before readiness: %v\n%s", err, out.String())
		case <-ctx.Done():
			t.Fatalf("readiness timed out\n%s", out.String())
		case <-ticker.C:
		}
	}
}

func commandPortSetting(name string) string {
	if name == "server" {
		return "SERVER_PORT"
	}
	return "GRPC_PORT"
}

func redisEnv(t *testing.T) []string {
	t.Helper()
	host, port, err := net.SplitHostPort(testkit.RedisAddr(t))
	if err != nil {
		t.Fatal(err)
	}
	return []string{"REDIS_HOST=" + host, "REDIS_PORT=" + port}
}

func waitNativeReady(ctx context.Context, t *testing.T, name string, port int, done <-chan error, output *outputBuffer) {
	t.Helper()
	if name == "scheduling-worker" {
		waitReady(ctx, t, done, output, func() bool { return strings.Contains(output.String(), "successfully scheduled jobs") })
		return
	}
	if name == "server" {
		client := &http.Client{Timeout: 200 * time.Millisecond}
		t.Cleanup(client.CloseIdleConnections)
		waitReady(ctx, t, done, output, func() bool {
			response, err := client.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/auth/login")
			if err != nil {
				return false
			}
			_, readErr := io.Copy(io.Discard, response.Body)
			closeErr := response.Body.Close()
			return readErr == nil && closeErr == nil && response.StatusCode == http.StatusMethodNotAllowed && response.Header.Get("Allow") == http.MethodPost
		})
		return
	}
	conn, err := grpc.NewClient("127.0.0.1:"+strconv.Itoa(port), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Errorf("close native health client: %v", err)
		}
	})
	client := grpc_health_v1.NewHealthClient(conn)
	waitReady(ctx, t, done, output, func() bool {
		callCtx, stop := context.WithTimeout(ctx, 200*time.Millisecond)
		defer stop()
		response, err := client.Check(callCtx, &grpc_health_v1.HealthCheckRequest{Service: name})
		return err == nil && response.Status == grpc_health_v1.HealthCheckResponse_SERVING
	})
}

func TestIntegrationNativeExecutorPartialStartup(t *testing.T) {
	if testing.Short() {
		t.Skip("real Redis integration")
	}
	bin, cover := build(t, "execution-worker")
	dir := keys(t, "execution-worker")
	redis := redisEnv(t)
	for _, service := range []string{"WORKFLOWS", "JOBS", "NOTIFICATIONS"} {
		changes := append(append([]string{}, redis...), service+"_SERVICE_TLS_ENABLED=true", service+"_SERVICE_TLS_CA_FILE=missing-ca.pem")
		reject(t, bin, dir, cover, "missing-ca.pem", changes...)
	}
	changes := append(append([]string{}, redis...), "EXECUTION_WORKER_CONCURRENCY=2", "EXECUTION_WORKER_AWAITING_RECONCILIATION_LIMIT=1")
	reject(t, bin, dir, cover, "awaiting reconciliation limit", changes...)
	assertCoverage(t, cover, "execution-worker")
}
