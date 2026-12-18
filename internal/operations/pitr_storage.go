package operations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/andrianbdn/oddk/internal/compression"
	s3service "github.com/andrianbdn/oddk/internal/services/s3"
	"github.com/andrianbdn/oddk/internal/store/offsite"
	"github.com/andrianbdn/oddk/internal/store/pitr"
)

func walKey(stream, name string) string {
	return "wal/" + stream + "/" + name + compression.EncryptedSuffix
}

func walEndpoint(settings *offsite.OffsiteSettings) string {
	if settings.Endpoint != nil {
		return *settings.Endpoint
	}
	return ""
}

func uploadWAL(ctx context.Context, deps *Dependencies, id string, force bool) error {
	var pending bool
	if err := deps.Store.Sqlx.Get(&pending, "SELECT EXISTS(SELECT 1 FROM pitr_segments WHERE stream=? AND remote='' AND remote_expired=0 AND local=1)", id); err != nil || !pending {
		return err
	}
	settings, err := GetActiveOffsiteSettingsDecrypted(deps)
	if err != nil || settings == nil {
		return err
	}
	client, err := s3service.NewClient(ctx, settings)
	if err != nil {
		return err
	}
	root := "s3://" + settings.Bucket + "/" + client.GetBucketPath()
	// Every upload is ordered and pinned to the original destination.
	// Looking up the first remote copy avoids scanning the entire history.
	var changed bool
	if err := deps.Store.Sqlx.Get(&changed, `SELECT EXISTS(
        SELECT 1 FROM (
            SELECT remote FROM pitr_segments WHERE stream=? AND remote<>'' ORDER BY number LIMIT 1
        ) WHERE instr(remote,?)<>1
    )`, id, root+"wal/"+id+"/"); err != nil {
		return err
	}
	if changed {
		return fmt.Errorf("offsite destination changed; WAL uploads require the original bucket and prefix")
	}
	// Streams created without offsite storage can acquire a destination
	// later. Bind it before the first PUT, even if the request fails.
	endpoint := walEndpoint(settings)
	if _, err := deps.Store.Sqlx.Exec(`INSERT OR IGNORE INTO pitr_destinations(stream,bucket,prefix,endpoint)
        VALUES(?,?,?,?)`, id, settings.Bucket, client.GetBucketPath(), endpoint); err != nil {
		return err
	}
	var bucket, prefix, originalEndpoint string
	if err := deps.Store.Sqlx.QueryRow("SELECT bucket,prefix,endpoint FROM pitr_destinations WHERE stream=?", id).Scan(&bucket, &prefix, &originalEndpoint); err != nil {
		return err
	}
	if bucket != settings.Bucket || originalEndpoint != endpoint || strings.TrimSuffix(prefix, "/") != strings.TrimSuffix(client.GetBucketPath(), "/") {
		return fmt.Errorf("offsite destination changed; WAL uploads require the original bucket, prefix and endpoint")
	}
	for {
		var batch []pitr.Segment
		if err := deps.Store.Sqlx.Select(&batch, "SELECT * FROM pitr_segments WHERE stream=? AND remote='' AND remote_expired=0 AND local=1 ORDER BY number LIMIT 32", id); err != nil {
			return err
		}
		for _, seg := range batch {
			if !streamPattern.MatchString(id) || !walNamePattern.MatchString(seg.Filename) {
				return fmt.Errorf("invalid WAL catalogue entry")
			}
			key := walKey(id, seg.Filename)
			if seg.RepairURI != "" && seg.RepairURI != root+key {
				return fmt.Errorf("WAL repair requires the original S3 destination for %s", seg.Filename)
			}
			if err := uploadSegment(ctx, deps, client, seg, key, root+key); err != nil {
				return err
			}
		}
		if len(batch) < 32 {
			return nil
		}
		if !force {
			return fmt.Errorf("WAL upload backlog; retrying")
		}
	}
}

