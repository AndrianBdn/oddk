package operations

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/andrianbdn/oddk/internal/compression"
	"github.com/andrianbdn/oddk/internal/operr"
	"github.com/andrianbdn/oddk/internal/store/pitr"
)

const walSize = pitr.SegmentSize

var (
	walNamePattern = regexp.MustCompile("^[A-F0-9]{16}000000[A-F0-9]{2}$")
	streamPattern  = regexp.MustCompile("^[a-f0-9]{32}$")
)

// A 16 MiB segment occupies one of 256 slots per logical 4 GiB WAL file.
// Arithmetic on the concatenated hex name would skip the rollover.
func walName(timeline, n int64) string {
	return fmt.Sprintf("%08X%08X%08X", timeline, n/256, n%256)
}

func walNumber(name string, timeline int64) (int64, error) {
	if !walNamePattern.MatchString(name) {
		return 0, fmt.Errorf("invalid WAL segment %q", name)
	}
	n, err := strconv.ParseInt(name[8:16]+name[22:], 16, 64)
	if err != nil || walName(timeline, n) != name {
		return 0, fmt.Errorf("unexpected WAL timeline in %q", name)
	}
	return n, nil
}

func walSource(ctx context.Context, conn *pgx.Conn) (pitr.Stream, time.Time, error) {
	var st pitr.Stream
	var now time.Time
	var supported bool
	err := conn.QueryRow(ctx, `
        SELECT system_identifier::text, timeline_id, clock_timestamp(),
               current_setting('server_version_num')::int >= 140000 AND
               pg_size_bytes(current_setting('wal_segment_size')) = 16777216 AND
               current_setting('wal_level') <> 'minimal' AND NOT pg_is_in_recovery()
        FROM pg_control_system(), pg_control_checkpoint()`).Scan(&st.System, &st.Timeline, &now, &supported)
	if err != nil {
		return st, now, err
	}
	if !supported {
		return st, now, operr.Invalidf("PITR requires a PostgreSQL 14+ primary with 16 MiB WAL segments and wal_level replica or logical")
	}
	return st, now.UTC(), nil
}

func checkWALSource(ctx context.Context, conn *pgx.Conn, st *pitr.Stream) (time.Time, error) {
	src, now, err := walSource(ctx, conn)
	if err != nil {
		return now, err
	}
	if src.System != st.System || src.Timeline != st.Timeline {
		return now, operr.Conflictf("PostgreSQL system or timeline changed; disable and re-enable PITR and take a new base")
	}
	return now, nil
}

func registerWALBase(ctx context.Context, deps *Dependencies, name, dir string) (*pitr.Base, error) {
	st, err := deps.Store.PITR.Get(name)
	if err != nil || st == nil {
		return nil, err
	}
	if st.Failure != "" {
		return nil, fmt.Errorf("cannot register PITR base while WAL archiving is failing: %s", st.Failure)
	}
	conn, err := ConnectToRunningInstance(ctx, deps, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(ctx) }()
	from, err := checkWALSource(ctx, conn, st)
	if err != nil {
		return nil, err
	}
	first, err := lastBackupWAL(filepath.Join(dir, snapshotBasebackupDir, physicalWalTar), st.Timeline)
	if err != nil {
		return nil, err
	}
	base := &pitr.Base{Stream: st.ID, Timeline: st.Timeline, First: first, From: from}
	if err := deps.Store.PITR.Start(*base); err != nil {
		return nil, err
	}
	return base, nil
}

// pg_basebackup -X stream can run past the backup stop record and pad a
// partial final segment to 16 MiB. Archive that segment again once complete.
// Replay replaces the tar copy before starting PostgreSQL.
func lastBackupWAL(filename string, timeline int64) (int64, error) {
	f, err := os.Open(filename) // #nosec G304 -- pg_basebackup staging directory
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	tr := tar.NewReader(f)
	var last int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
		if h.Typeflag != tar.TypeReg || len(h.Name) != 24 {
			continue
		}
		n, err := walNumber(h.Name, timeline)
		if err != nil {
			return 0, err
		}
		if h.Size != walSize {
			return 0, fmt.Errorf("unexpected size for %s", h.Name)
		}
		last = max(last, n)
	}
	if last == 0 {
		return 0, fmt.Errorf("base backup contains no WAL segments")
	}
	return last, nil
}

