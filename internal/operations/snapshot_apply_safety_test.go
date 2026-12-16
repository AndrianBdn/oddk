package operations

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrianbdn/oddk/internal/crypto"
	"github.com/andrianbdn/oddk/internal/docker"
	"github.com/andrianbdn/oddk/internal/operr"
	"github.com/andrianbdn/oddk/internal/rfc3339time"
	"github.com/andrianbdn/oddk/internal/store"
	snapshotstore "github.com/andrianbdn/oddk/internal/store/snapshot"
)

// An empty deployment exercises the real archive, preflight and installation
// paths without needing any images or a running Docker daemon.
func preflightEmptyDeployment(t *testing.T, target string) *SnapshotApplyPlan {
	t.Helper()
	st, source := newTestStore(t)
	key, err := crypto.GetOrCreateKeyFile(source)
	if err != nil {
		t.Fatal(err)
	}
	archives, err := ArchiveCompressor(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Snapshot.SetPlan(3, 24, 7, 14, "physical"); err != nil {
		t.Fatal(err)
	}
	if err := st.Cron.CreatePlan("old", 3, 7, 14); err != nil {
		t.Fatal(err)
	}
	deps := &Dependencies{Store: st, MasterKey: key, Archives: archives}
	snapshot, err := MakeSnapshot(t.Context(), deps, &MakeSnapshotParams{BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PreflightSnapshotApply(t.Context(), &SnapshotApplyParams{
		ArchivePath: snapshot.Path, MasterKeyPath: filepath.Join(source, "master.key"),
		DataDir: target, BackupDir: t.TempDir(), Docker: &docker.Client{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(plan.Cleanup)
	return plan
}

func TestApplyRechecksTargetUnderLock(t *testing.T) {
	for _, change := range []string{"instance created", "key appeared", "key replaced"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			keyPath := filepath.Join(dir, "master.key")
			if change != "key appeared" {
				if _, err := crypto.GetOrCreateKeyFile(dir); err != nil {
					t.Fatal(err)
				}
			}
			plan := preflightEmptyDeployment(t, dir)
			if change == "key replaced" {
				if err := crypto.WriteKeyFile(keyPath, bytes.Repeat([]byte{42}, crypto.KeyFileSize)); err != nil {
					t.Fatal(err)
				}
			}
			key, err := crypto.GetOrCreateKeyFile(dir)
			if err != nil {
				t.Fatal(err)
			}
			if change == "instance created" {
				st, err := store.NewStore(filepath.Join(dir, "oddk.db"), dir, key)
				if err != nil {
					t.Fatal(err)
				}
				_, err = st.Instances.Create("newdb", 5432, "18", "secret", "", 1, 1024, "default", "postgres:18")
				if err != nil {
					t.Fatal(err)
				}
				if err := st.Sqlx.Close(); err != nil {
					t.Fatal(err)
				}
			}

			_, err = ExecuteSnapshotApply(t.Context(), plan, nil)
			if !errors.Is(err, operr.ErrConflict) || !strings.Contains(err.Error(), noChangesSuffix) {
				t.Fatalf("expected refusal with no changes, got %v", err)
			}
			if after, err := crypto.ReadKeyFileAt(keyPath); err != nil || !bytes.Equal(after, key) {
				t.Fatalf("target key lost or changed: %v", err)
			}
			if change == "instance created" {
				names, err := existingInstanceNames(dir)
				if err != nil || len(names) != 1 || names[0] != "newdb" {
					t.Fatalf("target instances changed: %v (%v)", names, err)
				}
			}
		})
	}
}

func TestApplySchedulesOnReconciliationFailure(t *testing.T) {
	for _, noPause := range []bool{false, true} {
		dir := t.TempDir()
		plan := preflightEmptyDeployment(t, dir)
		plan.params.NoPauseSchedules = noPause
		st, err := store.NewStore(filepath.Join(plan.ExtractedDir, snapshotStoreFile), plan.ExtractedDir, plan.MasterKey)
		if err != nil {
			t.Fatal(err)
		}
		rec := &snapshotstore.Record{Filename: "old", LocalPath: "/source/old", Size: 1, Status: "completed", CreatedAt: rfc3339time.Now()}
		if err := st.Snapshot.RecordSnapshot(rec); err != nil {
			t.Fatal(err)
		}
		if err := st.Snapshot.SetRemoteLocation(rec.ID, "s3://bucket/old"); err != nil {
			t.Fatal(err)
		}
		// Reconciliation is the first catalogue write after installation.
		if _, err := st.Sqlx.Exec("CREATE TRIGGER fail_update BEFORE UPDATE ON snapshot_history BEGIN SELECT RAISE(ABORT, 'simulated failure'); END"); err != nil {
			t.Fatal(err)
		}
		if err := st.Sqlx.Close(); err != nil {
			t.Fatal(err)
		}

		if _, err := ExecuteSnapshotApply(t.Context(), plan, nil); err == nil || !strings.Contains(err.Error(), "simulated failure") {
			t.Fatalf("expected a failure during reconciliation, got %v", err)
		}
		installed, err := store.NewStore(filepath.Join(dir, "oddk.db"), dir, plan.MasterKey)
		if err != nil {
			t.Fatal(err)
		}
		snap, backups, err := countActiveRestoredSchedules(installed)
		if err != nil {
			t.Fatal(err)
		}
		if err := installed.Sqlx.Close(); err != nil {
			t.Fatal(err)
		}
		if snap != noPause || (backups == 1) != noPause {
			t.Fatalf("noPause=%v: active snapshot=%v, active backups=%d", noPause, snap, backups)
		}
	}
}

func TestApplyPauseFailureLeavesTargetUntouched(t *testing.T) {
	dir := t.TempDir()
	plan := preflightEmptyDeployment(t, dir)
	st, err := store.NewStore(filepath.Join(plan.ExtractedDir, snapshotStoreFile), plan.ExtractedDir, plan.MasterKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Sqlx.Exec("CREATE TRIGGER fail_pause BEFORE UPDATE ON cron_plans BEGIN SELECT RAISE(ABORT, 'pause failed'); END"); err != nil {
		t.Fatal(err)
	}
	if err := st.Sqlx.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = ExecuteSnapshotApply(t.Context(), plan, nil)
	if err == nil || !strings.Contains(err.Error(), "pause failed") || !strings.Contains(err.Error(), noChangesSuffix) {
		t.Fatalf("expected pause failure before installation, got %v", err)
	}
	for _, name := range []string{"master.key", "oddk.db"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("unexpected %s after failed pause: %v", name, err)
		}
	}
}

func TestApplyRefusesMissingStagedStore(t *testing.T) {
	dir := t.TempDir()
	plan := preflightEmptyDeployment(t, dir)
	if err := os.Remove(filepath.Join(plan.ExtractedDir, snapshotStoreFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := ExecuteSnapshotApply(t.Context(), plan, nil); err == nil || !strings.Contains(err.Error(), noChangesSuffix) {
		t.Fatalf("expected refusal before installation, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "master.key")); !os.IsNotExist(err) {
		t.Fatalf("unexpected master.key after missing staged store: %v", err)
	}
}
