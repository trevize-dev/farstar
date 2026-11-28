package local

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5"
)

// Postgres is a database the local server runs against. The embedded one is
// the default; tests inject their own.
type Postgres interface {
	// Start returns a connection string once the database accepts
	// connections.
	Start(ctx context.Context) (string, error)
	Stop() error
}

// PostgresConfig configures the embedded Postgres.
type PostgresConfig struct {
	// Dir holds the cache, the binaries, the data and the runtime files.
	Dir      string
	LogPath  string
	Port     int
	Password string
	// Mirror is a Maven repository with the zonky binaries; empty is
	// Maven Central.
	Mirror string
}

// The Postgres build that local mode runs: the zonky.io embedded-postgres
// binaries (https://github.com/zonkyio/embedded-postgres-binaries), the
// distribution github.com/fergusstrange/embedded-postgres uses. They are
// fetched once from Maven Central into <state dir>/postgres/cache.
//
// The library checks a download against the .sha256 file next to it, but
// skips the check when that file cannot be fetched. So Farstar downloads the
// archive itself and verifies it against the checksums pinned here, which
// were taken from Maven Central's .sha256 files for this exact version.
const (
	postgresVersion = embeddedpostgres.V18 // "18.3.0"
	postgresMajor   = "18"
	mavenCentral    = "https://repo1.maven.org/maven2"
)

var postgresSHA256 = map[string]string{
	"darwin-amd64":         "cb68c57232945f5e74db946e6077d70cec56bfed35959b21acc750cc80ca0977",
	"darwin-arm64v8":       "a18ec9ec6a905e04f5a08a8f7870bddadd635feb54dee332a3daf80fada3cb1a",
	"linux-amd64":          "1974c3a59c3ae010e9818e81637e425aad94eaac26e4ef533b42e081fe7ca345",
	"linux-arm64v8":        "1fb555a6602c13a113ab1f0cc9224d599948e85e51ac5f001393605505eaf78e",
	"linux-amd64-alpine":   "510fd314da39f1eeccef774a92428474168fedf55403342548e2adeaed66b483",
	"linux-arm64v8-alpine": "e8204cd252eced653bacf680f7f0f3db2d71fb87186ffeaa97dddb4c9b9697d6",
}

// postgresPlatform names the zonky build for this machine, exactly as the
// library's version strategy does.
func postgresPlatform(goos, goarch string, alpine bool) (string, error) {
	arch := goarch
	if arch == "arm64" {
		arch = "arm64v8"
	}
	p := goos + "-" + arch
	if goos == "linux" && alpine {
		p += "-alpine"
	}
	if _, ok := postgresSHA256[p]; !ok {
		return "", fmt.Errorf("no embedded Postgres for %s/%s: local mode supports macOS and Linux on amd64 and arm64 (set FARSTAR_DATABASE_URL-based self-hosting instead, see docs/configuration.md)", goos, goarch)
	}
	return p, nil
}

func isAlpine() bool {
	_, err := os.Stat("/etc/alpine-release")
	return err == nil
}

type embedded struct {
	cfg PostgresConfig
	ep  *embeddedpostgres.EmbeddedPostgres
	log *os.File
}

// NewEmbeddedPostgres returns the default Postgres launcher.
func NewEmbeddedPostgres(cfg PostgresConfig) Postgres { return &embedded{cfg: cfg} }

func (e *embedded) paths() (cache, bin, data, run string) {
	return filepath.Join(e.cfg.Dir, "cache"),
		filepath.Join(e.cfg.Dir, "bin-"+string(postgresVersion)),
		filepath.Join(e.cfg.Dir, "data"),
		filepath.Join(e.cfg.Dir, "run")
}

