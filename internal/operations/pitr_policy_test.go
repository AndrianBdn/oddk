package operations

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrianbdn/oddk/internal/rfc3339time"
	"github.com/andrianbdn/oddk/internal/store/pitr"
	"github.com/andrianbdn/oddk/internal/store/snapshot"
)

func TestPITRStatusWhenRemoteWALIsInaccessible(t *testing.T) {
	d := offsiteTestDeps(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("unexpected %s", r.Method)
		}
		w.Header().Set("Content-Length", "1024")
	})
	d.BackupDir = d.DataDir
	db := d.Store
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.PITR.Enable(pitr.Stream{Name: "app", ID: testStream, Timeline: 1}))
	must(db.PITR.Start(pitr.Base{Stream: testStream, First: 3}))
	now := time.Now().UTC().Truncate(time.Microsecond)
	first := addWALTestBase(t, d, 3, now.Add(-48*time.Hour))
	second := addWALTestBase(t, d, 4, now.Add(-time.Hour))
	must(db.Snapshot.SetRemoteLocation(first, "s3://bucket/new/first"))
	must(db.Snapshot.SetRemoteLocation(second, "s3://bucket/new/second"))
	must(db.Snapshot.ClearLocalLocation(first))
	for i := int64(3); i <= 4; i++ {
		seg := pitr.Segment{Stream: testStream, Number: i, Filename: walName(1, i), Size: 1024}
		path := walPath(d.BackupDir, testStream, seg.Filename)
		must(os.MkdirAll(filepath.Dir(path), 0o700))
		must(os.WriteFile(path, make([]byte, 1024), 0o600))
		must(db.PITR.Record(seg, now.Add(time.Duration(i-4)*24*time.Hour)))
		must(db.PITR.MarkUploaded(seg, "s3://bucket/new/"+walKey(testStream, seg.Filename), seg.Size))
	}
	must(pruneWAL(t.Context(), d))
	seg, err := db.PITR.Segment(testStream, 3)
	must(err)
	if seg.Local {
		t.Fatal("expected local eviction")
	}
	// Restore the location of the downloaded base. The WAL still exists only on S3.
	localBase := filepath.Join(d.BackupDir, "first")
	must(os.WriteFile(localBase, []byte("base archive placeholder"), 0o600))
	must(db.Snapshot.SetLocalLocation(first, localBase))
	must(OffsiteRemove(d))
	st, err := DetailedPITRStatus(d, "app")
	must(err)
	if _, err := SelectPITRBase(d, "app", now.Add(-25*time.Hour)); err == nil {
		t.Fatal("selected inaccessible WAL")
	}
	if !st.RecoverableFrom.Equal(now.Add(-time.Hour)) || st.Problem == "" || !st.UploadedThrough.IsZero() {
		t.Fatalf("overstated coverage: %+v", st)
	}
}

func TestPITRNewerInaccessibleBase(t *testing.T) {
	d := walTestDeps(t)
	db := d.Store
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	a := addWALTestBase(t, d, 3, now.Add(-time.Hour))
	b := addWALTestBase(t, d, 4, now.Add(-time.Minute))
	localBase := filepath.Join(d.BackupDir, "first")
	must(os.WriteFile(localBase, []byte("base archive placeholder"), 0o600))
	must(db.Snapshot.SetLocalLocation(a, localBase))
	must(db.Snapshot.SetRemoteLocation(b, "s3://bucket/new/second"))
	must(db.Snapshot.ClearLocalLocation(b))
	for i := int64(3); i <= 4; i++ {
		must(storeWAL(t.Context(), d, testStream, i, walName(1, i), now.Add(time.Duration(i-4)*time.Minute), make([]byte, walSize)))
	}
	selected, err := SelectPITRBase(d, "app", now)
	must(err)
	if selected != a {
		t.Fatalf("selected inaccessible S3 base %d", selected)
	}
}

