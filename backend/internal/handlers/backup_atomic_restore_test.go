package handlers

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"shiftworkbench/internal/config"
	"shiftworkbench/internal/db"
	"shiftworkbench/internal/models"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func setupAtomicRestoreDB(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	livePath := filepath.Join(dir, "swb.db")

	d, err := gorm.Open(sqlite.Open(db.DSN(livePath)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateAll(d); err != nil {
		t.Fatal(err)
	}
	if err := d.Create(&models.Log{Action: "base-row"}).Error; err != nil {
		t.Fatal(err)
	}

	oldDB := db.DB
	oldCfg := config.C
	db.DB = d
	cfgCopy := config.Config{}
	if config.C != nil {
		cfgCopy = *config.C
	}
	cfgCopy.DBPath = livePath
	cfgCopy.BackupDir = filepath.Join(dir, "backups")
	config.C = &cfgCopy
	if _, err := backupDir(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = db.CloseCurrent()
		db.DB = oldDB
		config.C = oldCfg
		db.SetRestoring(false)
		restoreReopenDB = db.Reopen
	})
	return livePath
}

func TestRestoreBackupAtomicSwapAndRollbackSnapshot(t *testing.T) {
	livePath := setupAtomicRestoreDB(t)

	// Create a snapshot backup containing "from-backup" row
	if err := db.DB.Exec("INSERT INTO logs(action) VALUES('from-backup')").Error; err != nil {
		t.Fatal(err)
	}
	srcName := "swb-backup-test-atomic.db"
	srcPath := filepath.Join(config.C.BackupDir, srcName)
	if err := snapshotDB(srcPath); err != nil {
		t.Fatal(err)
	}

	// Write extra row AFTER snapshot — must vanish in restored DB but exist in rollback snapshot
	if err := db.DB.Exec("INSERT INTO logs(action) VALUES('after-backup-live-only')").Error; err != nil {
		t.Fatal(err)
	}
	_ = livePath

	if err := RestoreBackup(srcName); err != nil {
		t.Fatalf("RestoreBackup failed: %v", err)
	}
	if db.IsRestoring() {
		t.Fatal("restoring flag should be cleared after RestoreBackup returns")
	}
	var cnt int64
	db.DB.Raw("SELECT COUNT(*) FROM logs WHERE action='from-backup'").Scan(&cnt)
	if cnt != 1 {
		t.Fatalf("restored DB should have from-backup row, got %d", cnt)
	}
	db.DB.Raw("SELECT COUNT(*) FROM logs WHERE action='after-backup-live-only'").Scan(&cnt)
	if cnt != 0 {
		t.Fatalf("restored DB still contains post-snapshot row: %d", cnt)
	}
	// Verify rollback snapshot contains pre-restore live state
	rbDB, err := gorm.Open(sqlite.Open("file:"+livePath+".bak-before-restore?mode=ro"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeGorm(rbDB)
	rbDB.Raw("SELECT COUNT(*) FROM logs WHERE action='after-backup-live-only'").Scan(&cnt)
	if cnt != 1 {
		t.Fatalf("rollback snapshot missing pre-restore data: %d", cnt)
	}
}

func TestRestoreBackupAutoRollbackWhenReopenFails(t *testing.T) {
	livePath := setupAtomicRestoreDB(t)
	srcName := "swb-backup-test-failreopen.db"
	srcPath := filepath.Join(config.C.BackupDir, srcName)
	if err := snapshotDB(srcPath); err != nil {
		t.Fatal(err)
	}
	db.DB.Exec("INSERT INTO logs(action) VALUES('keep-me-original-live')")

	origReopen := restoreReopenDB
	restoreReopenDB = func() error {
		// First call (after swap) fails once; subsequent calls (rollback reopen) delegate to real Reopen
		restoreReopenDB = origReopen
		return contextDeadlineErrForTest{}
	}

	err := RestoreBackup(srcName)
	if err == nil {
		t.Fatal("expected error when first reopen fails")
	}
	// Verify live DB was rolled back and works via global handle
	var cnt int64
	db.DB.Raw("SELECT COUNT(*) FROM logs WHERE action='keep-me-original-live'").Scan(&cnt)
	if cnt != 1 {
		t.Fatalf("original live row lost after rollback, count=%d (livePath=%s)", cnt, livePath)
	}
	if db.IsRestoring() {
		t.Fatal("restoring flag should be reset after rollback")
	}
}

type contextDeadlineErrForTest struct{}

func (contextDeadlineErrForTest) Error() string { return "simulated reopen failure" }

func TestRestoreMaintenanceGuardBlocksAPIOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(RestoreMaintenanceGuard())
	r.GET("/api/tasks", func(c *gin.Context) { c.Status(200) })
	r.GET("/api/health", func(c *gin.Context) { c.Status(200) })
	r.GET("/health", func(c *gin.Context) { c.Status(200) })

	db.SetRestoring(true)
	defer db.SetRestoring(false)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/api/tasks", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 during restore, got %d", w.Code)
	}
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, httptest.NewRequest("GET", "/api/health", nil))
	if w2.Code != 200 {
		t.Fatalf("health should remain 200, got %d", w2.Code)
	}
	w3 := httptest.NewRecorder()
	r.ServeHTTP(w3, httptest.NewRequest("GET", "/health", nil))
	if w3.Code != 200 {
		t.Fatalf("root health should remain 200, got %d", w3.Code)
	}
}

func TestImportBackupRejectsCorruptAndOversizeWithoutTouchingLive(t *testing.T) {
	gin.SetMode(gin.TestMode)
	livePath := setupAtomicRestoreDB(t)

	doUpload := func(content []byte) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, err := mw.CreateFormFile("file", "evil.db")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write(content)
		mw.Close()

		req := httptest.NewRequest("POST", "/api/backups/import", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = req
		ImportBackupHandler(c)
		return w
	}

	// 1) non-SQLite garbage -> rejected 400, original live data intact
	w := doUpload([]byte("this is not a sqlite database at all, corrupt payload"))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("corrupt upload expected 400, got %d: %s", w.Code, w.Body.String())
	}
	var cnt int64
	db.DB.Raw("SELECT COUNT(*) FROM logs WHERE action='base-row'").Scan(&cnt)
	if cnt != 1 {
		t.Fatalf("live DB modified by rejected upload: count=%d", cnt)
	}

	// 2) oversize limit -> rejected
	origLimit := maxBackupImportBytes
	maxBackupImportBytes = 64
	t.Cleanup(func() { maxBackupImportBytes = origLimit })
	w2 := doUpload(bytes.Repeat([]byte("A"), 4096))
	if w2.Code != http.StatusBadRequest {
		t.Fatalf("oversize upload expected 400, got %d: %s", w2.Code, w2.Body.String())
	}
	_ = livePath
}