type PITROp struct {
	Deps             *Dependencies
	Instance, Action string
	ArchiveInterval  string
}

func (op *PITROp) Name() string { return "PITR " + op.Action + " " + op.Instance }
func (op *PITROp) Type() OpType { return OpTypeWrite }
func (op *PITROp) Execute(ctx context.Context) error {
	deps := op.Deps
	if _, err := deps.Store.Instances.Get(op.Instance); err != nil {
		return err
	}
	st, err := deps.Store.PITR.Get(op.Instance)
	if err != nil {
		return err
	}
	switch op.Action {
	case "enable":
		interval := pitr.DefaultArchiveInterval
		if op.ArchiveInterval != "" {
			interval, err = pitr.ParseArchiveInterval(op.ArchiveInterval)
			if err != nil {
				return operr.Invalidf("%s", err)
			}
			if st != nil {
				return deps.Store.PITR.SetArchiveInterval(st.ID, interval)
			}
		}
		if st != nil {
			return operr.Conflictf("PITR already enabled for %s, use --archive-interval to change the interval", op.Instance)
		}
		conn, err := ConnectToRunningInstance(ctx, deps, op.Instance)
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close(ctx) }()
		src, _, err := walSource(ctx, conn)
		if err != nil {
			return err
		}
		var id [16]byte
		rand.Read(id[:])
		src.ID = hex.EncodeToString(id[:])
		src.Name = op.Instance
		src.ArchiveIntervalSeconds = int64(interval / time.Second)
		return deps.Store.PITR.Enable(src)
	case "disable":
		_, err := deps.Store.PITR.Disable(op.Instance)
		return err
	case "flush":
		if st == nil || st.Next == 0 {
			return operr.Invalidf("enable PITR and take a running physical snapshot first")
		}
		if err := archiveWAL(ctx, deps, st.ID, true, false); err != nil {
			return err
		}
		return archiveWAL(ctx, deps, st.ID, true, true)
	default:
		return operr.Invalidf("unknown PITR action")
	}
}

// RunWALArchiver owns a separate spool. Waiting for the operation mutex
// here could lose hours of WAL during a large scheduled snapshot. The
// cursor compare-and-swap fences a worker across destroy/restore/disable.
func RunWALArchiver(ctx context.Context, deps *Dependencies) {
	var workers sync.WaitGroup
	workers.Go(func() { walWorker(ctx, deps, false) })
	workers.Go(func() { walWorker(ctx, deps, true) })
	workers.Wait()
}

