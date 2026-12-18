package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andrianbdn/oddk/internal/operations"
	s3service "github.com/andrianbdn/oddk/internal/services/s3"
	snapshotstore "github.com/andrianbdn/oddk/internal/store/snapshot"
)

// handleSnapshotMake handles POST /api/snapshot
//
// Snapshotting dumps every instance in turn through ephemeral helper
// containers, so it runs through the sequential executor like any other write
// operation — it must not interleave with an instance being created, destroyed
// or upgraded underneath it.
func (s *Server) handleSnapshotMake(w http.ResponseWriter, r *http.Request) {
	// A snapshot dumps every database in the deployment; on anything
	// non-trivial that comfortably exceeds the 30s WriteTimeout, which would
	// fail the response for a snapshot that actually succeeded.
	s.clearWriteDeadline(w, "snapshot make")

	// A POST with no body is normal here (comment and format are optional),
	// but a body that FAILS to parse must be a 400, not silently treated as
	// empty: it may have carried "format":"logical", and producing a physical
	// archive against an explicit request is the one substitution this
	// endpoint must never make.
	var req struct {
		Comment string `json:"comment"`
		Format  string `json:"format"`
	}
	body, readErr := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if readErr != nil {
		s.writeError(w, http.StatusBadRequest, "could not read request body")
		return
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}

	// Empty means the default (physical); an unknown value is a client bug and
	// must not silently produce some other format's archive.
	format, err := operations.NormalizeSnapshotFormat(req.Format)
	if err != nil {
		s.writeOpError(w, err)
		return
	}

	var result *operations.MakeSnapshotResult
	op := &snapshotMakeOp{
		params: &operations.MakeSnapshotParams{BackupDir: s.backupDir, Comment: req.Comment, Format: format},
		deps:   s.opDeps,
		result: &result,
	}

	// context.Background(), not r.Context(): a snapshot can run for a long time
	// on a large deployment, and a disconnected CLI must not abort it midway
	// and leave a partial staging tree behind. See the operations layer notes.
	if err := s.executor.Execute(context.Background(), op); err != nil {
		s.writeOpError(w, err)
		return
	}

	s.writeJSON(w, http.StatusOK, result)
}

// snapshotMakeOp implements the Operation interface for snapshot creation.
type snapshotMakeOp struct {
	params *operations.MakeSnapshotParams
	deps   *operations.Dependencies
	result **operations.MakeSnapshotResult
}

func (op *snapshotMakeOp) Name() string {
	return "MakeSnapshot"
}

func (op *snapshotMakeOp) Type() operations.OpType {
	return operations.OpTypeWrite
}

func (op *snapshotMakeOp) Execute(ctx context.Context) error {
	result, err := operations.MakeSnapshot(ctx, op.deps, op.params)
	if err != nil {
		return err
	}
	*op.result = result
	return nil
}