func uploadSegment(ctx context.Context, deps *Dependencies, client *s3service.Client, seg pitr.Segment, key, uri string) error {
	filename := walPath(deps.BackupDir, seg.Stream, seg.Filename)
	verified, err := deps.Archives.VerifyTarZstdDigest(ctx, filename)
	if err != nil {
		return err
	}
	if verified.SHA256 != seg.Digest {
		return fmt.Errorf("WAL digest mismatch: %s", seg.Filename)
	}
	f, err := os.Open(filename) // #nosec G304 -- local segment catalogue
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if err := client.UploadFile(ctx, key, f); err != nil {
		return err
	}
	remote, err := client.StatFile(ctx, key)
	if err != nil {
		return err
	}
	if remote == nil || remote.Size != info.Size() {
		return fmt.Errorf("WAL upload size mismatch: %s", key)
	}
	return deps.Store.PITR.MarkUploaded(seg, uri, info.Size())
}

const noWALBase = 1 << 40

type walFloors struct{ local, remote int64 }

// pruneWAL runs after both tiers of scheduled snapshot retention, under
// the executor. Each tier needs WAL from its own oldest retained base.
// Never infer ownership from a directory listing or from imported history.
func pruneWAL(ctx context.Context, deps *Dependencies) error {
	deps.walUploadMu.Lock()
	defer deps.walUploadMu.Unlock()
	var streams []string
	if err := deps.Store.Sqlx.Select(&streams, "SELECT DISTINCT stream FROM pitr_segments"); err != nil || len(streams) == 0 {
		return err
	}
	records, err := deps.Store.Snapshot.List()
	if err != nil {
		return err
	}
	// Use the same eligibility cutoff as runUploadRetries. Once the last
	// remote base of a retired stream ages out, a protected local-only
	// snapshot must not keep the remote WAL indefinitely.
	plan, err := deps.Store.Snapshot.GetPlan()
	if err != nil {
		return err
	}
	var retryCutoff time.Time
	if plan != nil {
		retryCutoff = time.Now().AddDate(0, 0, -plan.CleanupRemoteDays)
	}
	retryable := map[string]bool{}
	oldest := map[string]walFloors{}
	for _, rec := range records {
		if rec.InstancesJSON.Valid && rec.Instances == nil {
			return fmt.Errorf("cannot determine WAL retention for snapshot %d", rec.ID)
		}
		for _, i := range rec.Instances {
			if b := i.PITR; b != nil {
				if !validWALBase(b) {
					return fmt.Errorf("invalid WAL base in snapshot %d", rec.ID)
				}
				f, ok := oldest[b.Stream]
				if !ok {
					f = walFloors{noWALBase, noWALBase}
				}
				if rec.LocalPath != "" {
					f.local = min(f.local, b.First)
					if !rec.CreatedAt.Before(retryCutoff) {
						retryable[b.Stream] = true
					}
				}
				if rec.RemotePath != "" {
					f.remote = min(f.remote, b.First)
				}
				if rec.LocalPath == "" && rec.RemotePath == "" {
					return fmt.Errorf("missing location for snapshot %d", rec.ID)
				}
				oldest[b.Stream] = f
			}
		}
	}
	var failures []error
	for _, id := range streams {
		if err := ctx.Err(); err != nil {
			return errors.Join(err, errors.Join(failures...))
		}
		floor, ok := oldest[id]
		if !ok || floor.remote == noWALBase {
			var active bool
			if err := deps.Store.Sqlx.Get(&active, "SELECT EXISTS(SELECT 1 FROM pitr_streams WHERE stream=?)", id); err != nil {
				return err
			}
			if !ok {
				// Protect a potentially uncatalogued active base.
				if active {
					continue
				}
				floor = walFloors{noWALBase, noWALBase}
			} else if active || retryable[id] {
				floor.remote = floor.local
			}
		}
		if err := pruneStream(ctx, deps, id, floor); err != nil {
			failures = append(failures, fmt.Errorf("prune WAL stream %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

func pruneStream(ctx context.Context, deps *Dependencies, id string, floor walFloors) error {
	if !streamPattern.MatchString(id) {
		return fmt.Errorf("invalid WAL stream")
	}
	var remote *s3service.Client
	var checkedDestination bool
	var bucket string
	var cursor int64
	var firstFailure error
	for {
		var batch []pitr.Segment
		if err := deps.Store.Sqlx.Select(&batch, `SELECT * FROM pitr_segments WHERE stream=? AND number>?
                AND ((number<? AND local=1 AND remote<>'') OR (number<? AND remote_expired=0)
                     OR (local=0 AND repair_uri<>'') OR number<?)
                ORDER BY number LIMIT 256`, id, cursor, floor.local, floor.remote, min(floor.local, floor.remote)); err != nil {
			return err
		}
		for _, seg := range batch {
			cursor = seg.Number
			if err := ctx.Err(); err != nil {
				return err
			}
			path := walPath(deps.BackupDir, id, seg.Filename)
			keepLocal, keepRemote := seg.Number >= floor.local, seg.Number >= floor.remote
			if !walNamePattern.MatchString(seg.Filename) {
				return fmt.Errorf("invalid WAL segment")
			}
			if seg.RepairURI != "" && !seg.Local && (keepLocal || keepRemote) {
				// Both copies failed. Allow an operator to supply the original
				// file without making newer uploads wait for intervention.
				if err := checkWALDigest(path, seg.Digest); err != nil {
					if firstFailure == nil {
						firstFailure = fmt.Errorf("WAL %s needs manual recovery: %w", seg.Filename, err)
					}
					continue
				}
				if _, err := deps.Store.Sqlx.Exec("UPDATE pitr_segments SET local=1 WHERE stream=? AND number=?", id, seg.Number); err != nil {
					return err
				}
				seg.Local = true
			}
			uri := seg.Remote
			if !keepRemote && uri == "" {
				// A truncated object or a failed PUT may still exist even if
				// its last referencing base expired before the next retry.
				uri = seg.RepairURI
			}
			if uri != "" {
				storedBucket, key, err := parseS3Location(uri)
				if err != nil {
					return err
				}
				if !strings.HasSuffix(key, walKey(id, seg.Filename)) {
					return fmt.Errorf("unexpected WAL key %s", key)
				}
				if !checkedDestination {
					bucket = storedBucket
					remote, err = walPruneClient(ctx, deps, id, bucket)
					if err != nil {
						return err
					}
					checkedDestination = true
				}
				if storedBucket != bucket {
					return fmt.Errorf("inconsistent WAL buckets for stream %s", id)
				}
				if keepRemote {
					if remote == nil {
						continue
					}
					if err := evictLocalWAL(ctx, deps, seg, remote, key, path); err != nil && firstFailure == nil {
						// A single broken segment must not block the rest of the stream.
						firstFailure = err
					}
					continue
				}
				if keepLocal {
					// A previously remote-only base can be downloaded again.
					// Never discard its only surviving WAL copy.
					if !seg.Local || remote == nil {
						continue
					}
					if err := checkWALDigest(path, seg.Digest); err != nil {
						if firstFailure == nil {
							firstFailure = fmt.Errorf("keeping S3 copy of %s: %w", seg.Filename, err)
						}
						continue
					}
				}
				if remote != nil {
					if err := remote.DeleteFile(ctx, key); err != nil {
						if firstFailure == nil {
							firstFailure = err
						}
						continue
					}
				}
			}
			// A recovered file can be needed by both tiers when its base
			// was downloaded again. Leave its S3 repair pending.
			if keepRemote {
				continue
			}
			if keepLocal {
				// Distinguish expired copies from uploads awaiting retry.
				if _, err := deps.Store.Sqlx.Exec("UPDATE pitr_segments SET remote='',repair_uri='',remote_expired=1 WHERE stream=? AND number=?", id, seg.Number); err != nil {
					return err
				}
				continue
			}
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if _, err := deps.Store.Sqlx.Exec("DELETE FROM pitr_segments WHERE stream=? AND number=?", id, seg.Number); err != nil {
				return err
			}
		}
		if len(batch) < 256 {
			break
		}
	}
	_ = os.Remove(filepath.Join(deps.BackupDir, "wal", id)) // only succeeds if empty
	_, err := deps.Store.Sqlx.Exec(`DELETE FROM pitr_destinations WHERE stream=?
        AND NOT EXISTS (SELECT 1 FROM pitr_streams WHERE stream=?)
        AND NOT EXISTS (SELECT 1 FROM pitr_segments WHERE stream=?)`, id, id, id)
	return errors.Join(firstFailure, err)
}

// A successful upload may be old. Recheck the exact object before
// knowingly reducing a segment to a single offsite copy.
func evictLocalWAL(ctx context.Context, deps *Dependencies, seg pitr.Segment, client *s3service.Client, key, path string) error {
	object, err := client.StatFile(ctx, key)
	if err != nil {
		return err
	}
	size := seg.Size
	if size == 0 && object != nil {
		// A legacy local file may be missing or damaged. Recover its size
		// from a verified object rather than trusting an arbitrary HEAD.
		info, statErr := os.Stat(path)
		if statErr == nil && checkWALDigest(path, seg.Digest) == nil {
			size = info.Size()
		} else {
			dir, err := os.MkdirTemp(deps.BackupDir, SnapshotStagingPrefix+"wal-check-")
			if err != nil {
				return err
			}
			defer func() { _ = os.RemoveAll(dir) }()
			size, _, err = streamToLocalFileAtomic(ctx, deps.Archives, client, key, filepath.Join(dir, "check"+compression.EncryptedSuffix), seg.Digest)
			if err != nil {
				return err
			}
		}
	}
	if object == nil || size <= 0 || object.Size != size {
		// Only a definitive 404 or size mismatch reopens an upload.
		// The worker checks the original URI and authenticates the local
		// bytes before PUT. A failed PUT leaves this row pending.
		localErr := checkWALDigest(path, seg.Digest)
		if _, err := deps.Store.Sqlx.Exec(`UPDATE pitr_segments SET repair_uri=remote,remote='',local=?
                WHERE stream=? AND number=? AND remote=? AND local=1`, localErr == nil, seg.Stream, seg.Number, seg.Remote); err != nil {
			return err
		}
		if localErr != nil {
			return fmt.Errorf("S3 and local WAL unavailable for %s, restore the original local file: %w", key, localErr)
		}
		return fmt.Errorf("missing or wrong-sized S3 object %s, retaining local WAL and queuing repair", key)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_, err = deps.Store.Sqlx.Exec("UPDATE pitr_segments SET local=0,size=? WHERE stream=? AND number=?", size, seg.Stream, seg.Number)
	return err
}

// A removed destination is no longer ours to prune. Log once per stream,
// then reclaim expired local copies. A real S3 error still retains the
// catalogue entry for retry. Absolute keys survive prefix changes.
func walPruneClient(ctx context.Context, deps *Dependencies, id, bucket string) (*s3service.Client, error) {
	settings, err := GetActiveOffsiteSettingsDecrypted(deps)
	if err != nil {
		return nil, err
	}
	var endpoint string
	err = deps.Store.Sqlx.Get(&endpoint, "SELECT endpoint FROM pitr_destinations WHERE stream=?", id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if settings == nil || settings.Bucket != bucket || (err == nil && walEndpoint(settings) != endpoint) {
		log.Printf("Warning: leaving expired WAL for stream %s in bucket %q for manual cleanup because its offsite destination is no longer configured", id, bucket)
		return nil, nil
	}
	return s3service.NewClientForAbsoluteKeys(ctx, settings)
}

// verifyRetainedWAL runs during the scheduled read-only scrub. Check each
// local segment once, even when many snapshots share the same stream.
// Matching the write-time digest proves these are the same encrypted bytes
// we already decrypted and verified before publication.
func verifyRetainedWAL(ctx context.Context, deps *Dependencies) error {
	var high int64
	if err := deps.Store.Sqlx.Get(&high, "SELECT coalesce(max(rowid),0) FROM pitr_segments"); err != nil {
		return err
	}
	var cursor int64
	for cursor < high {
		var batch []struct {
			ID int64 `db:"id"`
			pitr.Segment
		}
		if err := deps.Store.Sqlx.Select(&batch, `
            SELECT rowid AS id, * FROM pitr_segments
            WHERE (local=1 OR remote='') AND rowid > ? AND rowid <= ? ORDER BY rowid LIMIT 256`, cursor, high); err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		for _, row := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !streamPattern.MatchString(row.Stream) || !walNamePattern.MatchString(row.Filename) {
				return fmt.Errorf("invalid WAL catalogue entry %d", row.ID)
			}
			filename := walPath(deps.BackupDir, row.Stream, row.Filename)
			if err := checkWALDigest(filename, row.Digest); err != nil {
				return fmt.Errorf("verify WAL %s: %w", filename, err)
			}
			cursor = row.ID
		}
	}
	return nil
}

func checkWALDigest(filename, digest string) error {
	f, err := os.Open(filename) // #nosec G304 -- validated WAL catalogue path
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return compression.ErrDigestMismatch
	}
	return nil
}