func TestPITRRetiredStreamRemoteExpiry(t *testing.T) {
	d := offsiteTestDeps(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			t.Logf("DELETE %s", r.URL.Path)
			return
		}
		if r.Method != http.MethodHead {
			t.Errorf("unexpected %s", r.Method)
		}
		w.Header().Set("Content-Length", "8")
	})
	d.BackupDir = d.DataDir
	db := d.Store
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Snapshot.SetPlan(3, 24, 7, 2, "physical"))
	must(db.PITR.Enable(pitr.Stream{Name: "app", ID: testStream, Timeline: 1}))
	must(db.PITR.Start(pitr.Base{Stream: testStream, First: 3}))
	now := time.Now().UTC().Truncate(time.Microsecond)
	at := now.Add(-4 * 24 * time.Hour)
	var first int
	for _, name := range []string{"old", "new", "latest"} {
		path := filepath.Join(d.DataDir, name)
		must(os.WriteFile(path, []byte("snapshot"), 0o600))
		rec := &snapshot.Record{Filename: name, LocalPath: path, Status: "completed", Format: "physical", Size: 8, CreatedAt: rfc3339time.Now(), InstancesWithData: 1, Instances: []snapshot.RecordInstance{{Name: "app", HasData: true}}}
		if name == "old" {
			rec.CreatedAt = rfc3339time.Time{Time: at}
			rec.Instances[0].PITR = &pitr.Base{Stream: testStream, First: 3, Timeline: 1, From: at}
		}
		must(db.Snapshot.RecordSnapshot(rec))
		if name == "old" {
			first = rec.ID
		}
		must(db.Snapshot.SetRemoteLocation(rec.ID, "s3://bucket/"+name))
	}
	must(storeWAL(t.Context(), d, testStream, 3, walName(1, 3), at, make([]byte, walSize)))
	seg, err := db.PITR.Segment(testStream, 3)
	must(err)
	must(db.PITR.MarkUploaded(*seg, "s3://bucket/new/"+walKey(testStream, seg.Filename), seg.Size))
	_, err = db.PITR.Disable("app")
	must(err)
	op := NewSnapshotCronTaskOp(d, d.DataDir)
	must(op.runLocalCleanup(t.Context()))
	must(op.runRemoteCleanup(t.Context()))
	must(pruneWAL(t.Context(), d))
	rec, err := db.Snapshot.Get(first)
	must(err)
	if rec.RemotePath != "" {
		t.Fatal("expected snapshot S3 expiry")
	}
	seg, err = db.PITR.Segment(testStream, 3)
	must(err)
	t.Logf("day 4: remote base=%q, local WAL=%v, S3 WAL still retained=%v", rec.RemotePath, seg.Local, seg.Remote != "")
	if seg.Remote != "" || !seg.RemoteExpired {
		t.Fatal("S3 WAL did not expire")
	}
	_, err = db.Sqlx.Exec("UPDATE snapshot_history SET created_at=? WHERE id=?", rfc3339time.Time{Time: now.Add(-60 * 24 * time.Hour)}, first)
	must(err)
	op.runUploadRetries(t.Context())
	must(op.runLocalCleanup(t.Context()))
	must(op.runRemoteCleanup(t.Context()))
	must(pruneWAL(t.Context(), d))
	rec, err = db.Snapshot.Get(first)
	must(err)
	seg, err = db.PITR.Segment(testStream, 3)
	must(err)
	t.Logf("day 60: base still pinned=%v, local WAL=%v, remote WAL retained=%v", rec != nil, seg.Local, seg.Remote != "")
	if rec == nil || !seg.Local || seg.Remote != "" {
		t.Fatal("expired S3 WAL should stay expired without removing the last local copy")
	}
}

func TestPITRRemoteHole(t *testing.T) {
	var puts atomic.Int64
	sizes := map[string]int64{}
	d := offsiteTestDeps(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			puts.Add(1)
			return
		}
		if strings.Contains(r.URL.Path, walName(1, 3)) && puts.Load() == 0 {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(sizes[r.URL.Path]))
	})
	d.BackupDir = d.DataDir
	db := d.Store
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.PITR.Enable(pitr.Stream{Name: "app", ID: testStream, Timeline: 1}))
	must(db.PITR.Start(pitr.Base{Stream: testStream, First: 3}))
	now := time.Now().UTC().Truncate(time.Microsecond)
	first := addWALTestBase(t, d, 3, now.Add(-48*time.Hour))
	second := addWALTestBase(t, d, 5, now.Add(-time.Hour))
	must(db.Snapshot.SetRemoteLocation(first, "s3://bucket/new/first"))
	must(db.Snapshot.SetRemoteLocation(second, "s3://bucket/new/second"))
	must(db.Snapshot.ClearLocalLocation(first))
	for i := int64(3); i <= 5; i++ {
		must(storeWAL(t.Context(), d, testStream, i, walName(1, i), now.Add(time.Duration(i-5)*time.Hour), make([]byte, walSize)))
		seg, err := db.PITR.Segment(testStream, i)
		must(err)
		sizes["/bucket/new/"+walKey(testStream, seg.Filename)] = seg.Size
		must(db.PITR.MarkUploaded(*seg, "s3://bucket/new/"+walKey(testStream, seg.Filename), seg.Size))
	}
	if err := pruneWAL(t.Context(), d); err == nil {
		t.Fatal("expected missing object warning")
	}
	st, err := DetailedPITRStatus(d, "app")
	must(err)
	seg, err := db.PITR.Segment(testStream, 4)
	must(err)
	if st.Usage.PendingUploads != 1 || st.Problem == "" || !st.UploadedThrough.IsZero() || seg.Local {
		t.Fatalf("unreported gap or blocked eviction %+v, %+v", st, seg)
	}
	must(uploadWAL(t.Context(), d, testStream, true))
	must(pruneWAL(t.Context(), d))
	st, err = DetailedPITRStatus(d, "app")
	must(err)
	if puts.Load() != 1 || st.Usage.PendingUploads != 0 || !st.UploadedThrough.Equal(now) || st.Problem != "" {
		t.Fatalf("repair did not complete: %+v", st)
	}
}

