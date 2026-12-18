package operations

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/client"

	"github.com/andrianbdn/oddk/internal/compression"
	"github.com/andrianbdn/oddk/internal/docker"
	"github.com/andrianbdn/oddk/internal/operr"
	s3service "github.com/andrianbdn/oddk/internal/services/s3"
	"github.com/andrianbdn/oddk/internal/store/instances"
	"github.com/andrianbdn/oddk/internal/store/pitr"
)

var targetFormat = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

// ParseRecoveryTarget rejects silent rounding, zone-less times and future targets.
func ParseRecoveryTarget(value string) (time.Time, error) {
	target, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || !targetFormat.MatchString(value) || target.IsZero() || target.Year() < 1 || target.Nanosecond()%1000 != 0 {
		return time.Time{}, operr.Invalidf("recovery target must be an RFC3339 timestamp with a time zone and at most microsecond precision")
	}
	if target.After(time.Now()) {
		return time.Time{}, operr.Invalidf("recovery target is in the future")
	}
	return target.UTC(), nil
}

func validWALBase(b *pitr.Base) bool {
	return streamPattern.MatchString(b.Stream) && b.First > 0 && b.First < 1<<40 && b.Timeline > 0 && b.Timeline < 1<<32 && !b.From.IsZero()
}

func validateRecoveryTarget(entry SnapshotInstanceEntry, target time.Time) error {
	b := entry.PITR
	if !entry.HasData || entryFormat(entry) != SnapshotFormatPhysical || entry.CaptureMode != captureModeBasebackup || b == nil || majorOrZero(entry.Version) < 14 {
		return operr.Invalidf("instance %s requires a running physical snapshot taken with PITR enabled", entry.Name)
	}
	if !validWALBase(b) {
		return operr.Invalidf("invalid PITR base metadata for %s", entry.Name)
	}
	if target.Before(b.From) || target.After(time.Now()) || target.Nanosecond()%1000 != 0 {
		return operr.Invalidf("recovery target must be at or after base completion %s and no later than now", b.From.Format(time.RFC3339Nano))
	}
	return nil
}

// replayWAL is entirely pre-destructive. The only data that leaves the
// isolated server is its stopped data directory, never recovery settings.
func replayWAL(ctx context.Context, deps *Dependencies, params *RestoreInstanceParams, c *compression.Compressor, base *pitr.Base, sourceVersion string, rb instanceRebuild) (dir string, err error) {
	meta := rb.meta
	first, err := lastBackupWAL(filepath.Join(rb.instanceDir, snapshotBasebackupDir, physicalWalTar), base.Timeline)
	if err != nil {
		return "", err
	}
	// v0.1.100 archived only the following segment. Keep existing bases
	// usable when complete. PostgreSQL refuses promotion on a missing tail.
	if sourceVersion == "0.1.100" {
		first++
	}
	if first != base.First {
		return "", operr.Invalidf("PITR start segment does not match pg_wal.tar")
	}
	scratch := docker.ScratchContainerName(meta.Name, time.Now().UnixNano())
	id, err := deps.Docker.CreateScratchCluster(scratch, meta.Name, meta.Version, meta.Image, meta.CPUCores, meta.RAMMB, rb.parameters, params.Target)
	if err != nil {
		return "", err
	}
	defer func() {
		if cleanup := deps.Docker.RemoveScratchCluster(id, scratch); cleanup != nil {
			err = errors.Join(err, fmt.Errorf("scratch cluster %s may contain a copy of the data: %w", scratch, cleanup))
		}
	}()
	if err := restorePhysicalIntoCreatedContainer(ctx, deps, id, meta.Version, rb.instanceDir); err != nil {
		return "", err
	}
	pgdata, err := deps.Docker.ContainerPGData(id, meta.Version)
	if err != nil {
		return "", err
	}
	// Force password authentication even on loopback. WAL may contain a
	// password change after the base that would lock ODDK out on cutover.
	if err := copyRecoveryFile(ctx, deps, id, "/tmp", "oddk-pitr-hba.conf", []byte("host all postgres 127.0.0.1/32 md5\n")); err != nil {
		return "", err
	}
	if err := copyRecoveryFile(ctx, deps, id, pgdata, "recovery.signal", nil); err != nil {
		return "", err
	}
	source := walRestoreSource{params: params, c: c, deps: deps}
	for n := first; ; n++ {
		name := walName(base.Timeline, n)
		data, through, err := source.read(ctx, base.Stream, n, name, rb.instanceDir)
		if err != nil {
			return "", fmt.Errorf("required WAL %s for target %s unavailable: %w", name, params.Target.Format(time.RFC3339Nano), err)
		}
		if err := copyRecoveryFile(ctx, deps, id, pgdata+"/pg_wal", name, data); err != nil {
			return "", err
		}
		if !through.Before(params.Target) {
			break
		}
	}
	if err := deps.Docker.StartContainer(id); err != nil {
		return "", err
	}
	env := scratchClientEnv(majorOrZero(meta.Version))
	if err := waitForScratchTimeout(ctx, deps, id, meta.Image, rb.password, env, 30*time.Minute); err != nil {
		return "", err
	}
	var result bytes.Buffer
	err = runHelperContainer(ctx, deps, helperContainerSpec{
		ContainerName: fmt.Sprintf("oddk-pitr-check-%d", time.Now().UnixNano()), Image: meta.Image,
		JoinNetNSContainer: id, Tool: "psql", Password: rb.password, Env: env, CaptureStdout: &result,
		Cmd: []string{
			"psql", "-X", "-At", "-w", "-h", "127.0.0.1", "-U", "postgres", "-d", "postgres", "-c",
			"SELECT pg_walfile_name(pg_current_wal_insert_lsn()) WHERE NOT pg_is_in_recovery()",
		},
	})
	if err != nil {
		return "", fmt.Errorf("verify promotion with snapshot postgres credential (was it changed after capture?): %w", err)
	}
	current := strings.TrimSpace(result.String())
	if !walNamePattern.MatchString(current) || strings.HasPrefix(current, fmt.Sprintf("%08X", base.Timeline)) {
		return "", fmt.Errorf("scratch recovery did not promote to a new timeline")
	}
	if err := deps.Docker.StopContainer(id); err != nil {
		return "", err
	}
	inspect, err := deps.Docker.GetDockerClient().ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return "", err
	}
	if inspect.Container.State == nil || inspect.Container.State.ExitCode != 0 {
		return "", fmt.Errorf("scratch PostgreSQL did not shut down cleanly")
	}
	dir, err = os.MkdirTemp(rb.instanceDir, "recovered-")
	if err != nil {
		return "", err
	}
	return dir, stagePhysicalCold(ctx, deps, &instances.RDBMSInstance{ContainerID: id, Version: meta.Version}, dir)
}

