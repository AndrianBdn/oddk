package pitr

import (
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/andrianbdn/oddk/internal/rfc3339time"
)

// Count completed work independently of retention. Bucket by wall-clock
// minute so retrying yesterday's WAL counts against today's upload traffic.
func recordActivity(tx *sqlx.Tx, stream string, archived, size, uploads, sent int64) error {
	minute := time.Now().Unix() / 60
	if _, err := tx.Exec("DELETE FROM pitr_activity WHERE minute<=?", minute-1440); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO pitr_activity(minute,stream,archived,archive_bytes,uploads,uploaded_bytes)
        VALUES(?,?,?,?,?,?) ON CONFLICT(minute,stream) DO UPDATE SET
        archived=archived+excluded.archived, archive_bytes=archive_bytes+excluded.archive_bytes,
        uploads=uploads+excluded.uploads, uploaded_bytes=uploaded_bytes+excluded.uploaded_bytes`,
		minute, stream, archived, size, uploads, sent)
	return err
}

func (s Store) MarkUploaded(seg Segment, uri string, size int64) error {
	tx, err := s.DB.Beginx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("UPDATE pitr_segments SET remote=?,repair_uri='',size=? WHERE stream=? AND number=?", uri, size, seg.Stream, seg.Number); err != nil {
		return err
	}
	if err := recordActivity(tx, seg.Stream, 0, 0, 1, size); err != nil {
		return err
	}
	return tx.Commit()
}

// Usage records WAL for one stream. Retained bytes are catalogue totals.
// The last 24 hours include the current minute and 1,439 preceding minutes.
type Usage struct {
	LocalBytes          int64   `json:"localBytes"`
	S3Bytes             int64   `json:"s3Bytes"`
	PendingUploads      int64   `json:"pendingUploads"`
	RawBytes24h         int64   `json:"rawBytes24h"`
	ArchiveBytes24h     int64   `json:"archiveBytes24h"`
	CompressionRatio24h float64 `json:"compressionRatio24h"`
	UploadedBytes24h    int64   `json:"uploadedBytes24h"`
	Uploads24h          int64   `json:"uploads24h"`
}

func (s Store) Usage(id string) (*Usage, error) {
	var u Usage
	err := s.DB.QueryRow(`SELECT
        coalesce(sum(size) FILTER (WHERE local=1),0),
        coalesce(sum(size) FILTER (WHERE remote<>''),0),
        count(*) FILTER (WHERE remote='' AND remote_expired=0 AND
            (EXISTS(SELECT 1 FROM offsite_settings WHERE active=1) OR
             EXISTS(SELECT 1 FROM pitr_destinations WHERE stream=?)))
        FROM pitr_segments WHERE stream=?`, id, id).Scan(&u.LocalBytes, &u.S3Bytes, &u.PendingUploads)
	if err != nil {
		return nil, err
	}
	err = s.DB.QueryRow(`SELECT coalesce(sum(archived),0)*?, coalesce(sum(archive_bytes),0),
        coalesce(sum(uploads),0), coalesce(sum(uploaded_bytes),0)
        FROM pitr_activity WHERE stream=? AND minute>?`, SegmentSize, id, time.Now().Unix()/60-1440).
		Scan(&u.RawBytes24h, &u.ArchiveBytes24h, &u.Uploads24h, &u.UploadedBytes24h)
	if err != nil {
		return nil, err
	}
	if u.ArchiveBytes24h > 0 {
		u.CompressionRatio24h = float64(u.RawBytes24h) / float64(u.ArchiveBytes24h)
	}
	return &u, nil
}

// RecoveryBucket returns the configured bucket only if it can be used for
// this stream. Absolute keys survive prefix changes. Streams predating
// destination pinning still require a matching bucket in each URI.
func (s Store) RecoveryBucket(stream string) (string, error) {
	var bucket string
	err := s.DB.Get(&bucket, `SELECT coalesce((SELECT o.bucket FROM offsite_settings o
        LEFT JOIN pitr_destinations d ON d.stream=?
        WHERE o.active=1 AND (d.stream IS NULL OR
           (o.bucket=d.bucket AND coalesce(o.endpoint,'')=d.endpoint))
        ORDER BY o.id DESC LIMIT 1),'')`, stream)
	return bucket, err
}

// Covers checks the catalogue only. Restore authenticates every actual file
// and replays through the target before replacing the live cluster.
func (s Store) Covers(base Base, target time.Time) (bool, error) {
	if target.Before(base.From) {
		return false, nil
	}
	bucket, err := s.RecoveryBucket(base.Stream)
	if err != nil {
		return false, err
	}
	var ok bool
	err = s.DB.Get(&ok, `WITH boundary AS (
        SELECT number FROM pitr_segments WHERE stream=? AND number>=? AND through>=?
        ORDER BY number LIMIT 1)
        SELECT EXISTS(SELECT 1 FROM boundary b WHERE
            b.number-?+1 = (SELECT count(*) FROM pitr_segments
                WHERE stream=? AND number BETWEEN ? AND b.number
                AND filename=printf('%08X%08X%08X',?,number / 256,number % 256)
                AND (local=1 OR (?<>'' AND instr(remote,'s3://'||?||'/')=1))))`,
		base.Stream, base.First, rfc3339time.Time{Time: target}, base.First, base.Stream, base.First, base.Timeline, bucket, bucket)
	return ok, err
}