func (e *embedded) Start(ctx context.Context) (string, error) {
	if isRoot() {
		return "", errors.New("PostgreSQL refuses to run as root: run farstar local as a normal user")
	}
	platform, err := postgresPlatform(runtime.GOOS, runtime.GOARCH, isAlpine())
	if err != nil {
		return "", err
	}
	cache, bin, data, run := e.paths()
	for _, d := range []string{cache, run} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", err
		}
	}
	// The library names its cache file <os>-<arch>-<version>.txz; filling
	// it ourselves means it never downloads anything.
	cacheFile := filepath.Join(cache, fmt.Sprintf("embedded-postgres-binaries-%s-%s.txz", platform, postgresVersion))
	if _, err := os.Stat(filepath.Join(bin, "bin", "pg_ctl")); err != nil {
		if _, err := os.Stat(cacheFile); err != nil {
			if err := fetchPostgres(ctx, e.cfg.Mirror, platform, cacheFile); err != nil {
				return "", err
			}
		}
	}
	if err := checkDataDir(data); err != nil {
		return "", err
	}
	// A server that was killed leaves its Postgres running: stop it.
	if _, err := os.Stat(filepath.Join(data, "postmaster.pid")); err == nil {
		if pgctl := filepath.Join(bin, "bin", "pg_ctl"); fileExists(pgctl) {
			stop := exec.CommandContext(ctx, pgctl, "stop", "-D", data, "-m", "fast", "-w")
			_ = stop.Run()
		}
	}

	if err := os.MkdirAll(filepath.Dir(e.cfg.LogPath), 0o700); err != nil {
		return "", err
	}
	logf, err := os.OpenFile(e.cfg.LogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	e.log = logf
	cfg := embeddedpostgres.DefaultConfig().
		Version(postgresVersion).
		Port(uint32(e.cfg.Port)).
		Username("farstar").
		Password(e.cfg.Password).
		// The library only creates its database on a fresh initdb; after an
		// interrupted first start it would wait for it forever. Point it at
		// the database initdb always makes, and create ours below.
		Database("postgres").
		CachePath(cache).
		BinariesPath(bin).
		DataPath(data).
		// RuntimePath is emptied on every start; nothing else lives there.
		RuntimePath(run).
		StartTimeout(90 * time.Second).
		Logger(logf).
		StartParameters(map[string]string{
			"listen_addresses": "127.0.0.1",
			// TCP on loopback only. A Unix socket under the state
			// directory can exceed the 103-byte path limit, and one in
			// /tmp would be shared with other Postgres installs.
			"unix_socket_directories": "",
			"max_connections":         "100",
		})
	e.ep = embeddedpostgres.NewDatabase(cfg)
	// The library writes its own log copy to a new file in the system
	// temp directory on every start and never removes it. Point the temp
	// directory at a private one under the state directory while it
	// starts, and clear that directory on every start and stop.
	tmp := e.tmpDir()
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return "", err
	}
	removeLibraryLogs(tmp)
	restoreTemp := setTempDir(tmp)
	done := make(chan error, 1)
	go func() { done <- e.ep.Start() }()
	select {
	case err = <-done:
		restoreTemp()
	case <-ctx.Done():
		go func() { <-done; restoreTemp() }()
		return "", ctx.Err()
	}
	if err != nil {
		e.ep = nil
		return "", fmt.Errorf("start embedded Postgres (log: %s): %w", e.cfg.LogPath, err)
	}
	dsn := func(db string) string {
		u := url.URL{
			Scheme:   "postgres",
			User:     url.UserPassword("farstar", e.cfg.Password),
			Host:     fmt.Sprintf("127.0.0.1:%d", e.cfg.Port),
			Path:     "/" + db,
			RawQuery: "sslmode=disable",
		}
		return u.String()
	}
	if err := ensureDatabase(ctx, dsn("postgres"), "farstar"); err != nil {
		_ = e.Stop()
		return "", err
	}
	return dsn("farstar"), nil
}

// ensureDatabase creates the database name unless it exists.
func ensureDatabase(ctx context.Context, adminDSN, name string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return fmt.Errorf("connect to the embedded Postgres: %w", err)
	}
	defer conn.Close(context.Background())
	var exists bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	_, err = conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize())
	return err
}

