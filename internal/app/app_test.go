package app

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Reinaldo-Porfirio/avanet/internal/config"
	"github.com/Reinaldo-Porfirio/avanet/internal/storage"
)

type result struct {
	code   int
	stdout string
	stderr string
}

func runMain(ctx context.Context, args []string, vars map[string]string) result {
	var stdout, stderr bytes.Buffer
	code := Main(ctx, args, Env{
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: func(key string) string { return vars[key] },
	})
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func TestVersion(t *testing.T) {
	r := runMain(context.Background(), []string{"version"}, nil)
	if r.code != ExitOK || !strings.HasPrefix(r.stdout, "avanet ") {
		t.Errorf("version: code %d, stdout %q", r.code, r.stdout)
	}
}

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{
		{"bogus"},
		{"version", "extra"},
		{"run", "extra"},
		{"run", "-no-such-flag"},
	} {
		r := runMain(context.Background(), args, nil)
		if r.code != ExitUsage {
			t.Errorf("%v: code %d, want %d", args, r.code, ExitUsage)
		}
		if !strings.Contains(r.stderr, "Uso:") {
			t.Errorf("%v: usage not printed to stderr", args)
		}
	}
}

func TestHelp(t *testing.T) {
	r := runMain(context.Background(), []string{"help"}, nil)
	if r.code != ExitOK || !strings.Contains(r.stdout, "Comandos:") {
		t.Errorf("help: code %d, stdout %q", r.code, r.stdout)
	}
}

// cancelOnWrite cancels a context the first time something is written to it,
// which happens when the agent announces it is running.
type cancelOnWrite struct {
	buf    bytes.Buffer
	cancel context.CancelFunc
}

func (w *cancelOnWrite) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	w.cancel()
	return n, err
}

// TestRunStartsAndStopsCleanly simulates Ctrl+C right after startup: the agent
// must have created its files and must exit with success.
func TestRunStartsAndStopsCleanly(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "AvaNet")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stdout := &cancelOnWrite{cancel: cancel}
	var stderr bytes.Buffer

	code := Main(ctx, nil, Env{
		Stdout: stdout,
		Stderr: &stderr,
		Getenv: func(key string) string { return map[string]string{config.EnvDataDir: dataDir}[key] },
	})
	if code != ExitOK {
		t.Fatalf("run: code %d, stderr %q", code, stderr.String())
	}
	if !strings.Contains(stdout.buf.String(), "em execução") {
		t.Errorf("startup message missing, stdout %q", stdout.buf.String())
	}

	for _, name := range []string{"avanet.db", filepath.Join("logs", "avanet.log")} {
		if _, err := os.Stat(filepath.Join(dataDir, name)); err != nil {
			t.Errorf("%s not created: %v", name, err)
		}
	}
}

func TestRunInterruptedDuringStartupIsNotAFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	r := runMain(ctx, nil, map[string]string{config.EnvDataDir: filepath.Join(t.TempDir(), "AvaNet")})
	if r.code != ExitOK {
		t.Errorf("code %d, want %d (stderr %q)", r.code, ExitOK, r.stderr)
	}
}

func TestRunReportsInvalidConfig(t *testing.T) {
	r := runMain(context.Background(), []string{"run"}, map[string]string{config.EnvDataDir: "relative"})
	if r.code != ExitFailure {
		t.Errorf("code %d, want %d (stderr %q)", r.code, ExitFailure, r.stderr)
	}
}

// A power cut or a dying disk can leave the history unreadable. The monitor
// must still start, and the damaged file must survive.
func TestRunReplacesDamagedDatabase(t *testing.T) {
	garbage := bytes.Repeat([]byte("not a database "), 1000)
	truncated := damagedDatabase(t)
	for name, content := range map[string][]byte{"garbage": garbage, "damaged pages": truncated} {
		t.Run(name, func(t *testing.T) {
			dataDir := filepath.Join(t.TempDir(), "AvaNet")
			if err := os.MkdirAll(dataDir, 0o700); err != nil {
				t.Fatal(err)
			}
			database := filepath.Join(dataDir, "avanet.db")
			if err := os.WriteFile(database, content, 0o600); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var stderr bytes.Buffer
			code := Main(ctx, nil, Env{
				Stdout: &cancelOnWrite{cancel: cancel}, Stderr: &stderr,
				Getenv: func(key string) string { return map[string]string{config.EnvDataDir: dataDir}[key] },
			})
			if code != ExitOK {
				t.Fatalf("code %d, stderr %q", code, stderr.String())
			}
			if !strings.Contains(stderr.String(), "danificado") {
				t.Errorf("the user was not told: stderr %q", stderr.String())
			}
			kept, err := filepath.Glob(database + ".danificado-*")
			if err != nil || len(kept) == 0 {
				t.Fatalf("damaged file not kept: %v, %v", kept, err)
			}
			got, err := os.ReadFile(kept[0])
			if err != nil || !bytes.Equal(got, content) {
				t.Errorf("the kept file differs from the damaged one (error: %v)", err)
			}
		})
	}
}

// damagedDatabase is a real database with its middle overwritten.
func damagedDatabase(t *testing.T) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x.db")
	db, err := storage.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(content) / 4; i < len(content)*3/4; i++ {
		content[i] = 0xAA
	}
	return content
}

// Going back to an older AvaNet must not touch the newer history.
func TestRunRefusesNewerDatabase(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "AvaNet")
	vars := map[string]string{config.EnvDataDir: dataDir}
	if r := runMain(t.Context(), []string{"status"}, vars); r.code != ExitOK { // creates it
		t.Fatalf("status: %+v", r)
	}
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "avanet.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, execErr := db.ExecContext(t.Context(), "INSERT INTO schema_migrations VALUES (9999, 'future', 'x', 0)")
	if err := errors.Join(execErr, db.Close()); err != nil {
		t.Fatal(err)
	}

	r := runMain(t.Context(), nil, vars)
	if r.code != ExitFailure || !strings.Contains(r.stderr, "versão mais nova") {
		t.Errorf("run = %+v, want a refusal the user understands", r)
	}
	if aside, err := filepath.Glob(filepath.Join(dataDir, "*danificado*")); err != nil || len(aside) != 0 {
		t.Errorf("a healthy newer database was set aside: %v, %v", aside, err)
	}
}
