package operations

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrianbdn/oddk/internal/crypto"
	"github.com/andrianbdn/oddk/internal/rfc3339time"
	"github.com/andrianbdn/oddk/internal/store/offsite"
	snapshotstore "github.com/andrianbdn/oddk/internal/store/snapshot"
)

func TestUploadSnapshot_AboveFiveGiBReachesMultipart(t *testing.T) {
	st, dir := newTestStore(t)
	key, err := crypto.GetOrCreateKeyFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := crypto.EncryptPassword("secret", key)
	if err != nil {
		t.Fatal(err)
	}
	var creates atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Query().Has("uploads") {
			creates.Add(1)
		} else {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		// Refuse initiation so this regression test needs neither 5 GiB of disk nor
		// a multi-gigabyte network transfer. The sparse file must reach multipart.
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, "<Error><Code>AccessDenied</Code></Error>")
	}))
	defer server.Close()
	endpoint := server.URL
	if err := st.Offsite.Create(&offsite.OffsiteSettings{Type: offsite.TypeS3, Bucket: "bucket", Endpoint: &endpoint, AccessKeyID: "key", SecretAccessKey: secret}); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filepath.Join(dir, "large.tar.zst"))
	if err != nil {
		t.Fatal(err)
	}
	const size = 5*1024*1024*1024 + 1
	if err := file.Truncate(size); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	rec := &snapshotstore.Record{Filename: "large.tar.zst", LocalPath: file.Name(), Size: size, Status: "completed", CreatedAt: rfc3339time.Now()}
	if err := st.Snapshot.RecordSnapshot(rec); err != nil {
		t.Fatal(err)
	}
	_, err = UploadSnapshot(context.Background(), &Dependencies{Store: st, MasterKey: key}, rec.ID)
	if err == nil || !strings.Contains(err.Error(), "AccessDenied") || creates.Load() != 1 {
		t.Fatalf("large snapshot did not reach S3 multipart: creates=%d err=%v", creates.Load(), err)
	}
	got, err := st.Snapshot.Get(rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.RemotePath != "" || got.LocalPath != file.Name() {
		t.Fatalf("failed upload changed locations: %+v", got)
	}
}

func offsiteTestDeps(t *testing.T, handler http.HandlerFunc) *Dependencies {
	t.Helper()
	st, dir := newTestStore(t)
	key, err := crypto.GetOrCreateKeyFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := crypto.EncryptPassword("secret", key)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	if err := st.Offsite.Create(&offsite.OffsiteSettings{
		Type: offsite.TypeS3, Bucket: "bucket", Endpoint: &server.URL, BucketPath: new("new/"),
		AccessKeyID: "key", SecretAccessKey: secret,
	}); err != nil {
		t.Fatal(err)
	}
	return &Dependencies{Store: st, DataDir: dir, MasterKey: key, Archives: testCompressor(t)}
}

func TestSnapshotRetention_LargeOnlyCopyProtectedUntilUploaded(t *testing.T) {
	const size = 6 * 1024 * 1024 * 1024
	deps := offsiteTestDeps(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		switch r.URL.Path {
		case "/bucket/old/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/bucket/old/denied":
			w.WriteHeader(http.StatusForbidden)
		case "/bucket/old/truncated":
			w.Header().Set("Content-Length", "100")
		case "/bucket/old/oldest":
			w.Header().Set("Content-Length", fmt.Sprint(size))
		default:
			t.Errorf("unexpected key: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	st, dir := deps.Store, deps.DataDir
	if err := st.Snapshot.SetPlan(3, 24, 1, 7, "physical"); err != nil {
		t.Fatal(err)
	}
	var oldest *snapshotstore.Record
	for i := range 3 {
		path := filepath.Join(dir, fmt.Sprintf("%d.tar.zst", i))
		if err := os.WriteFile(path, []byte("archive"), 0o600); err != nil {
			t.Fatal(err)
		}
		rec := &snapshotstore.Record{Filename: filepath.Base(path), LocalPath: path, Size: size, Status: "completed", CreatedAt: rfc3339time.Time{Time: time.Now().AddDate(0, 0, -10-i)}}
		if err := st.Snapshot.RecordSnapshot(rec); err != nil {
			t.Fatal(err)
		}
		oldest = rec
	}
	op := NewSnapshotCronTaskOp(deps, dir)
	if err := op.runLocalCleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldest.LocalPath); err != nil {
		t.Fatalf("retention deleted the large archive's only copy: %v", err)
	}
	for _, location := range []string{"s3://bucket/old/missing", "s3://bucket/old/denied", "s3://bucket/old/truncated", "s3://other/old/oldest", "malformed"} {
		if err := st.Snapshot.SetRemoteLocation(oldest.ID, location); err != nil {
			t.Fatal(err)
		}
		if err := op.runLocalCleanup(t.Context()); err == nil {
			t.Fatalf("local cleanup did not report unconfirmed copy %q", location)
		}
		if _, err := os.Stat(oldest.LocalPath); err != nil {
			t.Fatalf("local archive lost with unconfirmed copy %q: %v", location, err)
		}
	}
	if err := st.Snapshot.SetRemoteLocation(oldest.ID, "s3://bucket/old/oldest"); err != nil {
		t.Fatal(err)
	}
	if err := op.runLocalCleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldest.LocalPath); !os.IsNotExist(err) {
		t.Fatalf("uploaded archive should be pruned, got %v", err)
	}
	got, err := st.Snapshot.Get(oldest.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.LocalPath != "" || got.RemotePath == "" {
		t.Fatalf("retention lost remote location: %+v", got)
	}
}

// The catalogue records a bucket-root key. Changing the upload prefix must
// never redirect a verification, restore or delete to a different object.
func TestSnapshotCatalogueAfterPrefixChange(t *testing.T) {
	path, digest := snapshotFixture(t, testCompressor(t), "db")
	archive, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var deleted atomic.Bool
	deps := offsiteTestDeps(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bucket/old/snapshot.tar.zst.age" {
			t.Errorf("wrong S3 key: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("Content-Length", fmt.Sprint(len(archive)))
		case http.MethodGet:
			_, _ = w.Write(archive)
		case http.MethodDelete:
			deleted.Store(true)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request: %s", r.Method)
		}
	})
	rec := &snapshotstore.Record{
		Filename: filepath.Base(path), LocalPath: path, Size: int64(len(archive)),
		Status: "completed", CreatedAt: rfc3339time.Now(), SHA256Str: digest,
	}
	if err := deps.Store.Snapshot.RecordSnapshot(rec); err != nil {
		t.Fatal(err)
	}
	if err := deps.Store.Snapshot.SetRemoteLocation(rec.ID, "s3://bucket/old/snapshot.tar.zst.age"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveSnapshotLocal(t.Context(), deps, rec.ID); err != nil {
		t.Fatal(err)
	}
	verified, err := VerifySnapshot(t.Context(), deps, rec.ID, true)
	if err != nil || !verified.OK || verified.Remote == nil || verified.Remote.Status != CopyVerified {
		t.Fatalf("verify after prefix change: %+v, %v", verified, err)
	}
	if _, err := DownloadSnapshot(t.Context(), deps, rec.ID, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := RemoveSnapshotRemote(t.Context(), deps, rec.ID); err != nil {
		t.Fatal(err)
	}
	if !deleted.Load() {
		t.Fatal("did not delete the original key")
	}
}