func (e *embedded) Stop() error {
	var err error
	if e.ep != nil {
		err = e.ep.Stop()
		e.ep = nil
	}
	// After Stop: the library reads its log file one last time there.
	removeLibraryLogs(e.tmpDir())
	if e.log != nil {
		e.log.Close()
		e.log = nil
	}
	return err
}

// tmpDir holds the library's temporary log file.
func (e *embedded) tmpDir() string { return filepath.Join(e.cfg.Dir, "tmp") }

// removeLibraryLogs deletes the log files embedded-postgres left in dir.
func removeLibraryLogs(dir string) {
	matches, _ := filepath.Glob(filepath.Join(dir, "embedded_postgres_log*"))
	for _, m := range matches {
		_ = os.Remove(m)
	}
}

// tempDirMu serialises setTempDir callers.
var tempDirMu sync.Mutex

// setTempDir makes os.TempDir return dir until the returned function is
// called. It changes the process environment, so it is only used for the
// short Postgres start before the local server serves anything; a temp
// file someone else creates meanwhile lands in dir, which is private.
func setTempDir(dir string) (restore func()) {
	tempDirMu.Lock()
	name := "TMPDIR"
	if runtime.GOOS == "windows" {
		name = "TMP"
	}
	old, had := os.LookupEnv(name)
	_ = os.Setenv(name, dir)
	return sync.OnceFunc(func() {
		if had {
			_ = os.Setenv(name, old)
		} else {
			_ = os.Unsetenv(name)
		}
		tempDirMu.Unlock()
	})
}

// checkDataDir refuses to let the library wipe a data directory: it
// re-initialises one whose PG_VERSION does not match, which would delete
// every sandbox record after a Postgres upgrade.
func checkDataDir(data string) error {
	raw, err := os.ReadFile(filepath.Join(data, "PG_VERSION"))
	if err == nil {
		if got := strings.TrimSpace(string(raw)); got != postgresMajor {
			return fmt.Errorf("the database in %s is PostgreSQL %s, this farstar runs %s: upgrade it with pg_upgrade or move it away to start over", data, got, postgresMajor)
		}
		return nil
	}
	entries, err := os.ReadDir(data)
	if err != nil || len(entries) == 0 {
		return nil // missing or empty: initdb creates it
	}
	return fmt.Errorf("%s is not empty but holds no PostgreSQL database; move it away to start over", data)
}

// fetchPostgres downloads the zonky jar for platform, verifies its SHA-256
// against the pinned value and extracts the .txz inside to dst.
func fetchPostgres(ctx context.Context, mirror, platform, dst string) error {
	if mirror == "" {
		mirror = mavenCentral
	}
	want := postgresSHA256[platform]
	name := fmt.Sprintf("embedded-postgres-binaries-%s", platform)
	jarURL := fmt.Sprintf("%s/io/zonky/test/postgres/%s/%s/%s-%s.jar", strings.TrimRight(mirror, "/"), name, postgresVersion, name, postgresVersion)

	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jarURL, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download PostgreSQL from %s: %w", jarURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download PostgreSQL from %s: %s", jarURL, resp.Status)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".pg-*.jar")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, sum), resp.Body)
	if err != nil {
		return fmt.Errorf("download PostgreSQL from %s: %w", jarURL, err)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != want {
		return fmt.Errorf("PostgreSQL download from %s has SHA-256 %s, expected %s: refusing to use it", jarURL, got, want)
	}
	zr, err := zip.NewReader(tmp, n)
	if err != nil {
		return fmt.Errorf("%s: %w", jarURL, err)
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || !strings.HasSuffix(f.Name, ".txz") {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.CreateTemp(filepath.Dir(dst), ".pg-*.txz")
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(out, rc)
		rc.Close()
		if err := errors.Join(err, out.Close()); err != nil {
			os.Remove(out.Name())
			return err
		}
		if err := os.Rename(out.Name(), dst); err != nil {
			os.Remove(out.Name())
			return err
		}
		return nil
	}
	return fmt.Errorf("%s holds no PostgreSQL archive", jarURL)
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