func TestPITRRetiredName(t *testing.T) {
	d := walTestDeps(t)
	db := d.Store
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	first := addWALTestBase(t, d, 3, at)
	must(storeWAL(t.Context(), d, testStream, 3, walName(1, 3), at.Add(time.Minute), make([]byte, walSize)))
	_, err := db.PITR.Disable("app")
	must(err)
	if selected, err := SelectPITRBase(d, "app", at.Add(time.Minute)); err != nil || selected != first {
		t.Fatalf("missing instance restore: %d %v", selected, err)
	}
	_, err = db.Instances.Create("app", 5432, "18", "placeholder", "test", 1, 512, "default", "postgres:18")
	must(err)
	if _, err := SelectPITRBase(d, "app", at.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "--id") {
		t.Fatal("old base accepted for new instance")
	}
	must(db.PITR.Enable(pitr.Stream{Name: "app", ID: strings.Repeat("b", 32), System: "100", Timeline: 1}))
	if _, err := SelectPITRBase(d, "app", at.Add(time.Minute)); err == nil {
		t.Fatal("old stream accepted for new instance")
	}
}

func TestRepairExpiresBeforeRetry(t *testing.T) {
	var deletes atomic.Int64
	d := offsiteTestDeps(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
			return
		}
		if r.Method != http.MethodHead {
			t.Errorf("unexpected request: %s", r.Method)
		}
		w.Header().Set("Content-Length", "9")
	})
	d.BackupDir = d.DataDir
	db := d.Store
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.PITR.Enable(pitr.Stream{Name: "app", ID: testStream, Timeline: 1}))
	must(db.PITR.Start(pitr.Base{Stream: testStream, First: 3}))
	at := time.Now().UTC().Add(-time.Hour)
	first := addWALTestBase(t, d, 3, at)
	second := addWALTestBase(t, d, 4, at.Add(time.Minute))
	must(db.Snapshot.SetRemoteLocation(first, "s3://bucket/new/first"))
	must(db.Snapshot.ClearLocalLocation(first))
	must(db.Snapshot.SetRemoteLocation(second, "s3://bucket/new/second"))
	name := walName(1, 3)
	must(storeWAL(t.Context(), d, testStream, 3, name, at, make([]byte, walSize)))
	seg, err := db.PITR.Segment(testStream, 3)
	must(err)
	must(db.PITR.MarkUploaded(*seg, "s3://bucket/new/"+walKey(testStream, name), seg.Size))
	if err := pruneWAL(t.Context(), d); err == nil {
		t.Fatal("missing size warning")
	}
	must(db.Snapshot.Delete(first))
	must(pruneWAL(t.Context(), d))
	seg, err = db.PITR.Segment(testStream, 3)
	must(err)
	if deletes.Load() != 1 || seg != nil {
		t.Fatalf("expired damaged S3 object should have been deleted: deletes=%d, segment=%+v", deletes.Load(), seg)
	}
}

func TestDamagedLocalRepairDoesNotBlockNextUpload(t *testing.T) {
	for _, download := range []bool{false, true} {
		t.Run(fmt.Sprintf("base downloaded again=%t", download), func(t *testing.T) { testManualWALRepair(t, download) })
	}
}

