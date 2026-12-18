package operations

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrianbdn/oddk/internal/compression"
	"github.com/andrianbdn/oddk/internal/operr"
	"github.com/andrianbdn/oddk/internal/rfc3339time"
	"github.com/andrianbdn/oddk/internal/store/pitr"
	"github.com/andrianbdn/oddk/internal/store/snapshot"
)

const testStream = "0123456789abcdef0123456789abcdef"

func TestWALNumber(t *testing.T) {
	for n, want := range map[int64]string{255: "0000000A00000000000000FF", 256: "0000000A0000000100000000", 1<<40 - 1: "0000000AFFFFFFFF000000FF"} {
		if got := walName(10, n); got != want {
			t.Fatalf("%d = %q, want %q", n, got, want)
		}
		if got, err := walNumber(want, 10); err != nil || got != n {
			t.Fatalf("%s = %d, %v", want, got, err)
		}
	}
	for _, bad := range []string{"../wal", "0000000A0000000000000100", walName(11, 7), walName(10, 7) + ".partial"} {
		if _, err := walNumber(bad, 10); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestRecoveryTarget(t *testing.T) {
	for _, bad := range []string{"", "yesterday", "2026-01-01T00:00:00", "2026-01-01T00:00:00.1234567Z", time.Now().Add(time.Hour).Format(time.RFC3339)} {
		if _, err := ParseRecoveryTarget(bad); !errors.Is(err, operr.ErrInvalid) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	at, err := ParseRecoveryTarget("2025-07-12T09:35:00.123456+02:00")
	if err != nil || at.Format(time.RFC3339Nano) != "2025-07-12T07:35:00.123456Z" {
		t.Fatalf("target %s, %v", at, err)
	}
	entry := SnapshotInstanceEntry{
		Name: "app", HasData: true, Version: "18", Format: SnapshotFormatPhysical, CaptureMode: captureModeBasebackup,
		PITR: &pitr.Base{Stream: testStream, First: 3, Timeline: 1, From: at},
	}
	if err := validateRecoveryTarget(entry, at); err != nil {
		t.Fatal(err)
	}
	if err := validateRecoveryTarget(entry, at.Add(-time.Microsecond)); err == nil {
		t.Fatal("accepted target before base")
	}
	for _, mutate := range []func(*SnapshotInstanceEntry){
		func(e *SnapshotInstanceEntry) { e.Format = SnapshotFormatLogical },
		func(e *SnapshotInstanceEntry) { e.CaptureMode = captureModeCold },
		func(e *SnapshotInstanceEntry) { e.HasData = false },
		func(e *SnapshotInstanceEntry) { e.PITR = nil },
		func(e *SnapshotInstanceEntry) { e.PITR.Stream = "../malformed" },
	} {
		e := entry
		mutate(&e)
		if err := validateRecoveryTarget(e, at); !errors.Is(err, operr.ErrInvalid) {
			t.Errorf("accepted %+v: %v", e, err)
		}
	}
}

func walTestDeps(t *testing.T) *Dependencies {
	t.Helper()
	db, root := newTestStore(t)
	c, err := ArchiveCompressor(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.PITR.Enable(pitr.Stream{Name: "app", ID: testStream, System: "99", Timeline: 1}); err != nil {
		t.Fatal(err)
	}
	if err := db.PITR.Start(pitr.Base{Stream: testStream, First: 3}); err != nil {
		t.Fatal(err)
	}
	return &Dependencies{Store: db, BackupDir: root, Archives: c}
}

func TestWALArchiveBindsStreamSegmentAndHeartbeat(t *testing.T) {
	d := walTestDeps(t)
	name := walName(1, 3)
	at := time.Now().UTC().Truncate(time.Microsecond)
	data := make([]byte, walSize)
	copy(data, "sensitive data")
	if err := storeWAL(t.Context(), d, testStream, 3, name, at, data); err != nil {
		t.Fatal(err)
	}
	seg, err := d.Store.PITR.Segment(testStream, 3)
	if err != nil || seg == nil || seg.Digest == "" {
		t.Fatalf("segment: %+v %v", seg, err)
	}
	path := walPath(d.BackupDir, testStream, name)
	if ok, err := compression.IsEncrypted(path); err != nil || !ok {
		t.Fatalf("unencrypted WAL: %v", err)
	}
	got, through, err := extractWAL(t.Context(), d.Archives, path, seg.Digest, t.TempDir(), testStream, name)
	if err != nil || !through.Equal(at) || !bytes.Equal(data, got) {
		t.Fatalf("WAL roundtrip: through=%s err=%v", through, err)
	}
	if _, _, err := extractWAL(t.Context(), d.Archives, path, "", t.TempDir(), strings.Repeat("a", 32), name); err == nil {
		t.Fatal("accepted different stream")
	}
	if _, _, err := extractWAL(t.Context(), d.Archives, path, "", t.TempDir(), testStream, walName(1, 4)); err == nil {
		t.Fatal("accepted different segment")
	}
	if _, _, err := extractWAL(t.Context(), d.Archives, path, "bad", t.TempDir(), testStream, name); !errors.Is(err, compression.ErrDigestMismatch) {
		t.Fatalf("digest mismatch: %v", err)
	}
	if err := verifyRetainedWAL(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyRetainedWAL(t.Context(), d); !errors.Is(err, compression.ErrDigestMismatch) {
		t.Fatalf("scheduled WAL scrub: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := verifyRetainedWAL(t.Context(), d); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("did not report missing WAL: %v", err)
	}
}

func TestWALCursorAndRetention(t *testing.T) {
	d := walTestDeps(t)
	db := d.Store
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Microsecond)
	if st, err := db.PITR.Status("app"); err != nil || st.Problem == "" {
		t.Fatalf("missing base: %+v %v", st, err)
	}
	addBase := func(n int64) int {
		rec := &snapshot.Record{Filename: walName(1, n), Status: "completed", Format: "physical", CreatedAt: rfc3339time.Now(), LocalPath: "/base", Instances: []snapshot.RecordInstance{
			{Name: "app", HasData: true, PITR: &pitr.Base{Stream: testStream, First: n, Timeline: 1, From: at}},
		}}
		if err := db.Snapshot.RecordSnapshot(rec); err != nil {
			t.Fatal(err)
		}
		if err := db.PITR.Start(*rec.Instances[0].PITR); err != nil {
			t.Fatal(err)
		}
		return rec.ID
	}
	first := addBase(3)
	second := addBase(5)
	if err := db.PITR.Record(pitr.Segment{Stream: testStream, Number: 5}, at); err == nil {
		t.Fatal("cursor jumped over a gap")
	}
	for n := int64(3); n <= 6; n++ {
		seg := pitr.Segment{Stream: testStream, Number: n, Filename: walName(1, n)}
		if err := db.PITR.Record(seg, at); err != nil {
			t.Fatal(err)
		}
	}
	if st, err := db.PITR.Status("app"); err != nil || st.Problem != "" || st.Next != 7 || st.BaseID != second || !st.Through.Equal(at) {
		t.Fatalf("active: %+v %v", st, err)
	}
	if err := db.PITR.Report(testStream, true, "S3 unavailable"); err != nil {
		t.Fatal(err)
	}
	if err := db.PITR.Report(testStream, false, ""); err != nil {
		t.Fatal(err)
	}
	if st, err := db.PITR.Status("app"); err != nil || st.Problem != "S3 unavailable" {
		t.Fatalf("lost S3 failure: %+v %v", st, err)
	}
	if _, err := db.PITR.Disable("app"); err != nil {
		t.Fatal(err)
	}
	if err := db.PITR.Record(pitr.Segment{Stream: testStream, Number: 7}, at); err == nil {
		t.Fatal("appended to retired stream")
	}
	if err := db.Snapshot.SetRemoteLocation(first, "s3://test/base"); err != nil {
		t.Fatal(err)
	}
	if err := db.Snapshot.ClearLocalLocation(first); err != nil {
		t.Fatal(err)
	}
	assertCount := func(want int) {
		t.Helper()
		if err := pruneWAL(ctx, d); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := db.Sqlx.Get(&n, "SELECT count(*) FROM pitr_segments"); err != nil || n != want {
			t.Fatalf("retained %d, want %d: %v", n, want, err)
		}
	}
	assertCount(4)
	if err := db.Snapshot.Delete(first); err != nil {
		t.Fatal(err)
	}
	assertCount(2)
	if err := db.Snapshot.Delete(second); err != nil {
		t.Fatal(err)
	}
	assertCount(0)
}

func TestStagedApplyCannotInheritWALOwnership(t *testing.T) {
	d := walTestDeps(t)
	if err := d.Store.PITR.Record(pitr.Segment{Stream: testStream, Number: 3}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Store.Sqlx.Exec("INSERT INTO pitr_destinations VALUES(?, 'bucket', 'old/', '')", testStream); err != nil {
		t.Fatal(err)
	}
	for _, noPause := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "oddk.db")
		if err := d.Store.VacuumInto(path); err != nil {
			t.Fatal(err)
		}
		if err := prepareStagedSchedules(path, make([]byte, 32), &SnapshotApplyResult{}, noPause); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Store.Sqlx.Exec("ATTACH DATABASE ? AS staged", path); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := d.Store.Sqlx.Get(&n, "SELECT (SELECT count(*) FROM staged.pitr_streams)+(SELECT count(*) FROM staged.pitr_segments)+(SELECT count(*) FROM staged.pitr_destinations)+(SELECT count(*) FROM staged.pitr_activity)"); err != nil || n != 0 {
			t.Fatalf("inherited %d WAL records: %v", n, err)
		}
		if _, err := d.Store.Sqlx.Exec("DETACH DATABASE staged"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPITRBaseOverlapsPaddedFinalSegment(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "pg_wal.tar")
	if err != nil {
		t.Fatal(err)
	}
	w := tar.NewWriter(f)
	// A streamed backup can contain a partially filled, zero-padded
	// segment after its end record. The tar header still claims 16 MiB.
	for _, n := range []int64{255, 256} {
		if err := w.WriteHeader(&tar.Header{Name: walName(1, n), Size: walSize}); err != nil {
			t.Fatal(err)
		}
		data := make([]byte, walSize)
		copy(data, "WAL prefix")
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := lastBackupWAL(f.Name(), 1); err != nil || n != 256 {
		t.Fatalf("first required segment %d, want 256: %v", n, err)
	}
	if _, err := lastBackupWAL(f.Name(), 2); err == nil {
		t.Fatal("accepted WAL from another timeline")
	}
}

func TestNoPITRBaseAcrossFailedCapture(t *testing.T) {
	d := walTestDeps(t)
	if err := d.Store.PITR.Report(testStream, false, "recycled segment"); err != nil {
		t.Fatal(err)
	}
	base, err := registerWALBase(t.Context(), d, "app", t.TempDir())
	if base != nil || err == nil || !strings.Contains(err.Error(), "recycled segment") {
		t.Fatalf("claimed coverage on a broken stream: %+v %v", base, err)
	}
	if err := d.Store.PITR.Start(pitr.Base{Stream: testStream, First: 9}); err == nil {
		t.Fatal("concurrent failure went unnoticed")
	}
	if err := d.Store.PITR.Report(testStream, false, ""); err != nil {
		t.Fatal(err)
	}
	if err := d.Store.PITR.Report(testStream, true, "upload delayed"); err != nil {
		t.Fatal(err)
	}
	if err := d.Store.PITR.Start(pitr.Base{Stream: testStream, First: 9}); err != nil {
		t.Fatalf("offsite delay blocked local coverage: %v", err)
	}
	if st, err := d.Store.PITR.Get("app"); err != nil || st.Next != 3 {
		t.Fatalf("lost original cursor: %+v %v", st, err)
	}
}

func TestRetiredWALRetriesAtOriginalDestination(t *testing.T) {
	var size atomic.Int64
	var puts atomic.Int32
	d := offsiteTestDeps(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/bucket/new/wal/"+testStream+"/") {
			t.Errorf("unexpected key %s", r.URL.Path)
		}
		switch r.Method {
		case http.MethodPut:
			puts.Add(1)
			size.Store(r.ContentLength)
		case http.MethodHead:
			w.Header().Set("Content-Length", fmt.Sprint(size.Load()))
		default:
			t.Errorf("unexpected request %s", r.Method)
		}
	})
	d.BackupDir = d.DataDir
	db := d.Store
	if err := db.PITR.Enable(pitr.Stream{Name: "app", ID: testStream, Timeline: 1}); err != nil {
		t.Fatal(err)
	}
	if err := db.PITR.Start(pitr.Base{Stream: testStream, First: 3}); err != nil {
		t.Fatal(err)
	}
	for n := int64(3); n <= 4; n++ {
		if err := storeWAL(t.Context(), d, testStream, n, walName(1, n), time.Now(), make([]byte, walSize)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.PITR.Disable("app"); err != nil {
		t.Fatal(err)
	}
	// The name is already reused by another generation.
	if err := db.PITR.Enable(pitr.Stream{Name: "app", ID: strings.Repeat("b", 32), Timeline: 1}); err != nil {
		t.Fatal(err)
	}
	ids, err := db.PITR.UploadStreams()
	if err != nil || len(ids) != 1 || ids[0] != testStream {
		t.Fatalf("lost retired uploads: %v %v", ids, err)
	}
	if _, err := db.Sqlx.Exec("UPDATE offsite_settings SET bucket_path='other/'"); err != nil {
		t.Fatal(err)
	}
	if err := archiveWAL(t.Context(), d, ids[0], false, true); err == nil || puts.Load() != 0 {
		t.Fatalf("redirected WAL to new prefix: %v", err)
	}
	var summary ChecklistSnapshots
	if _, err := NewChecklistOp(d).collectSnapshots(&summary); err != nil || len(summary.RetiredWALUploads) != 1 || summary.RetiredWALUploads[0].Pending != 2 {
		t.Fatalf("missing checklist warning: %+v %v", summary, err)
	}
	if _, err := db.Sqlx.Exec("UPDATE offsite_settings SET bucket_path='new'"); err != nil {
		t.Fatal(err)
	}
	if err := archiveWAL(t.Context(), d, ids[0], false, true); err != nil {
		t.Fatal(err)
	}
	if pending, err := db.PITR.RetiredUploads(); err != nil || len(pending) != 0 || puts.Load() != 2 {
		t.Fatalf("retired stream still pending: %v %v, PUTs %d", pending, err, puts.Load())
	}
	for n := int64(3); n <= 4; n++ {
		seg, err := db.PITR.Segment(testStream, n)
		if err != nil || seg == nil || seg.Remote != "s3://bucket/new/"+walKey(testStream, walName(1, n)) {
			t.Fatalf("unrecorded upload: %+v %v", seg, err)
		}
	}
}

func TestWALPruneIsolatesDestinations(t *testing.T) {
	for _, scenario := range []string{"removed", "changed bucket", "changed endpoint", "delete failed"} {
		t.Run(scenario, func(t *testing.T) {
			d := offsiteTestDeps(t, func(w http.ResponseWriter, r *http.Request) {
				if scenario != "delete failed" || r.Method != http.MethodDelete {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				w.WriteHeader(http.StatusForbidden)
			})
			d.BackupDir = d.DataDir
			other := strings.Repeat("f", 32)
			name := walName(1, 3)
			for _, stream := range []string{testStream, other} {
				path := walPath(d.BackupDir, stream, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("expired WAL"), 0o600); err != nil {
					t.Fatal(err)
				}
				var uri string
				if stream == testStream {
					uri = "s3://bucket/old/" + walKey(stream, name)
				}
				if _, err := d.Store.Sqlx.Exec("INSERT INTO pitr_segments(stream,number,filename,digest,remote) VALUES(?,3,?,'',?)", stream, name, uri); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			switch scenario {
			case "removed":
				err = d.Store.Offsite.Remove()
			case "changed bucket":
				_, err = d.Store.Sqlx.Exec("UPDATE offsite_settings SET bucket='elsewhere'")
			case "changed endpoint":
				_, err = d.Store.Sqlx.Exec("INSERT INTO pitr_destinations VALUES(?, 'bucket', 'old/', 'https://former.invalid')", testStream)
			}
			if err != nil {
				t.Fatal(err)
			}
			retry := scenario == "delete failed"
			if err := pruneWAL(t.Context(), d); (err != nil) != retry {
				t.Fatalf("unexpected prune result: %v", err)
			}
			for _, id := range []string{testStream, other} {
				keep := retry && id == testStream
				if seg, err := d.Store.PITR.Segment(id, 3); err != nil || (seg != nil) != keep {
					t.Fatalf("stream %s want retained=%v, got %+v %v", id, keep, seg, err)
				}
				if _, err := os.Stat(walPath(d.BackupDir, id, name)); (keep && err != nil) || (!keep && !errors.Is(err, os.ErrNotExist)) {
					t.Fatalf("stream %s want file retained=%v, got %v", id, keep, err)
				}
			}
		})
	}
}

func addWALTestBase(t *testing.T, d *Dependencies, n int64, from time.Time) int {
	t.Helper()
	path := filepath.Join(d.BackupDir, "base-"+walName(1, n))
	if err := os.WriteFile(path, []byte("base"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := &snapshot.Record{Filename: walName(1, n), Status: "completed", Format: "physical", CreatedAt: rfc3339time.Now(), LocalPath: path, Instances: []snapshot.RecordInstance{
		{Name: "app", HasData: true, PITR: &pitr.Base{Stream: testStream, First: n, Timeline: 1, From: from}},
	}}
	if err := d.Store.Snapshot.RecordSnapshot(rec); err != nil {
		t.Fatal(err)
	}
	return rec.ID
}

func TestPITRSelectContinuousBase(t *testing.T) {
	d := walTestDeps(t)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	// Insert bases out of chronological order.
	second := addWALTestBase(t, d, 5, at.Add(time.Minute))
	first := addWALTestBase(t, d, 3, at)
	for n := int64(3); n <= 6; n++ {
		var through time.Time
		if n == 4 {
			through = at.Add(30 * time.Second)
		}
		if n == 6 {
			through = at.Add(2 * time.Minute)
		}
		if err := d.Store.PITR.Record(pitr.Segment{Stream: testStream, Filename: walName(1, n), Number: n, Size: 100}, through); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name string, target time.Time, want int) {
		t.Helper()
		got, err := SelectPITRBase(d, name, target)
		if got != want || (want == 0 && !errors.Is(err, operr.ErrInvalid)) || (want != 0 && err != nil) {
			t.Fatalf("select %s at %v got %d, %v want %d", name, target, got, err, want)
		}
	}
	check("other", at, 0)
	check("app", at.Add(-time.Microsecond), 0)
	check("app", at, first)
	check("app", at.Add(time.Minute-time.Microsecond), first)
	check("app", at.Add(time.Minute), second)
	check("app", at.Add(2*time.Minute), second)
	check("app", at.Add(2*time.Minute+time.Microsecond), 0)
	st, err := DetailedPITRStatus(d, "app")
	if err != nil || st.ArchiveIntervalSeconds != 300 || !st.RecoverableFrom.Equal(at) || st.Usage.RawBytes24h != 4*walSize || st.Usage.ArchiveBytes24h != 400 || st.Usage.PendingUploads != 0 {
		t.Fatalf("status %+v %v", st, err)
	}
	if _, err := d.Store.Sqlx.Exec("DELETE FROM pitr_segments WHERE number=4"); err != nil {
		t.Fatal(err)
	}
	check("app", at, 0)
	check("app", at.Add(time.Minute), second)
	st, err = DetailedPITRStatus(d, "app")
	if err != nil || !st.RecoverableFrom.Equal(at.Add(time.Minute)) || st.Usage.LocalBytes != 300 || st.Usage.ArchiveBytes24h != 400 {
		t.Fatalf("status after gap %+v %v", st, err)
	}
	if _, err := d.Store.Sqlx.Exec("UPDATE pitr_activity SET minute=minute-1440"); err != nil {
		t.Fatal(err)
	}
	if u, err := d.Store.PITR.Usage(testStream); err != nil || u.RawBytes24h != 0 || u.LocalBytes != 300 {
		t.Fatalf("expired activity %+v %v", u, err)
	}
}

func TestWALIndependentRetention(t *testing.T) {
	for _, localFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("expire local first=%t", localFirst), func(t *testing.T) {
			var size, heads, deletes atomic.Int64
			d := offsiteTestDeps(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/bucket/new/"+walKey(testStream, walName(1, 3)) {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				switch r.Method {
				case http.MethodHead:
					heads.Add(1)
					if size.Load() == 0 {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					w.Header().Set("Content-Length", fmt.Sprint(size.Load()))
				case http.MethodPut:
					size.Store(r.ContentLength)
				case http.MethodDelete:
					deletes.Add(1)
				default:
					t.Errorf("unexpected method %s", r.Method)
				}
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
			must(db.Snapshot.SetRemoteLocation(first, "s3://bucket/first"))
			must(db.Snapshot.SetRemoteLocation(second, "s3://bucket/second"))
			name := walName(1, 3)
			path := walPath(d.BackupDir, testStream, name)
			must(storeWAL(t.Context(), d, testStream, 3, name, at, make([]byte, walSize)))
			seg, err := db.PITR.Segment(testStream, 3)
			must(err)
			if localFirst {
				must(db.Snapshot.ClearLocalLocation(first))
				must(pruneWAL(t.Context(), d)) // pending, no HEAD or eviction
				if u, err := db.PITR.Usage(testStream); err != nil || u.PendingUploads != 1 || u.LocalBytes != seg.Size {
					t.Fatalf("pending %+v %v", u, err)
				}
			} else {
				must(db.Snapshot.ClearRemoteLocation(first))
			}
			must(db.PITR.MarkUploaded(*seg, "s3://bucket/new/"+walKey(testStream, name), seg.Size))
			if localFirst {
				for _, bad := range []int64{0, seg.Size + 1} {
					size.Store(bad)
					if err := pruneWAL(t.Context(), d); err == nil {
						t.Fatal("unsafe local eviction")
					}
					must(checkWALDigest(path, seg.Digest))
					must(uploadWAL(t.Context(), d, testStream, true))
				}
				size.Store(seg.Size)
			}
			must(pruneWAL(t.Context(), d))
			must(pruneWAL(t.Context(), d))
			must(verifyRetainedWAL(t.Context(), d))
			u, err := db.PITR.Usage(testStream)
			must(err)
			wantUploads := int64(1)
			if localFirst {
				wantUploads = 3
			}
			if u.UploadedBytes24h != wantUploads*seg.Size || u.Uploads24h != wantUploads || u.PendingUploads != 0 {
				t.Fatalf("activity %+v", u)
			}
			if localFirst {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) || heads.Load() != 5 || deletes.Load() != 0 || u.LocalBytes != 0 || u.S3Bytes != seg.Size {
					t.Fatalf("local retention %+v %v HEADs %d", u, err, heads.Load())
				}
			} else {
				must(checkWALDigest(path, seg.Digest))
				if heads.Load() != 0 || deletes.Load() != 1 || u.LocalBytes != seg.Size || u.S3Bytes != 0 {
					t.Fatalf("S3 retention %+v", u)
				}
				if ids, err := db.PITR.UploadStreams(); err != nil || len(ids) != 0 {
					t.Fatalf("expired object queued again %v %v", ids, err)
				}
				must(db.Snapshot.SetRemoteLocation(first, "s3://bucket/first"))
				if ids, err := db.PITR.UploadStreams(); err != nil || len(ids) != 1 {
					t.Fatalf("re-uploaded base lost WAL %v %v", ids, err)
				}
			}
			must(db.Snapshot.Delete(first))
			must(pruneWAL(t.Context(), d))
			if row, err := db.PITR.Segment(testStream, 3); err != nil || row != nil || deletes.Load() != 1 {
				t.Fatalf("fully expired %+v %v", row, err)
			}
		})
	}
}

func TestWALHeartbeatInterval(t *testing.T) {
	now := time.Now()
	st, err := walTestDeps(t).Store.PITR.Get("app")
	if err != nil {
		t.Fatal(err)
	}
	if !walHeartbeatDue(st, now) {
		t.Fatal("first heartbeat must start coverage promptly")
	}
	st.Through.Time = now
	if walHeartbeatDue(st, now.Add(5*time.Minute-time.Second)) || !walHeartbeatDue(st, now.Add(5*time.Minute)) {
		t.Fatal("default must switch at five minutes")
	}
	st.ArchiveIntervalSeconds = 90
	if walHeartbeatDue(st, now.Add(time.Minute)) || !walHeartbeatDue(st, now.Add(90*time.Second)) {
		t.Fatal("custom interval ignored")
	}
	st.Failure = "missing WAL"
	if walHeartbeatDue(st, now.Add(time.Hour)) {
		t.Fatal("switched repeatedly on capture failure")
	}
}
