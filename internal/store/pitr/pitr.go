// Package pitr owns the WAL cursor and segment catalogue. Disabling a
// stream removes its cursor, never the segments retained by older snapshots.
package pitr

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/andrianbdn/oddk/internal/rfc3339time"
)

const (
	DefaultArchiveInterval = 5 * time.Minute
	SegmentSize            = 16 << 20
)

func ParseArchiveInterval(value string) (time.Duration, error) {
	d, err := time.ParseDuration(value)
	if err != nil || d < time.Minute || d > time.Hour || d%time.Second != 0 {
		return 0, fmt.Errorf("archive interval must be a whole number of seconds between 1m and 1h")
	}
	return d, nil
}

type Store struct{ DB *sqlx.DB }

type Base struct {
	Stream   string    `json:"stream"`
	Timeline int64     `json:"timeline"`
	First    int64     `json:"first"`
	From     time.Time `json:"from"`
}

type Stream struct {
	ArchiveIntervalSeconds int64            `db:"archive_interval_seconds"`
	Name                   string           `db:"name"`
	ID                     string           `db:"stream"`
	System                 string           `db:"system_id"`
	Timeline               int64            `db:"timeline"`
	Next                   int64            `db:"next"`
	Started                rfc3339time.Time `db:"started"`
	Through                rfc3339time.Time `db:"through"`
	Failure                string           `db:"failure"`
	UploadFailure          string           `db:"upload_failure"`
}

type Segment struct {
	RepairURI     string           `db:"repair_uri"`
	Size          int64            `db:"size"`
	Local         bool             `db:"local"`
	RemoteExpired bool             `db:"remote_expired"`
	Through       rfc3339time.Time `db:"through"`
	Stream        string           `db:"stream"`
	Number        int64            `db:"number"`
	Filename      string           `db:"filename"`
	Digest        string           `db:"digest"`
	Remote        string           `db:"remote"`
}

func (s Store) Get(name string) (*Stream, error) {
	var st Stream
	err := s.DB.Get(&st, "SELECT * FROM pitr_streams WHERE name=?", name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &st, err
}

func (s Store) Enable(st Stream) error {
	if st.ArchiveIntervalSeconds == 0 {
		st.ArchiveIntervalSeconds = int64(DefaultArchiveInterval / time.Second)
	}
	_, err := s.DB.Exec("INSERT INTO pitr_streams(name,stream,system_id,timeline,archive_interval_seconds) VALUES(?,?,?,?,?)", st.Name, st.ID, st.System, st.Timeline, st.ArchiveIntervalSeconds)
	return err
}

func (s Store) SetArchiveInterval(id string, interval time.Duration) error {
	_, err := s.DB.Exec("UPDATE pitr_streams SET archive_interval_seconds=? WHERE stream=?", int64(interval/time.Second), id)
	return err
}

func (s Store) Disable(name string) (bool, error) {
	result, err := s.DB.Exec("DELETE FROM pitr_streams WHERE name=?", name)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

func (s Store) Start(base Base) error {
	// A capture failure can arrive while pg_wal.tar is being scanned.
	// Only the first base initializes the cursor. Never jump past a gap.
	res, err := s.DB.Exec(`UPDATE pitr_streams
        SET next=CASE WHEN next=0 THEN ? ELSE next END, started=coalesce(started,?)
        WHERE stream=? AND failure=''`, base.First, rfc3339time.Now(), base.Stream)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("PITR stream retired or WAL capture failed during base registration")
	}
	return nil
}

func (s Store) Record(seg Segment, through time.Time) error {
	tx, err := s.DB.Beginx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec("UPDATE pitr_streams SET next=next+1, through=coalesce(?,through) WHERE stream=? AND next=?", rfc3339time.Time{Time: through}, seg.Stream, seg.Number)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("WAL cursor changed while archiving %s", seg.Filename)
	}
	if _, err = tx.Exec("INSERT INTO pitr_segments(stream,number,filename,digest,size,through) VALUES(?,?,?,?,?,?)", seg.Stream, seg.Number, seg.Filename, seg.Digest, seg.Size, rfc3339time.Time{Time: through}); err != nil {
		return err
	}
	// Bind even the first pending upload to its intended destination,
	// before an outage or retirement can strand it without a remote URI.
	if _, err = tx.Exec(`INSERT OR IGNORE INTO pitr_destinations(stream,bucket,prefix,endpoint)
        SELECT ?,bucket,coalesce(bucket_path,''),coalesce(endpoint,'')
        FROM offsite_settings WHERE active=1 ORDER BY id DESC LIMIT 1`, seg.Stream); err != nil {
		return err
	}
	if err := recordActivity(tx, seg.Stream, 1, seg.Size, 0, 0); err != nil {
		return err
	}
	return tx.Commit()
}

