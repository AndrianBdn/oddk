package operations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrianbdn/oddk/internal/compression"
	"github.com/andrianbdn/oddk/internal/rfc3339time"
	"github.com/andrianbdn/oddk/internal/store/notifications"
	snapshotstore "github.com/andrianbdn/oddk/internal/store/snapshot"
)

func scheduledTestDeps(t *testing.T) *Dependencies {
	t.Helper()
	st, dir := newTestStore(t)
	if err := st.Snapshot.SetPlan(3, 24, 7, 30, "physical"); err != nil {
		t.Fatal(err)
	}
	return &Dependencies{Store: st, DataDir: dir, BackupDir: t.TempDir(), Archives: testCompressor(t)}
}

// Exercise the real notification sender against a local webhook.
func cronMessages(t *testing.T, deps *Dependencies) <-chan string {
	t.Helper()
	messages := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		messages <- string(body)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	config, err := json.Marshal(notifications.WebhookConfig{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deps.Store.Notifications.Create("test", notifications.TypeWebhook, config); err != nil {
		t.Fatal(err)
	}
	return messages
}

func TestSnapshotCatalogueFailurePreservesFileAndAlerts(t *testing.T) {
	deps := scheduledTestDeps(t)
	messages := cronMessages(t, deps)
	deps.Store.Sqlx.MustExec(`CREATE TRIGGER reject_snapshot BEFORE INSERT ON snapshot_history
		BEGIN SELECT RAISE(ABORT, 'catalogue unavailable'); END`)
	op := NewSnapshotCronTaskOp(deps, deps.BackupDir)
	if err := op.Execute(t.Context()); err != nil {
		t.Fatal(err)
	}
	log, err := deps.Store.Cron.GetLatestLogForInstance(SnapshotCronInstance)
	if err != nil {
		t.Fatal(err)
	}
	if log == nil || log.CompletedAt == nil || log.BackupStatus == nil || *log.BackupStatus != "fail" ||
		log.BackupError == nil || log.BackupUploadStatus != nil || log.VerifyStatus == nil || *log.VerifyStatus != "ok" {
		t.Fatalf("incorrect phase results: %+v", log)
	}
	paths, err := filepath.Glob(filepath.Join(deps.BackupDir, "*"+compression.EncryptedSuffix))
	if err != nil || len(paths) != 1 {
		t.Fatalf("expected retained archive, got %v (%v)", paths, err)
	}
	if _, err := deps.Archives.VerifyTarZstd(t.Context(), paths[0]); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(*log.BackupError, paths[0]) || !strings.Contains(*log.BackupError, "catalogue unavailable") {
		t.Fatalf("missing archive path or cause: %s", *log.BackupError)
	}
	if len(messages) != 1 {
		t.Fatalf("got %d notifications, want 1", len(messages))
	}
	body := <-messages
	if !strings.Contains(body, paths[0]) || !strings.Contains(body, "Scheduled Snapshot Failed") ||
		strings.Contains(body, "NO NEW ARCHIVE") || strings.Contains(body, "EMPTY clusters") {
		t.Fatalf("misleading notification: %s", body)
	}
}

func TestBackupCatalogueFailureReturnsNoRollbackID(t *testing.T) {
	deps := scheduledTestDeps(t)
	deps.Store.Sqlx.MustExec(`CREATE TRIGGER reject_backup BEFORE INSERT ON backup_history
		BEGIN SELECT RAISE(ABORT, 'catalogue unavailable'); END`)
	path := filepath.Join(deps.BackupDir, "rollback"+compression.EncryptedSuffix)
	record, err := recordBackup(deps, &BackupRDBMSParams{Name: "billing"}, path, compression.Written{Size: 10}, time.Now())
	if _, ok := errors.AsType[*archiveCatalogueError](err); !ok || record != nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("unindexed rollback archive: record=%v err=%v", record, err)
	}
}

func TestQueuedSchedulesRecheckBeforeAnyWork(t *testing.T) {
	for _, change := range []string{"pause", "remove"} {
		t.Run(change, func(t *testing.T) {
			deps := offsiteTestDeps(t, func(_ http.ResponseWriter, r *http.Request) {
				t.Errorf("queued job reached S3: %s", r.Method)
			})
			st := deps.Store
			dir := t.TempDir()
			if err := st.Snapshot.SetPlan(3, 24, 7, 30, "physical"); err != nil {
				t.Fatal(err)
			}
			if err := st.Cron.CreatePlan("app", 3, 7, 30); err != nil {
				t.Fatal(err)
			}
			e := NewExecutor()
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			blocker := e.ExecuteAsync(t.Context(), &fakeOp{name: "block", fn: func(context.Context) error {
				close(started)
				<-release
				return nil
			}})
			<-started
			snapshot := e.ExecuteAsync(t.Context(), NewSnapshotCronTaskOp(deps, dir))
			backup := e.ExecuteAsync(t.Context(), NewCronTaskOp(deps, "app"))
			if change == "pause" {
				if err := st.Snapshot.PausePlan("test"); err != nil {
					t.Fatal(err)
				}
				if _, err := st.Cron.PausePlan("app", "test"); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := st.Snapshot.DeletePlan(); err != nil {
					t.Fatal(err)
				}
				if err := st.Cron.DeletePlan("app"); err != nil {
					t.Fatal(err)
				}
			}
			unblock()
			for _, ch := range []<-chan error{blocker, snapshot, backup} {
				if err := <-ch; err != nil {
					t.Fatal(err)
				}
			}
			if logs, err := st.Cron.ListAllLogs(0); err != nil || len(logs) != 0 {
				t.Fatalf("skipped task consumed a slot: %v, %v", logs, err)
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
				t.Fatalf("unexpected capture: %v, %v", files, err)
			}
		})
	}
}

func TestScheduledVerificationFailureAndRecovery(t *testing.T) {
	deps := scheduledTestDeps(t)
	messages := cronMessages(t, deps)
	snap, err := MakeSnapshot(t.Context(), deps, &MakeSnapshotParams{BackupDir: deps.BackupDir})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(snap.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snap.Path, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := NewExecutor()
	for i := range 3 {
		if i == 1 {
			if err := os.WriteFile(snap.Path, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := e.RunScheduledSnapshot(t.Context(), deps, t.TempDir()); err != nil {
			t.Fatal(err)
		}
		log, err := deps.Store.Cron.GetLatestLogForInstance(SnapshotCronInstance)
		if err != nil {
			t.Fatal(err)
		}
		if log == nil || log.BackupStatus == nil || *log.BackupStatus != "ok" || log.VerifyStatus == nil || log.VerifyFinishedAt == nil || log.CompletedAt == nil {
			t.Fatalf("run %d: %+v", i, log)
		}
		if i == 0 {
			if *log.VerifyStatus != "fail" || log.VerifyError == nil || !strings.Contains(*log.VerifyError, snap.Path) || !cronLogFailed(log) {
				t.Fatalf("verification failure missing: %+v", log)
			}
		} else if *log.VerifyStatus != "ok" || log.VerifyError != nil || cronLogFailed(log) {
			t.Fatalf("clean verification reported failure: %+v", log)
		}
	}
	if len(messages) != 2 {
		t.Fatalf("got %d notifications, want failure and recovery", len(messages))
	}
	failure, recovery := <-messages, <-messages
	if !strings.Contains(failure, "snapshot verification") || !strings.Contains(failure, fmt.Sprintf("snapshot %d", snap.ID)) ||
		!strings.Contains(failure, "damaged") || !strings.Contains(recovery, "Scheduled Snapshot Recovered") {
		t.Fatalf("unexpected notifications: %s / %s", failure, recovery)
	}
}

func TestScheduledVerificationChecksEveryS3CopyWithoutDownloading(t *testing.T) {
	requests := make(chan string, 8)
	deps := offsiteTestDeps(t, func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.Path
		switch r.URL.Path {
		case "/bucket/old/intact":
			w.Header().Set("Content-Length", "100")
		case "/bucket/old/truncated":
			w.Header().Set("Content-Length", "10")
		case "/bucket/old/forbidden":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	for _, name := range []string{"intact", "missing", "truncated", "forbidden"} {
		rec := &snapshotstore.Record{Filename: name, LocalPath: name, Status: "completed", Size: 100, CreatedAt: rfc3339time.Now()}
		if err := deps.Store.Snapshot.RecordSnapshot(rec); err != nil {
			t.Fatal(err)
		}
		if err := deps.Store.Snapshot.SetRemoteLocation(rec.ID, "s3://bucket/old/"+name); err != nil {
			t.Fatal(err)
		}
		if err := deps.Store.Snapshot.ClearLocalLocation(rec.ID); err != nil {
			t.Fatal(err)
		}
	}
	err := NewSnapshotCronTaskOp(deps, t.TempDir()).verifyRetained(t.Context())
	if err == nil || !strings.Contains(err.Error(), "3 stored copies") || len(requests) != 4 {
		t.Fatalf("got %d requests, %v", len(requests), err)
	}
	for len(requests) > 0 {
		if request := <-requests; !strings.HasPrefix(request, "HEAD /bucket/old/") {
			t.Fatalf("unexpected request %q", request)
		}
	}
}

// Block only the verification HEAD, after the retention floor has already
// checked this object. An unrelated write may proceed but shutdown must wait.
func TestScheduledVerificationReleasesWriterAndDrains(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var heads atomic.Int32
	deps := offsiteTestDeps(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("unexpected request %s", r.Method)
		}
		if heads.Add(1) == 2 {
			close(started)
			<-release
		}
		w.Header().Set("Content-Length", "100")
	})
	defer unblock()
	if err := deps.Store.Snapshot.SetPlan(3, 24, 7, 30, "physical"); err != nil {
		t.Fatal(err)
	}
	rec := &snapshotstore.Record{Filename: "old", LocalPath: "old", Status: "completed", Size: 100, CreatedAt: rfc3339time.Now()}
	if err := deps.Store.Snapshot.RecordSnapshot(rec); err != nil {
		t.Fatal(err)
	}
	if err := deps.Store.Snapshot.SetRemoteLocation(rec.ID, "s3://bucket/old"); err != nil {
		t.Fatal(err)
	}
	if err := deps.Store.Snapshot.ClearLocalLocation(rec.ID); err != nil {
		t.Fatal(err)
	}

	// Fail capture deliberately. The remaining copy must still be checked.
	e := NewExecutor()
	done := make(chan error, 1)
	missing := filepath.Join(t.TempDir(), "missing")
	go func() { done <- e.RunScheduledSnapshot(t.Context(), deps, missing) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("run ended before verification: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("verification never started")
	}
	select {
	case err := <-e.ExecuteAsync(t.Context(), &fakeOp{name: "independent write", typ: OpTypeWrite}):
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("verification blocked writes")
	}
	e.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := e.Drain(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown did not wait for verification: %v", err)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := e.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	log, err := deps.Store.Cron.GetLatestLogForInstance(SnapshotCronInstance)
	if err != nil || log == nil || log.CompletedAt == nil || log.BackupStatus == nil || *log.BackupStatus != "fail" || log.VerifyStatus == nil || *log.VerifyStatus != "ok" {
		t.Fatalf("incorrect final log: %+v, %v", log, err)
	}
}

func TestIgnoredCatalogueInsertCannotReturnAPreviousID(t *testing.T) {
	deps := scheduledTestDeps(t)
	if _, err := MakeSnapshot(t.Context(), deps, &MakeSnapshotParams{BackupDir: deps.BackupDir}); err != nil {
		t.Fatal(err)
	}
	deps.Store.Sqlx.MustExec(`CREATE TRIGGER ignore_snapshot BEFORE INSERT ON snapshot_history BEGIN SELECT RAISE(IGNORE); END`)
	result, err := MakeSnapshot(t.Context(), deps, &MakeSnapshotParams{BackupDir: t.TempDir()})
	catalogueErr, ok := errors.AsType[*archiveCatalogueError](err)
	if !ok || result != nil {
		t.Fatalf("ignored snapshot insert: %+v, %v", result, err)
	}
	if _, err := deps.Archives.VerifyTarZstd(t.Context(), catalogueErr.path); err != nil {
		t.Fatal(err)
	}
	deps.Store.Sqlx.MustExec(`CREATE TRIGGER ignore_backup BEFORE INSERT ON backup_history BEGIN SELECT RAISE(IGNORE); END`)
	if record, err := recordBackup(deps, &BackupRDBMSParams{Name: "billing"}, "local", compression.Written{Size: 10}, time.Now()); err == nil || record != nil {
		t.Fatalf("ignored backup insert: %+v, %v", record, err)
	}
}