func copyRecoveryFile(ctx context.Context, deps *Dependencies, id, dest, name string, data []byte) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	mode := int64(0o600)
	if dest == "/tmp" {
		mode = 0o644
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(data)), Mode: mode}); err != nil {
		return err
	}
	if _, err := tw.Write(data); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	_, err := deps.Docker.GetDockerClient().CopyToContainer(ctx, id, client.CopyToContainerOptions{DestinationPath: dest, Content: &buf})
	return err
}

type walRestoreSource struct {
	deps   *Dependencies
	params *RestoreInstanceParams
	c      *compression.Compressor
	client *s3service.Client
	prefix string
}

func (s *walRestoreSource) read(ctx context.Context, stream string, n int64, name, dir string) ([]byte, time.Time, error) {
	tmp, err := os.MkdirTemp(dir, "wal-")
	if err != nil {
		return nil, time.Time{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	seg, err := s.deps.Store.PITR.Segment(stream, n)
	if err != nil {
		return nil, time.Time{}, err
	}
	var digest string
	if seg != nil {
		digest = seg.Digest
	}
	archive := walPath(s.params.BackupDir, stream, name)
	if _, err := os.Stat(archive); errors.Is(err, os.ErrNotExist) {
		remote := s.params.Remote
		key := walKey(stream, name)
		switch {
		case remote != nil:
			if s.client == nil {
				client, object, _, err := newSnapshotFetchClient(ctx, s.deps, remote)
				if err != nil {
					return nil, time.Time{}, err
				}
				prefix, _, ok := strings.Cut(object, SnapshotS3Prefix+"/")
				if !ok {
					return nil, time.Time{}, operr.Invalidf("cannot locate sibling WAL prefix for this snapshot")
				}
				s.client, s.prefix = client, prefix
			}
			key = s.prefix + key
		case seg != nil && seg.Remote != "":
			settings, err := GetActiveOffsiteSettingsDecrypted(s.deps)
			if err != nil {
				return nil, time.Time{}, err
			}
			if settings == nil {
				return nil, time.Time{}, operr.Invalidf("WAL is offsite but offsite settings are missing")
			}
			bucket, err := s.deps.Store.PITR.RecoveryBucket(stream)
			if err != nil {
				return nil, time.Time{}, err
			}
			if bucket != settings.Bucket {
				return nil, time.Time{}, operr.Invalidf("WAL requires its original S3 bucket and endpoint")
			}
			key, err = parseRemoteS3Location(seg.Remote, settings.Bucket)
			if err != nil {
				return nil, time.Time{}, err
			}
			if s.client == nil {
				s.client, err = s3service.NewClientForAbsoluteKeys(ctx, settings)
				if err != nil {
					return nil, time.Time{}, err
				}
			}
		default:
			return nil, time.Time{}, operr.Invalidf("missing %s; check archive coverage or flush WAL", archive)
		}
		archive = filepath.Join(tmp, "segment"+compression.EncryptedSuffix)
		if _, _, err := streamToLocalFileAtomic(ctx, s.c, s.client, key, archive, digest); err != nil {
			return nil, time.Time{}, err
		}
	}
	return extractWAL(ctx, s.c, archive, digest, filepath.Join(tmp, "out"), stream, name)
}

func extractWAL(ctx context.Context, c *compression.Compressor, archive, digest, dir, stream, name string) ([]byte, time.Time, error) {
	if err := c.ExtractTarZstdWith(ctx, archive, dir, compression.ExtractOptions{WantSHA256: digest, RequireEncrypted: true}); err != nil {
		return nil, time.Time{}, err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, time.Time{}, err
	}
	if len(files) != 1 || !files[0].Type().IsRegular() {
		return nil, time.Time{}, operr.Invalidf("expected one WAL segment")
	}
	stamp, ok := strings.CutPrefix(files[0].Name(), stream+"-"+name+"-")
	micros, err := strconv.ParseInt(stamp, 10, 64)
	if !ok || err != nil {
		return nil, time.Time{}, operr.Invalidf("wrong WAL stream or segment")
	}
	info, err := files[0].Info()
	if err != nil {
		return nil, time.Time{}, err
	}
	if info.Size() != walSize {
		return nil, time.Time{}, operr.Invalidf("incorrect WAL segment size")
	}
	data, err := os.ReadFile(filepath.Join(dir, files[0].Name())) // #nosec G304 -- extracted regular file
	return data, time.UnixMicro(micros).UTC(), err
}
