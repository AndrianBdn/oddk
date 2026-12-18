package daemon

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrianbdn/oddk/internal/operations"
	"github.com/andrianbdn/oddk/internal/store"
)

func TestPITRAutoSelectionRequiresOmittedSource(t *testing.T) {
	dir := t.TempDir()
	db, err := store.NewStore(filepath.Join(dir, "test.db"), dir, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Sqlx.Close() }()
	s := Server{executor: operations.NewExecutor(), opDeps: &operations.Dependencies{Store: db}, backupDir: dir}
	for _, part := range []string{"", `,"snapshotId":0`, `,"snapshotId":null`, `,"filePath":""`, `,"s3Uri":""`, `,"snapshodId":2`, `,"snapshotId":0,"filePath":"test"`} {
		req := httptest.NewRequest("POST", "/api/snapshot/restore-instance-to", strings.NewReader(`{"instance":"app","to":"2026-01-01T00:00:00Z"`+part+`}`))
		w := httptest.NewRecorder()
		s.handleSnapshotRestoreInstance(w, req)
		if w.Code != 400 || strings.Contains(w.Body.String(), "no retained PITR base") != (part == "") {
			t.Errorf("selector %q -> %d %s", part, w.Code, w.Body.String())
		}
	}
}
