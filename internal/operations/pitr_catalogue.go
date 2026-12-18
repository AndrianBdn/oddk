package operations

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/andrianbdn/oddk/internal/operr"
	"github.com/andrianbdn/oddk/internal/store/pitr"
)

type walBaseCandidate struct {
	id   int
	base pitr.Base
}

// Catalogue order reflects snapshot creation, which can be appreciably
// earlier than the completion time of a particular instance's base.
func walBases(deps *Dependencies, name string, target time.Time) ([]walBaseCandidate, error) {
	records, err := deps.Store.Snapshot.List()
	if err != nil {
		return nil, err
	}
	buckets := map[string]string{}
	var bases []walBaseCandidate
	for _, rec := range records {
		if rec.Status != "completed" || rec.Format != SnapshotFormatPhysical {
			continue
		}
		for _, entry := range rec.Instances {
			b := entry.PITR
			if entry.Name != name || !entry.HasData || b == nil || b.From.After(target) || !validWALBase(b) {
				continue
			}
			if rec.LocalPath == "" || !localArchivePresent("", rec.LocalPath) {
				bucket, ok := buckets[b.Stream]
				if !ok {
					bucket, err = deps.Store.PITR.RecoveryBucket(b.Stream)
					if err != nil {
						return nil, err
					}
					buckets[b.Stream] = bucket
				}
				if _, err := parseRemoteS3Location(rec.RemotePath, bucket); err != nil {
					continue
				}
			}
			bases = append(bases, walBaseCandidate{id: rec.ID, base: *b})
		}
	}
	slices.SortFunc(bases, func(a, b walBaseCandidate) int {
		if cmp := a.base.From.Compare(b.base.From); cmp != 0 {
			return cmp
		}
		return a.id - b.id
	})
	return bases, nil
}

// SelectPITRBase runs under the restore executor, before resolving a
// catalogue ID or touching the live instance.
func SelectPITRBase(deps *Dependencies, name string, target time.Time) (int, error) {
	bases, err := walBases(deps, name, target)
	if err != nil {
		return 0, err
	}
	live, err := deps.Store.Instances.Get(name)
	if err != nil && !errors.Is(err, operr.ErrNotFound) {
		return 0, err
	}
	active, err := deps.Store.PITR.Get(name)
	if err != nil {
		return 0, err
	}
	for _, candidate := range slices.Backward(bases) {
		// A reused name alone is insufficient consent to replace a different
		// cluster. A deleted instance can still be recovered from its history.
		if live != nil && (candidate.base.From.Before(live.CreatedAt.Time) || (active != nil && active.ID != candidate.base.Stream)) {
			return 0, operr.Invalidf("PITR base for %s predates the current instance or belongs to a different stream, specify --id explicitly", name)
		}
		ok, err := deps.Store.PITR.Covers(candidate.base, target)
		if err != nil {
			return 0, err
		}
		if ok {
			return candidate.id, nil
		}
	}
	return 0, operr.Invalidf("no retained PITR base with continuous WAL for %s through %s; check pitr status or specify an archive", name, target.Format(time.RFC3339Nano))
}

// DetailedPITRStatus keeps the full catalogue scans out of health checks.
func DetailedPITRStatus(deps *Dependencies, name string) (*pitr.Status, error) {
	st, err := deps.Store.PITR.Status(name)
	if err != nil || st == nil {
		return nil, err
	}
	if err := measureLegacyWAL(deps, st.ID); err != nil {
		return nil, err
	}
	st.Usage, err = deps.Store.PITR.Usage(st.ID)
	if err != nil || st.Through.IsZero() {
		return st, err
	}
	bases, err := walBases(deps, name, st.Through)
	if err != nil {
		return nil, err
	}
	for _, candidate := range bases {
		b := candidate.base
		if b.Stream != st.ID || b.Timeline != st.Timeline {
			continue
		}
		ok, err := deps.Store.PITR.Covers(b, st.Through)
		if err != nil {
			return nil, err
		}
		if ok {
			st.RecoverableFrom = b.From
			break
		}
	}
	if st.RecoverableFrom.IsZero() && st.Problem == "" && !st.Through.Before(st.BaseFrom) {
		st.Problem = "no accessible PITR base with continuous WAL through the latest heartbeat"
	}
	return st, nil
}

// Pre-026 archives have no size in SQLite. Bound the working set and
// advance past missing files so a later status request can retry them.
func measureLegacyWAL(deps *Dependencies, id string) error {
	var cursor int64
	for {
		var batch []pitr.Segment
		if err := deps.Store.Sqlx.Select(&batch, `SELECT * FROM pitr_segments
            WHERE stream=? AND number>? AND local=1 AND size=0 ORDER BY number LIMIT 256`, id, cursor); err != nil {
			return err
		}
		for _, seg := range batch {
			cursor = seg.Number
			if !streamPattern.MatchString(seg.Stream) || !walNamePattern.MatchString(seg.Filename) {
				return fmt.Errorf("invalid WAL catalogue entry")
			}
			info, err := os.Stat(walPath(deps.BackupDir, seg.Stream, seg.Filename))
			if err != nil || checkWALDigest(walPath(deps.BackupDir, seg.Stream, seg.Filename), seg.Digest) != nil {
				continue
			}
			if _, err := deps.Store.Sqlx.Exec("UPDATE pitr_segments SET size=? WHERE stream=? AND number=? AND size=0", info.Size(), seg.Stream, seg.Number); err != nil {
				return err
			}
		}
		if len(batch) < 256 {
			return nil
		}
	}
}