func testManualWALRepair(t *testing.T, download bool) {
	var puts, sent atomic.Int64
	d := offsiteTestDeps(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			puts.Add(1)
			sent.Store(r.ContentLength)
			return
		}
		if r.Method != http.MethodHead {
			t.Errorf("unexpected request: %s", r.Method)
		}
		if sent.Load() == 0 {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(sent.Load()))
	})
	d.BackupDir = d.DataDir
	db := d.Store
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.PITR.Enable(pitr.Stream{Name: "app", ID: testStream, Timeline: 1}))
	must(db.PITR.Start(pitr.Base{Stream: testStream, First: 3}))
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-2 * time.Minute)
	first := addWALTestBase(t, d, 3, at)
	second := addWALTestBase(t, d, 4, at.Add(time.Minute))
	must(db.Snapshot.SetRemoteLocation(first, "s3://bucket/new/first"))
	must(db.Snapshot.ClearLocalLocation(first))
	must(db.Snapshot.SetRemoteLocation(second, "s3://bucket/new/second"))
	name := walName(1, 3)
	must(storeWAL(t.Context(), d, testStream, 3, name, at, make([]byte, walSize)))
	seg, err := db.PITR.Segment(testStream, 3)
	must(err)
	must(db.PITR.MarkUploaded(*seg, "s3://bucket/new/"+walKey(testStream, name), seg.Size))
	path := walPath(d.BackupDir, testStream, name)
	original, err := os.ReadFile(path)
	must(err)
	must(os.Remove(path))
	if err := pruneWAL(t.Context(), d); err == nil {
		t.Fatal("missing size warning")
	}
	must(storeWAL(t.Context(), d, testStream, 4, walName(1, 4), at.Add(2*time.Minute), make([]byte, walSize)))
	err = uploadWAL(t.Context(), d, testStream, false)
	if err != nil || puts.Load() != 1 {
		t.Fatalf("blocked upload of new base's WAL: %v", err)
	}
	st, err := DetailedPITRStatus(d, "app")
	must(err)
	if st.Problem == "" || !st.RecoverableFrom.Equal(at.Add(time.Minute)) {
		t.Fatalf("wrong coverage after double loss: %+v", st)
	}
	if download {
		must(db.Snapshot.SetLocalLocation(first, filepath.Join(d.BackupDir, "base-"+name)))
	}
	must(os.WriteFile(path, original, 0o600))
	must(pruneWAL(t.Context(), d))
	st, err = DetailedPITRStatus(d, "app")
	must(err)
	if st.Problem == "" || !st.UploadedThrough.IsZero() || st.Usage.PendingUploads != 1 {
		t.Fatalf("S3 repair must remain pending until verified: %+v", st)
	}
	must(uploadWAL(t.Context(), d, testStream, true))
	if puts.Load() != 2 {
		t.Fatal("manual repair was not picked up")
	}
	st, err = DetailedPITRStatus(d, "app")
	must(err)
	if st.Problem != "" || !st.UploadedThrough.Equal(st.Through) || st.Usage.PendingUploads != 0 {
		t.Fatalf("unresolved repair: %+v", st)
	}
}

func TestWALRemoteExpirySkipsDamagedLocalSegment(t *testing.T) {
	var deletes atomic.Int64
	d := offsiteTestDeps(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/bucket/new/"+walKey(testStream, walName(1, 4)) {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		deletes.Add(1)
	})
	d.BackupDir = d.DataDir
	db := d.Store
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.PITR.Enable(pitr.Stream{Name: "app", ID: testStream, Timeline: 1}))
	must(db.PITR.Start(pitr.Base{Stream: testStream, First: 3}))
	at := time.Now().UTC().Add(-time.Hour)
	addWALTestBase(t, d, 3, at)
	second := addWALTestBase(t, d, 5, at.Add(time.Minute))
	must(db.Snapshot.SetRemoteLocation(second, "s3://bucket/new/second"))
	for n := int64(3); n < 5; n++ {
		name := walName(1, n)
		must(storeWAL(t.Context(), d, testStream, n, name, at, make([]byte, walSize)))
		seg, err := db.PITR.Segment(testStream, n)
		must(err)
		must(db.PITR.MarkUploaded(*seg, "s3://bucket/new/"+walKey(testStream, name), seg.Size))
	}
	must(os.Remove(walPath(d.BackupDir, testStream, walName(1, 3))))
	if err := pruneWAL(t.Context(), d); err == nil {
		t.Fatal("missing local segment was not reported")
	}
	keep, err := db.PITR.Segment(testStream, 3)
	must(err)
	expired, err := db.PITR.Segment(testStream, 4)
	must(err)
	if deletes.Load() != 1 || keep.Remote == "" || !expired.RemoteExpired {
		t.Fatalf("wrong S3 expiry: deletes=%d first=%+v second=%+v", deletes.Load(), keep, expired)
	}
}