// Uploads are owned by the segment catalogue, even after the source instance
// and its cursor have gone away. Revisit active errors so they clear when the
// last pending segment expires or offsite storage is disabled.
func (s Store) UploadStreams() ([]string, error) {
	var ids []string
	err := s.DB.Select(&ids, `
        SELECT stream FROM pitr_streams WHERE upload_failure<>''
        UNION
        SELECT DISTINCT stream FROM pitr_segments
        WHERE remote='' AND remote_expired=0 AND local=1 AND EXISTS (SELECT 1 FROM offsite_settings WHERE active=1)`)
	return ids, err
}

type RetiredUpload struct {
	Stream  string `db:"stream" json:"stream"`
	Pending int    `db:"pending" json:"pending"`
}

func (s Store) RetiredUploads() ([]RetiredUpload, error) {
	var uploads []RetiredUpload
	err := s.DB.Select(&uploads, `
        SELECT s.stream, count(*) AS pending FROM pitr_segments s
        WHERE s.remote='' AND s.remote_expired=0 AND NOT EXISTS (SELECT 1 FROM pitr_streams p WHERE p.stream=s.stream)
          AND (EXISTS (SELECT 1 FROM offsite_settings WHERE active=1)
            OR EXISTS (SELECT 1 FROM pitr_destinations d WHERE d.stream=s.stream))
        GROUP BY s.stream ORDER BY s.stream`)
	return uploads, err
}

func (s Store) Report(stream string, upload bool, failure string) error {
	query := "UPDATE pitr_streams SET failure=? WHERE stream=? AND failure<>?"
	if upload {
		query = "UPDATE pitr_streams SET upload_failure=? WHERE stream=? AND upload_failure<>?"
	}
	_, err := s.DB.Exec(query, failure, stream, failure)
	return err
}

