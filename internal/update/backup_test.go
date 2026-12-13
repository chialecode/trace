package update

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"trace.invalid/trace/internal/storage"
)

func createTestDirLink(t *testing.T, linkPath, target string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		cmd := exec.Command("cmd", "/c", "mklink", "/J", linkPath, target)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mklink /J failed: %v\n%s", err, string(out))
		}
		return
	}
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatalf("symlink failed: %v", err)
	}
}

func TestCreatePreUpdateBackupExcludesCredentialsAndWritesManifest(t *testing.T) {
	dataDir := t.TempDir()
	mustWrite := func(rel, body string) {
		t.Helper()
		full := filepath.Join(dataDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("settings.json", `{"version":1}`)
	mustWrite("subscriptions.json", `{"version":5}`)
	mustWrite("credentials/bilibili.bin", "encrypted-secret")
	mustWrite("credentials/x.bin", "encrypted-x-secret")
	mustWrite("secrets/token.dat", "secret-token")
	mustWrite("cookie-export.txt", "SESSDATA=secret")
	mustWrite(".env.local", "API_KEY=1")
	mustWrite("signing.key", "private-key")
	mustWrite("logs/trace.log", "log-line")

	// Open a REAL live WAL-mode SQLite DB and keep an uncheckpointed row inside -wal.
	liveDBPath := filepath.Join(dataDir, "library.db")
	liveDB, _, _, err := storage.OpenSQLite(liveDBPath)
	if err != nil {
		t.Fatalf("storage.OpenSQLite: %v", err)
	}
	defer liveDB.Close()
	if _, err := liveDB.Exec(`PRAGMA wal_autocheckpoint = 0;`); err != nil {
		t.Fatalf("disable wal_autocheckpoint: %v", err)
	}
	if _, err := liveDB.Exec(`CREATE TABLE items (id TEXT PRIMARY KEY, title TEXT NOT NULL);`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := liveDB.Exec(`INSERT INTO items (id, title) VALUES ('wal-live-1', 'uncheckpointed-row');`); err != nil {
		t.Fatalf("insert wal row: %v", err)
	}
	walStat, err := os.Stat(liveDBPath + "-wal")
	if err != nil || walStat.Size() == 0 {
		t.Fatalf("expected non-empty live -wal sidecar before backup, stat=%v err=%v", walStat, err)
	}

	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	manifest, err := CreatePreUpdateBackup(dataDir, "0.1.2", now)
	if err != nil {
		t.Fatalf("CreatePreUpdateBackup: %v", err)
	}
	if manifest.TargetVersion != "0.1.2" {
		t.Fatalf("TargetVersion = %q, want 0.1.2", manifest.TargetVersion)
	}

	backed := map[string]BackupFileEntry{}
	for _, f := range manifest.Files {
		backed[f.Path] = f
	}
	for _, want := range []string{"settings.json", "subscriptions.json", "library.db"} {
		if _, ok := backed[want]; !ok {
			t.Fatalf("expected %q in backup manifest, got %+v", want, manifest.Files)
		}
		if len(backed[want].SHA256) != 64 {
			t.Fatalf("invalid SHA256 for %q: %q", want, backed[want].SHA256)
		}
	}

	backupPath := filepath.Join(dataDir, backupRootDirName, manifest.BackupDir)
	for _, forbidden := range []string{
		"credentials",
		"secrets",
		"cookie-export.txt",
		".env.local",
		"signing.key",
		"logs",
		"library.db-wal",
		"library.db-shm",
	} {
		if _, err := os.Lstat(filepath.Join(backupPath, forbidden)); !os.IsNotExist(err) {
			t.Fatalf("forbidden secret/excluded path %q was copied into backup", forbidden)
		}
	}

	// Verify the backed-up library.db passes PRAGMA quick_check and contains the
	// uncheckpointed WAL row without needing -wal/-shm sidecars.
	backedDBPath := filepath.Join(backupPath, "library.db")
	verifyDB, err := sql.Open("sqlite", backedDBPath)
	if err != nil {
		t.Fatalf("open backed-up library.db: %v", err)
	}
	defer verifyDB.Close()
	var quickCheck string
	if err := verifyDB.QueryRow(`PRAGMA quick_check;`).Scan(&quickCheck); err != nil || !strings.EqualFold(quickCheck, "ok") {
		t.Fatalf("backed-up library.db quick_check = %q (err=%v), want ok", quickCheck, err)
	}
	var gotTitle string
	if err := verifyDB.QueryRow(`SELECT title FROM items WHERE id = 'wal-live-1';`).Scan(&gotTitle); err != nil || gotTitle != "uncheckpointed-row" {
		t.Fatalf("backed-up library.db missing uncheckpointed WAL row: title=%q err=%v", gotTitle, err)
	}
	_ = verifyDB.Close()

	rawManifest, err := os.ReadFile(filepath.Join(backupPath, backupManifestFile))
	if err != nil {
		t.Fatalf("read backup-manifest.json: %v", err)
	}
	var decoded BackupManifest
	if err := json.Unmarshal(rawManifest, &decoded); err != nil {
		t.Fatalf("unmarshal backup-manifest.json: %v", err)
	}
	if len(decoded.Files) != 3 {
		t.Fatalf("manifest files = %d, want 3", len(decoded.Files))
	}

	// Verify retention keeps only the 3 newest snapshots.
	for i := 1; i <= 4; i++ {
		if _, err := CreatePreUpdateBackup(dataDir, "0.1.2", now.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("backup %d: %v", i, err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(dataDir, backupRootDirName))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), backupDirPrefix) {
			count++
		}
	}
	if count != maxRetainedBackups {
		t.Fatalf("retained backups = %d, want %d", count, maxRetainedBackups)
	}
}

func TestCreatePreUpdateBackupFailsClosedOnCorruptSQLite(t *testing.T) {
	dataDir := t.TempDir()
	corrupt := append([]byte("SQLite format 3\x00"), make([]byte, 512)...)
	for i := 16; i < len(corrupt); i++ {
		corrupt[i] = 0xFF
	}
	if err := os.WriteFile(filepath.Join(dataDir, "library.db"), corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := CreatePreUpdateBackup(dataDir, "0.1.2", time.Now())
	if !errors.Is(err, ErrBackupFailed) {
		t.Fatalf("expected ErrBackupFailed on corrupt SQLite DB, got: %v", err)
	}
}

func TestCreatePreUpdateBackupRejectsSymlinkAndJunctionEscapes(t *testing.T) {
	t.Run("rejects backups dir being a junction or symlink BEFORE mkdir/writes", func(t *testing.T) {
		dataDir := t.TempDir()
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(dataDir, "settings.json"), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		createTestDirLink(t, filepath.Join(dataDir, backupRootDirName), outside)

		_, err := CreatePreUpdateBackup(dataDir, "0.1.2", time.Now())
		if !errors.Is(err, ErrBackupFailed) || !errors.Is(err, ErrBackupSymlinkEscape) {
			t.Fatalf("err = %v, want ErrBackupFailed wrapping ErrBackupSymlinkEscape", err)
		}
		// Ensure ZERO files were written into the outside target directory.
		entries, rerr := os.ReadDir(outside)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if len(entries) != 0 {
			t.Fatalf("outside directory was modified despite junction rejection: %v", entries)
		}
	})

	t.Run("rejects junction or symlink nested inside dataDir", func(t *testing.T) {
		dataDir := t.TempDir()
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "escape.txt"), []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		createTestDirLink(t, filepath.Join(dataDir, "escaped"), outside)

		_, err := CreatePreUpdateBackup(dataDir, "0.1.2", time.Now())
		if !errors.Is(err, ErrBackupFailed) || !errors.Is(err, ErrBackupSymlinkEscape) {
			t.Fatalf("err = %v, want ErrBackupFailed wrapping ErrBackupSymlinkEscape", err)
		}
		if _, statErr := os.Lstat(filepath.Join(dataDir, backupRootDirName)); !os.IsNotExist(statErr) {
			t.Fatalf("backups directory should not be created when pre-scan rejects escape")
		}
	})
}

type stubBackupEngine struct {
	rel         *Release
	installRuns int
}

func (e *stubBackupEngine) Enabled() bool { return true }
func (e *stubBackupEngine) Check(context.Context) (*Release, error) {
	return e.rel, nil
}
func (e *stubBackupEngine) Install(context.Context, func(int64, int64)) error {
	e.installRuns++
	return nil
}

func TestControllerBlocksInstallWhenPreUpdateBackupFails(t *testing.T) {
	eng := &stubBackupEngine{rel: &Release{Version: "0.1.2"}}
	backupCalled := false
	ctrl := NewController(Options{
		Engine:         eng,
		Channel:        "release",
		CurrentVersion: "0.1.1",
		Prefs:          func() Prefs { return Prefs{AutoCheck: true, AutoDownload: true} },
		PreUpdateBackup: func(ver string) error {
			backupCalled = true
			if ver != "0.1.2" {
				t.Fatalf("backup version = %q, want 0.1.2", ver)
			}
			return errors.Join(ErrBackupFailed, ErrBackupSymlinkEscape)
		},
	})

	ctrl.CheckNow(context.Background())
	if !backupCalled {
		t.Fatal("expected PreUpdateBackup to be called before Engine.Install")
	}
	if eng.installRuns != 0 {
		t.Fatalf("Engine.Install ran %d times despite backup failure", eng.installRuns)
	}
	st := ctrl.State()
	if st.Phase != PhaseAvailable || !st.MessageError {
		t.Fatalf("state after backup failure = phase:%s msgErr:%v msg:%q", st.Phase, st.MessageError, st.Message)
	}
}