// AWSCredentialsBody carries CLIENT-resolved static AWS credentials for a
// one-shot S3 fetch. Precedent for secrets in a request body:
// PUT /api/offsite/config has always carried secretAccessKey the same way,
// over the same loopback-by-default channel.
//
// NEVER log this struct, its enclosing request, or a resolved aws.Credentials
// value. The daemon uses the triple only to build an in-memory S3 client;
// nothing persists it.
type AWSCredentialsBody struct {
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`

	// SessionToken is required for STS/SSO-derived credentials (an instance
	// role resolved on the client, an assumed role, an SSO session) — they do
	// not authenticate without it.
	SessionToken string `json:"sessionToken,omitempty"`

	// Source is the chain rung that produced the triple (e.g.
	// "EnvConfigCredentials"), for the daemon's log line only.
	Source string `json:"source,omitempty"`
}

// SnapshotArchiveSource selects the archive a snapshot restore reads, shared by
// restore-instance and restore-database. Exactly one of FilePath, SnapshotID or
// S3URI must be set.
type SnapshotArchiveSource struct {
	// FilePath is a path on the DAEMON's filesystem (the original form).
	FilePath string `json:"filePath,omitempty"`

	// SnapshotID names a row in this host's snapshot catalogue; the daemon
	// downloads it from S3 first (via offsite settings) if the local copy is
	// gone.
	SnapshotID int `json:"snapshotId,omitempty"`

	// S3URI names an s3://bucket/key archive, possibly from another
	// deployment. Region, Endpoint and Credentials apply only to this mode.
	S3URI       string              `json:"s3Uri,omitempty"`
	Region      string              `json:"region,omitempty"`
	Endpoint    string              `json:"endpoint,omitempty"`
	Credentials *AWSCredentialsBody `json:"credentials,omitempty"`

	// MasterKeyPath is the SOURCE host's master.key, needed only when the
	// snapshot came from a different deployment. Empty means this host's key.
	MasterKeyPath string `json:"masterKeyPath,omitempty"`
}

// resolve validates the source selection and converts it for the operations
// layer. The returned string is a 400 message; empty means valid.
func (src SnapshotArchiveSource) resolve() (*operations.RestoreArchiveSource, string) {
	sources := 0
	if src.FilePath != "" {
		sources++
	}
	if src.SnapshotID != 0 {
		sources++
	}
	if src.S3URI != "" {
		sources++
	}
	if sources != 1 {
		return nil, "exactly one of filePath, snapshotId or s3Uri is required"
	}
	if src.SnapshotID < 0 {
		return nil, "invalid snapshot id"
	}
	if src.S3URI == "" && (src.Region != "" || src.Endpoint != "" || src.Credentials != nil) {
		return nil, "region, endpoint and credentials are only meaningful with s3Uri"
	}

	out := &operations.RestoreArchiveSource{
		ArchivePath:   src.FilePath,
		SnapshotID:    src.SnapshotID,
		MasterKeyPath: src.MasterKeyPath,
	}
	if src.S3URI != "" {
		spec := &operations.RemoteSnapshotSpec{
			URI:      src.S3URI,
			Region:   src.Region,
			Endpoint: src.Endpoint,
		}
		if src.Credentials != nil {
			spec.Credentials = &s3service.StaticCredentials{
				AccessKeyID:     src.Credentials.AccessKeyID,
				SecretAccessKey: src.Credentials.SecretAccessKey,
				SessionToken:    src.Credentials.SessionToken,
			}
		}
		out.Remote = spec
	}
	return out, ""
}

// SnapshotRestoreInstanceRequest is the body of POST /api/snapshot/restore-instance.
type SnapshotRestoreInstanceRequest struct {
	To       json.RawMessage `json:"to,omitempty"`
	Instance string          `json:"instance"`
	SnapshotArchiveSource
}

// An explicitly blank or null selector is never permission to pick a
// different archive. Check presence before decoding into the shared source.
func (req *SnapshotRestoreInstanceRequest) UnmarshalJSON(data []byte) error {
	type wire SnapshotRestoreInstanceRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode((*wire)(req)); err != nil {
		return err
	}
	var provided struct {
		ID   json.RawMessage `json:"snapshotId"`
		File json.RawMessage `json:"filePath"`
		URI  json.RawMessage `json:"s3Uri"`
	}
	if err := json.Unmarshal(data, &provided); err != nil {
		return err
	}
	if (provided.ID != nil && req.SnapshotID <= 0) || (provided.File != nil && req.FilePath == "") || (provided.URI != nil && req.S3URI == "") {
		return fmt.Errorf("invalid explicit snapshot source")
	}
	return nil
}

// handleSnapshotRestoreInstance handles POST /api/snapshot/restore-instance
//
// Unlike `snapshot apply` — which rebuilds a whole host, runs daemon-less and
// demands an empty deployment — this restores ONE instance into a deployment
// that stays up. That is exactly why it is an endpoint: it needs the executor's
// serialization and the health-check pause, both of which live in the daemon.
func (s *Server) handleSnapshotRestoreInstance(w http.ResponseWriter, r *http.Request) {
	var req SnapshotRestoreInstanceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Instance == "" {
		s.writeError(w, http.StatusBadRequest, "instance is required")
		return
	}
	var target time.Time
	if req.To != nil || r.URL.Path == "/api/snapshot/restore-instance-to" {
		var value string
		if err := json.Unmarshal(req.To, &value); err != nil {
			s.writeError(w, http.StatusBadRequest, "to must be an RFC3339 timestamp")
			return
		}
		parsed, err := operations.ParseRecoveryTarget(value)
		if err != nil {
			s.writeOpError(w, err)
			return
		}
		target = parsed
	}
	src, invalid := req.resolve()
	if !target.IsZero() && req.SnapshotArchiveSource == (SnapshotArchiveSource{}) {
		src = &operations.RestoreArchiveSource{}
	} else if invalid != "" {
		s.writeError(w, http.StatusBadRequest, invalid)
		return
	}
	// Extracting an archive and replaying every database in an instance runs far
	// past the 30s WriteTimeout — and an S3 fetch may come first.
	s.clearWriteDeadline(w, fmt.Sprintf("snapshot restore-instance %s", req.Instance))

	// The cluster is torn down and rebuilt underneath the health checker, and
	// its cached connection must not outlive the container it points at.
	s.pauseHealthChecksAndCleanupConnections(req.Instance)
	defer s.unpauseHealthChecks()

	var result *operations.RestoreInstanceResult
	op := &snapshotRestoreInstanceOp{
		src: src,
		params: &operations.RestoreInstanceParams{
			Target:        target,
			Remote:        src.Remote,
			InstanceName:  req.Instance,
			MasterKeyPath: req.MasterKeyPath,
			BackupDir:     s.backupDir,
		},
		deps:   s.opDeps,
		result: &result,
	}

	// context.Background(), not r.Context(): aborting midway would leave the
	// instance with a destroyed cluster and a partial restore.
	if err := s.executor.Execute(context.Background(), op); err != nil {
		s.writeOpError(w, err)
		return
	}

	s.writeJSON(w, http.StatusOK, result)
}

// snapshotRestoreInstanceOp implements the Operation interface for restoring a
// single instance out of a snapshot. Resolving the archive source (which may
// download from S3) runs INSIDE the executor, so a fetch serializes with other
// operations exactly like download-by-id always has.
type snapshotRestoreInstanceOp struct {
	src    *operations.RestoreArchiveSource
	params *operations.RestoreInstanceParams
	deps   *operations.Dependencies
	result **operations.RestoreInstanceResult
}

func (op *snapshotRestoreInstanceOp) Name() string {
	return "RestoreInstanceFromSnapshot"
}

func (op *snapshotRestoreInstanceOp) Type() operations.OpType {
	return operations.OpTypeWrite
}

func (op *snapshotRestoreInstanceOp) Execute(ctx context.Context) error {
	if !op.params.Target.IsZero() && op.src.SnapshotID == 0 && op.src.ArchivePath == "" && op.src.Remote == nil {
		id, err := operations.SelectPITRBase(op.deps, op.params.InstanceName, op.params.Target)
		if err != nil {
			return err
		}
		op.src.SnapshotID = id
	}
	archivePath, foreign, origin, err := operations.ResolveRestoreInstanceArchive(
		ctx, op.deps, op.src, op.params.BackupDir, op.params.Progress,
	)
	if err != nil {
		return err
	}
	op.params.ArchivePath = archivePath
	op.params.ForeignSource = foreign
	op.params.ExpectedSHA256 = origin.ExpectedSHA256

	result, err := operations.RestoreInstanceFromSnapshot(ctx, op.deps, op.params)
	if err != nil {
		return err
	}
	result.SnapshotID = op.src.SnapshotID
	result.ArchiveOrigin = origin
	*op.result = result
	return nil
}

// SnapshotRestoreDatabaseRequest is the body of POST /api/snapshot/restore-database.
type SnapshotRestoreDatabaseRequest struct {
	Instance string `json:"instance"`
	// FromInstance is the snapshot entry to read; empty means Instance.
	FromInstance string `json:"fromInstance,omitempty"`
	Database     string `json:"database"`
	RestoreAs    string `json:"restoreAs,omitempty"`
	SnapshotArchiveSource
}

// handleSnapshotRestoreDatabase handles POST /api/snapshot/restore-database:
// one database out of a snapshot, into a live instance, as a NEW database.
//
// Health checks are NOT paused, matching backup restore: nothing about the
// instance's container or its existing databases changes.
func (s *Server) handleSnapshotRestoreDatabase(w http.ResponseWriter, r *http.Request) {
	var req SnapshotRestoreDatabaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Instance == "" {
		s.writeError(w, http.StatusBadRequest, "instance is required")
		return
	}
	if req.Database == "" {
		s.writeError(w, http.StatusBadRequest, "database is required")
		return
	}
	src, invalid := req.resolve()
	if invalid != "" {
		s.writeError(w, http.StatusBadRequest, invalid)
		return
	}

	// An S3 fetch, an extraction, possibly a scratch cluster's recovery and a
	// dump, then a restore: all far past the 30s WriteTimeout.
	s.clearWriteDeadline(w, fmt.Sprintf("snapshot restore-database %s/%s", req.Instance, req.Database))

	var result *operations.RestoreDatabaseResult
	op := &snapshotRestoreDatabaseOp{
		src: src,
		params: &operations.RestoreDatabaseParams{
			InstanceName:   req.Instance,
			SourceInstance: req.FromInstance,
			DatabaseName:   req.Database,
			RestoreAs:      req.RestoreAs,
			MasterKeyPath:  req.MasterKeyPath,
			BackupDir:      s.backupDir,
		},
		deps:   s.opDeps,
		result: &result,
	}

	// context.Background(), not r.Context(): a restore aborted midway leaves a
	// half-restored database and a scratch cluster to clean up.
	if err := s.executor.Execute(context.Background(), op); err != nil {
		s.writeOpError(w, err)
		return
	}

	s.writeJSON(w, http.StatusOK, result)
}

// snapshotRestoreDatabaseOp resolves the archive (which may download it) and
// restores one database, both inside the executor.
type snapshotRestoreDatabaseOp struct {
	src    *operations.RestoreArchiveSource
	params *operations.RestoreDatabaseParams
	deps   *operations.Dependencies
	result **operations.RestoreDatabaseResult
}

func (op *snapshotRestoreDatabaseOp) Name() string {
	return fmt.Sprintf("RestoreDatabaseFromSnapshot[%s/%s]", op.params.InstanceName, op.params.DatabaseName)
}

func (op *snapshotRestoreDatabaseOp) Type() operations.OpType {
	return operations.OpTypeWrite
}

func (op *snapshotRestoreDatabaseOp) Execute(ctx context.Context) error {
	archivePath, _, origin, err := operations.ResolveRestoreInstanceArchive(
		ctx, op.deps, op.src, op.params.BackupDir, op.params.Progress,
	)
	if err != nil {
		return err
	}
	op.params.ArchivePath = archivePath
	op.params.ExpectedSHA256 = origin.ExpectedSHA256

	result, err := operations.RestoreDatabaseFromSnapshot(ctx, op.deps, op.params)
	if err != nil {
		return err
	}
	result.ArchiveOrigin = origin
	*op.result = result
	return nil
}

// handleSnapshotListRemote handles GET /api/snapshots/remote
//
// It reports the BUCKET's truth under the ODDK snapshot layout — including
// archives whose catalogue rows this host no longer has (another host's
// snapshots in a shared bucket, rows lost with a dead host) — which is exactly
// what `snapshot list` cannot show. Read-only, so it skips the executor like
// the catalogue list does.
func (s *Server) handleSnapshotListRemote(w http.ResponseWriter, r *http.Request) {
	settings, err := operations.GetActiveOffsiteSettingsDecrypted(s.opDeps)
	if err != nil {
		s.writeOpError(w, err)
		return
	}
	if settings == nil {
		s.writeError(w, http.StatusBadRequest,
			"offsite backup not configured; pass an explicit s3:// URI to list a bucket with your own AWS credentials")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	client, err := s3service.NewClient(ctx, settings)
	if err != nil {
		s.writeOpError(w, fmt.Errorf("create S3 client: %w", err))
		return
	}

	prefix := operations.SnapshotS3Prefix + "/"
	objects, truncated, err := operations.ListRemoteSnapshots(ctx, client, settings.Bucket, prefix)
	if err != nil {
		s.writeOpError(w, err)
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"bucket":    settings.Bucket,
		"prefix":    client.GetBucketPath() + prefix,
		"objects":   objects,
		"truncated": truncated,
	})
}

// SnapshotCronRequest is the body of POST /api/cron/snapshot.
type SnapshotCronRequest struct {
	UTCHour           int `json:"utcHour"`
	IntervalHours     int `json:"intervalHours"`
	CleanupLocalDays  int `json:"cleanupLocalDays"`
	CleanupRemoteDays int `json:"cleanupRemoteDays"`

	// Format is "physical" or "logical". Empty follows the merge rule below:
	// an existing plan keeps its format, a new plan defaults to physical.
	Format string `json:"format,omitempty"`
}

// validSnapshotIntervals are the divisors of 24.
//
// An interval that does not divide 24 goes ragged across midnight — 5 hours
// anchored at 03 fires 03,08,13,18,23 and then 03, a 4-hour gap that silently
// breaks the schedule the operator asked for. The same set is enforced by a
// CHECK in migration 017; this exists to reject it with an explanation instead
// of a constraint error.
var validSnapshotIntervals = []int{1, 2, 3, 4, 6, 8, 12, 24}

func (s *Server) handleCronSnapshotSet(w http.ResponseWriter, r *http.Request) {
	var req SnapshotCronRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.UTCHour < 0 || req.UTCHour > 23 {
		s.writeError(w, http.StatusBadRequest, "utcHour must be between 0 and 23")
		return
	}
	// Absent fields MERGE with the existing plan rather than snapping back to
	// defaults. Otherwise `setup-cron --utc-hour 4` on a plan configured to run
	// every 6 hours silently reverts it to daily — the operator asked to move
	// the anchor, not to change the frequency.
	existing, err := s.store.Snapshot.GetPlan()
	if err != nil {
		s.writeOpError(w, err)
		return
	}
	defaults := struct {
		interval, local, remote int
		format                  string
	}{24, 7, 14, operations.SnapshotFormatPhysical}
	if existing != nil {
		defaults.interval = existing.IntervalHours
		defaults.local = existing.CleanupLocalDays
		defaults.remote = existing.CleanupRemoteDays
		if existing.Format != "" {
			defaults.format = existing.Format
		}
	}
	if req.IntervalHours == 0 {
		req.IntervalHours = defaults.interval
	}
	if req.Format == "" {
		req.Format = defaults.format
	}
	format, err := operations.NormalizeSnapshotFormat(req.Format)
	if err != nil {
		s.writeOpError(w, err)
		return
	}
	if !slices.Contains(validSnapshotIntervals, req.IntervalHours) {
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf(
			"intervalHours must divide 24 evenly (one of %v); anything else drifts across midnight and would not honour the interval you asked for",
			validSnapshotIntervals,
		))
		return
	}
	if req.CleanupLocalDays == 0 {
		req.CleanupLocalDays = defaults.local
	}
	if req.CleanupRemoteDays == 0 {
		req.CleanupRemoteDays = defaults.remote
	}
	if req.CleanupLocalDays < 1 || req.CleanupRemoteDays < 1 {
		s.writeError(w, http.StatusBadRequest, "cleanup day counts must be at least 1")
		return
	}

	if err := s.store.Snapshot.SetPlan(req.UTCHour, req.IntervalHours, req.CleanupLocalDays, req.CleanupRemoteDays, format); err != nil {
		s.writeOpError(w, err)
		return
	}
	plan, err := s.store.Snapshot.GetPlan()
	if err != nil {
		s.writeOpError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, plan)
}

func (s *Server) handleCronSnapshotGet(w http.ResponseWriter, r *http.Request) {
	plan, err := s.store.Snapshot.GetPlan()
	if err != nil {
		s.writeOpError(w, err)
		return
	}
	// A missing plan is an ordinary state, not a 404: the client asks in order
	// to render "not configured".
	s.writeJSON(w, http.StatusOK, map[string]any{"plan": plan})
}

// handleCronSnapshotPause serves POST /api/cron/snapshot/pause and .../resume.
//
// Separate from the SET endpoint on purpose: adjusting a schedule's hour must
// not silently resume it. A host restored from another deployment's snapshot
// shares that deployment's offsite bucket, and resuming has to be a deliberate
// act, not a side effect of editing an unrelated field.
func (s *Server) handleCronSnapshotPause(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	// An empty body is fine — the reason is optional.
	_ = json.NewDecoder(r.Body).Decode(&req)
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "paused by an operator"
	}
	if err := s.store.Snapshot.PausePlan(reason); err != nil {
		if errors.Is(err, snapshotstore.ErrNoSnapshotPlan) {
			s.writeError(w, http.StatusNotFound, "no snapshot schedule is configured")
			return
		}
		s.writeOpError(w, err)
		return
	}
	s.respondWithSnapshotPlan(w)
}

func (s *Server) handleCronSnapshotResume(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Snapshot.ResumePlan(); err != nil {
		if errors.Is(err, snapshotstore.ErrNoSnapshotPlan) {
			s.writeError(w, http.StatusNotFound, "no snapshot schedule is configured")
			return
		}
		s.writeOpError(w, err)
		return
	}
	s.respondWithSnapshotPlan(w)
}

func (s *Server) respondWithSnapshotPlan(w http.ResponseWriter) {
	plan, err := s.store.Snapshot.GetPlan()
	if err != nil {
		s.writeOpError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"plan": plan})
}

func (s *Server) handleCronSnapshotDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Snapshot.DeletePlan(); err != nil {
		s.writeOpError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSnapshotList(w http.ResponseWriter, r *http.Request) {
	records, err := s.store.Snapshot.List()
	if err != nil {
		s.writeOpError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, records)
}

func (s *Server) handleSnapshotUpload(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id <= 0 {
		s.writeError(w, http.StatusBadRequest, "invalid snapshot id")
		return
	}

	// A whole-deployment archive can take far longer than the 30s WriteTimeout
	// to push to S3 — the per-instance upload handler's failure to do this is a
	// known wart, not a precedent to copy.
	s.clearWriteDeadline(w, fmt.Sprintf("snapshot upload %d", id))

	var result *operations.UploadSnapshotResult
	op := &snapshotUploadOp{deps: s.opDeps, id: id, result: &result}
	if err := s.executor.Execute(context.Background(), op); err != nil {
		s.writeOpError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, result)
}

// handleSnapshotDownload handles POST /api/snapshot/{id}/download
//
// The counterpart to upload. Without it an offsite snapshot is write-only: local
// retention removes the local copy and the primary DR artifact can no longer be
// obtained through ODDK.
func (s *Server) handleSnapshotDownload(w http.ResponseWriter, r *http.Request) {
	id, ok := s.snapshotIDParam(w, r)
	if !ok {
		return
	}
	s.clearWriteDeadline(w, fmt.Sprintf("snapshot download %d", id))

	var result *operations.DownloadSnapshotResult
	op := &snapshotFuncOp{
		name: "DownloadSnapshot",
		run: func(ctx context.Context) error {
			res, err := operations.DownloadSnapshot(ctx, s.opDeps, id, s.backupDir)
			if err != nil {
				return err
			}
			result = res
			return nil
		},
	}
	if err := s.executor.Execute(context.Background(), op); err != nil {
		s.writeOpError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, result)
}

// handleSnapshotVerify handles POST /api/snapshot/{id}/verify[?deep=true]
//
// A read: it writes nothing, so it does not queue behind a running snapshot.
// It reads a whole archive (and with deep, downloads one), so the write
// deadline is cleared all the same. A client that goes away cancels only the
// S3 half; the local read runs to the end.
func (s *Server) handleSnapshotVerify(w http.ResponseWriter, r *http.Request) {
	id, ok := s.snapshotIDParam(w, r)
	if !ok {
		return
	}
	deep := r.URL.Query().Get("deep") == "true"
	s.clearWriteDeadline(w, fmt.Sprintf("snapshot verify %d", id))

	var result *operations.VerifySnapshotResult
	op := &snapshotFuncOp{
		name: "VerifySnapshot",
		read: true,
		run: func(ctx context.Context) error {
			res, err := operations.VerifySnapshot(ctx, s.opDeps, id, deep)
			if err != nil {
				return err
			}
			result = res
			return nil
		},
	}
	if err := s.executor.ExecuteRead(r.Context(), op); err != nil {
		s.writeOpError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, result)
}

// handleSnapshotRemoveLocal handles DELETE /api/snapshot/{id}/local
func (s *Server) handleSnapshotRemoveLocal(w http.ResponseWriter, r *http.Request) {
	id, ok := s.snapshotIDParam(w, r)
	if !ok {
		return
	}
	op := &snapshotFuncOp{
		name: "RemoveSnapshotLocal",
		run:  func(ctx context.Context) error { return operations.RemoveSnapshotLocal(ctx, s.opDeps, id) },
	}
	if err := s.executor.Execute(context.Background(), op); err != nil {
		s.writeOpError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleSnapshotRemoveRemote handles DELETE /api/snapshot/{id}/remote
func (s *Server) handleSnapshotRemoveRemote(w http.ResponseWriter, r *http.Request) {
	id, ok := s.snapshotIDParam(w, r)
	if !ok {
		return
	}
	op := &snapshotFuncOp{
		name: "RemoveSnapshotRemote",
		run:  func(ctx context.Context) error { return operations.RemoveSnapshotRemote(ctx, s.opDeps, id) },
	}
	// One S3 DeleteObject is short in the normal case, but it is a network
	// call with no bound of its own; a stall must not surface as a bare EOF
	// while the daemon completes the removal behind it.
	s.clearWriteDeadline(w, "snapshot remove-remote")

	if err := s.executor.Execute(context.Background(), op); err != nil {
		s.writeOpError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) snapshotIDParam(w http.ResponseWriter, r *http.Request) (int, bool) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id <= 0 {
		s.writeError(w, http.StatusBadRequest, "invalid snapshot id")
		return 0, false
	}
	return id, true
}

// snapshotFuncOp adapts a plain function to the Operation interface, for the
// short snapshot operations that do not need their own type. It is a write
// unless read is set (OpTypeRead is OpType's zero value, so a type field
// would default the wrong way).
type snapshotFuncOp struct {
	name string
	read bool
	run  func(ctx context.Context) error
}

func (op *snapshotFuncOp) Name() string { return op.name }
func (op *snapshotFuncOp) Type() operations.OpType {
	if op.read {
		return operations.OpTypeRead
	}
	return operations.OpTypeWrite
}
func (op *snapshotFuncOp) Execute(ctx context.Context) error { return op.run(ctx) }

type snapshotUploadOp struct {
	deps   *operations.Dependencies
	id     int
	result **operations.UploadSnapshotResult
}

func (op *snapshotUploadOp) Name() string { return "UploadSnapshot" }

func (op *snapshotUploadOp) Type() operations.OpType { return operations.OpTypeWrite }

func (op *snapshotUploadOp) Execute(ctx context.Context) error {
	result, err := operations.UploadSnapshot(ctx, op.deps, op.id)
	if err != nil {
		return err
	}
	*op.result = result
	return nil
}