func (s Store) Status(name string) (*Status, error) {
	st, err := s.Get(name)
	if err != nil || st == nil {
		return nil, err
	}
	// The wire format must preserve microseconds. rfc3339time.Time's
	// JSON encoding rounds down to seconds, which could put the first
	// usable target before the end of the base backup.
	status := &Status{
		ArchiveIntervalSeconds: st.ArchiveIntervalSeconds, ID: st.ID, Timeline: st.Timeline, Next: st.Next,
		Through: st.Through.Time, Started: st.Started.Time, Failure: st.Failure, UploadFailure: st.UploadFailure,
	}
	var from, uploaded rfc3339time.Time
	// A cursor may be started while the first archive is still being written,
	// or outlive the last base after manual removal.
	err = s.DB.QueryRow(`
        SELECT h.id, json_extract(i.value,'$.pitr.from')
        FROM snapshot_history h, json_each(h.instances_json) i
        WHERE json_extract(i.value,'$.pitr.stream')=?
        ORDER BY h.id DESC LIMIT 1`, st.ID).Scan(&status.BaseID, &from)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	bucket, err := s.RecoveryBucket(st.ID)
	if err != nil {
		return nil, err
	}
	// Retrying a previously published segment opens a hole before the most
	// recent upload. Never advertise an S3 heartbeat beyond that hole.
	var gap, unavailable, missing bool
	err = s.DB.QueryRow(`WITH pending AS (
        SELECT coalesce(min(number),1099511627776) AS first FROM pitr_segments
        WHERE stream=? AND remote='' AND remote_expired=0)
        SELECT EXISTS(SELECT 1 FROM offsite_settings WHERE active=1),
            (SELECT through FROM pitr_segments WHERE stream=? AND number<pending.first
                AND remote<>'' AND through IS NOT NULL ORDER BY number DESC LIMIT 1),
            (EXISTS(SELECT 1 FROM pitr_segments WHERE stream=? AND repair_uri<>'')
             OR EXISTS(SELECT 1 FROM pitr_segments WHERE stream=? AND number>pending.first AND remote<>'')),
            EXISTS(SELECT 1 FROM pitr_segments WHERE stream=? AND local=0
                AND (?='' OR instr(remote,'s3://'||?||'/')<>1)),
            EXISTS(SELECT 1 FROM pitr_segments WHERE stream=? AND local=0 AND remote='')
        FROM pending`, st.ID, st.ID, st.ID, st.ID, st.ID, bucket, bucket, st.ID).Scan(&status.Offsite, &uploaded, &gap, &unavailable, &missing)
	if err != nil {
		return nil, err
	}
	if bucket == "" || unavailable {
		uploaded = rfc3339time.Time{}
	}
	if status.UploadFailure == "" {
		switch {
		case missing:
			status.UploadFailure = "local and offsite WAL unavailable, restore the missing WAL file or take a new base"
		case unavailable:
			status.UploadFailure = "offsite-only WAL unavailable, restore the original S3 destination"
		case gap:
			status.UploadFailure = "gap in offsite WAL coverage, awaiting upload"
		}
	}
	status.BaseFrom = from.Time
	status.UploadedThrough = uploaded.Time
	if !status.Through.IsZero() {
		status.LagSeconds = max(0, int64(time.Since(status.Through).Seconds()))
	}
	status.Problem = status.problem(time.Now())
	return status, nil
}

type Status struct {
	ArchiveIntervalSeconds int64     `json:"archiveIntervalSeconds"`
	RecoverableFrom        time.Time `json:"recoverableFrom,omitzero"`
	Usage                  *Usage    `json:"usage,omitempty"`
	ID                     string    `json:"stream"`
	Timeline               int64     `json:"timeline"`
	Next                   int64     `json:"next"`
	Failure                string    `json:"failure,omitempty"`
	UploadFailure          string    `json:"uploadFailure,omitempty"`
	Started                time.Time `json:"started,omitzero"`
	Through                time.Time `json:"through,omitzero"`
	BaseFrom               time.Time `json:"baseFrom,omitzero"`
	UploadedThrough        time.Time `json:"uploadedThrough,omitzero"`
	Offsite                bool      `json:"offsite"`
	LagSeconds             int64     `json:"lagSeconds"`
	BaseID                 int       `json:"baseId"`
	Problem                string    `json:"problem,omitempty"`
}

func (s Status) problem(now time.Time) string {
	limit := time.Duration(s.ArchiveIntervalSeconds)*time.Second + 2*time.Minute
	switch {
	case s.Failure != "":
		return s.Failure
	case s.UploadFailure != "":
		return s.UploadFailure
	case s.BaseID == 0:
		return "no PITR base — take a running physical snapshot"
	case s.Through.IsZero() && now.Sub(s.Started) > 3*time.Minute:
		return "no WAL heartbeat in 3 minutes"
	case !s.Through.IsZero() && now.Sub(s.Through) > limit:
		return fmt.Sprintf("WAL archiving is more than %s behind", limit)
	case s.Offsite && now.Sub(s.Started) > limit && now.Sub(s.UploadedThrough) > limit:
		return fmt.Sprintf("offsite WAL archiving is more than %s behind", limit)
	}
	return ""
}

func (s Store) Segment(stream string, number int64) (*Segment, error) {
	var seg Segment
	err := s.DB.Get(&seg, "SELECT * FROM pitr_segments WHERE stream=? AND number=?", stream, number)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &seg, err
}