func walWorker(ctx context.Context, deps *Dependencies, upload bool) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		var ids []string
		var err error
		if upload {
			ids, err = deps.Store.PITR.UploadStreams()
		} else {
			err = deps.Store.Sqlx.Select(&ids, `
                SELECT p.stream FROM pitr_streams p JOIN rdbms_instances i ON i.name=p.name
                WHERE i.status='running' AND p.next>0`)
		}
		if err != nil {
			log.Printf("WAL archiver: %v", err)
		}
		for _, id := range ids {
			if ctx.Err() != nil {
				return
			}
			if err := archiveWAL(ctx, deps, id, false, upload); err != nil && ctx.Err() == nil {
				log.Printf("WAL archiver %s: %v", id, err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func archiveWAL(ctx context.Context, deps *Dependencies, id string, force, upload bool) error {
	mu := &deps.walMu
	if upload {
		mu = &deps.walUploadMu
	}
	mu.Lock()
	defer mu.Unlock()
	batch, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var err error
	if upload {
		err = uploadWAL(batch, deps, id, force)
	} else {
		var st pitr.Stream
		err = deps.Store.Sqlx.Get(&st, "SELECT * FROM pitr_streams WHERE stream=?", id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // retired while waiting for the capture lock
		}
		if err != nil {
			return err
		}
		err = captureWAL(batch, deps, &st, force)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var message string
	if err != nil {
		if upload {
			err = fmt.Errorf("WAL upload: %w", err)
		}
		message = err.Error()
	}
	return errors.Join(err, deps.Store.PITR.Report(id, upload, message))
}

// Force the first heartbeat promptly. After a capture failure, retry
// completed segments without generating a new one on every poll.
func walHeartbeatDue(st *pitr.Stream, now time.Time) bool {
	return st.Failure == "" && (st.Through.IsZero() || now.Sub(st.Through.Time) >= time.Duration(st.ArchiveIntervalSeconds)*time.Second)
}

func captureWAL(ctx context.Context, deps *Dependencies, st *pitr.Stream, force bool) error {
	conn, err := ConnectToRunningInstance(ctx, deps, st.Name)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(ctx) }()
	now, err := checkWALSource(ctx, conn, st)
	if err != nil {
		return err
	}
	var file string
	var through time.Time
	if force || walHeartbeatDue(st, now) {
		// Assign an XID in its own autocommitted statement. Even an idle
		// primary needs a COMMIT after the target for time-based replay.
		if _, err := conn.Exec(ctx, "SELECT pg_current_xact_id()"); err != nil {
			return err
		}
		// Inclusive targets need a commit strictly later than the
		// reported boundary, even if both timestamps fall in one tick.
		through = now.Add(-time.Microsecond)
		err = conn.QueryRow(ctx, "SELECT pg_walfile_name(pg_switch_wal())").Scan(&file)
	} else {
		// pg_walfile_name at a boundary returns the PREVIOUS segment.
		err = conn.QueryRow(ctx, "SELECT pg_walfile_name(pg_current_wal_flush_lsn()+1)").Scan(&file)
	}
	if err != nil {
		return err
	}
	last, err := walNumber(file, st.Timeline)
	if err != nil {
		return err
	}
	if through.IsZero() {
		last--
	}
	if last < st.Next-1 {
		return fmt.Errorf("WAL position moved backwards at %s", file)
	}
	if !force && last >= st.Next+32 {
		last = st.Next + 31
		through = time.Time{}
	}
	for n := st.Next; n <= last; n++ {
		name := walName(st.Timeline, n)
		var data []byte
		if err := conn.QueryRow(ctx, "SELECT pg_read_binary_file('pg_wal/' || $1::text,0,16777216)", name).Scan(&data); err != nil {
			return fmt.Errorf("cannot archive required WAL %s (if recycled, start a new PITR stream and snapshot): %w", name, err)
		}
		var mark time.Time
		if n == last {
			mark = through
		}
		if err := storeWAL(ctx, deps, st.ID, n, name, mark, data); err != nil {
			return fmt.Errorf("archive WAL %s: %w", name, err)
		}
	}
	return nil
}

func walPath(root, stream, name string) string {
	return filepath.Join(root, "wal", stream, name+compression.EncryptedSuffix)
}

func storeWAL(ctx context.Context, deps *Dependencies, stream string, n int64, name string, through time.Time, data []byte) error {
	if len(data) != walSize || !streamPattern.MatchString(stream) || !walNamePattern.MatchString(name) {
		return fmt.Errorf("invalid WAL segment or stream")
	}
	dir, err := os.MkdirTemp(deps.BackupDir, SnapshotStagingPrefix+"wal-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	raw := filepath.Join(dir, name)
	if err := os.WriteFile(raw, data, 0o600); err != nil {
		return err
	}
	dest := walPath(deps.BackupDir, stream, name)
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	// Authenticate the stream, segment and heartbeat together with the bytes.
	member := stream + "-" + name + "-" + strconv.FormatInt(through.UnixMicro(), 10)
	written, err := deps.Archives.CreateTarZstdOrdered(ctx, []compression.ArchiveEntry{{SourcePath: raw, ArchiveName: member}}, dest, func(m []compression.Member) error {
		if len(m) != 1 || m[0].Name != member || m[0].Size != walSize {
			return fmt.Errorf("wrong WAL member")
		}
		return nil
	})
	if err != nil {
		return err
	}
	return deps.Store.PITR.Record(pitr.Segment{Stream: stream, Number: n, Filename: name, Digest: written.SHA256, Size: written.Size}, through)
}
