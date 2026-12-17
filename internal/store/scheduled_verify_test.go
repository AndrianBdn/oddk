package store_test

import (
	"path/filepath"
	"testing"

	"github.com/andrianbdn/oddk/internal/store"
	"github.com/andrianbdn/oddk/internal/store/cron"
)

func TestVerificationMigrationAndInterruptedRun(t *testing.T) {
	st, dir := newTestStoreDir(t)
	// Reopen the schema as it was before 023, with a successful run on disk.
	st.Sqlx.MustExec(`
		ALTER TABLE cron_logs DROP COLUMN verify_status;
		ALTER TABLE cron_logs DROP COLUMN verify_finished_at;
		ALTER TABLE cron_logs DROP COLUMN verify_error;
		DELETE FROM app_migrations WHERE name = '023_snapshot_verification';
	`)
	old, err := st.Cron.CreateLog(cron.SnapshotInstance)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Cron.UpdateLog(old.ID, map[string]any{"backup_status": "ok"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Cron.CompleteLog(old.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.Sqlx.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := store.NewStore(filepath.Join(dir, "oddk.db"), dir, newTestMasterKey(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upgraded.Sqlx.Close() }()
	history := upgraded.Cron
	rec, err := history.GetLatestLogForInstance(cron.SnapshotInstance)
	if err != nil || rec == nil || rec.ID != old.ID || rec.VerifyStatus != nil || rec.BackupStatus == nil || *rec.BackupStatus != "ok" {
		t.Fatalf("old history: %+v, %v", rec, err)
	}
	if err := upgraded.Snapshot.SetPlan(3, 24, 7, 14, "physical"); err != nil {
		t.Fatal(err)
	}
	run, err := history.StartScheduledRun(cron.SnapshotInstance)
	if err != nil || run == nil {
		t.Fatalf("start run: %v, %v", run, err)
	}
	if err := history.UpdateLog(run.ID, map[string]any{"backup_status": "ok", "verify_status": "running"}); err != nil {
		t.Fatal(err)
	}
	if n, err := history.MarkInterruptedRuns(cron.SnapshotInstance); err != nil || n != 1 {
		t.Fatalf("interrupted %d runs: %v", n, err)
	}
	rec, err = history.GetLatestLogForInstance(cron.SnapshotInstance)
	if err != nil || rec == nil || rec.ID != run.ID || rec.CompletedAt == nil || !cron.PhaseFailed(rec.VerifyStatus) || rec.VerifyError == nil ||
		rec.BackupStatus == nil || *rec.BackupStatus != "ok" || rec.BackupError != nil {
		t.Fatalf("interrupted verification: %+v, %v", rec, err)
	}
}
