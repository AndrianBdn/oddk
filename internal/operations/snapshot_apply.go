package operations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"

	"github.com/andrianbdn/oddk/internal/compression"
	"github.com/andrianbdn/oddk/internal/crypto"
	"github.com/andrianbdn/oddk/internal/docker"
	"github.com/andrianbdn/oddk/internal/operr"
	"github.com/andrianbdn/oddk/internal/rfc3339time"
	"github.com/andrianbdn/oddk/internal/store"
	"github.com/andrianbdn/oddk/internal/store/instances"
	notificationstore "github.com/andrianbdn/oddk/internal/store/notifications"
	"github.com/andrianbdn/oddk/internal/store/parameters"
	snapshotstore "github.com/andrianbdn/oddk/internal/store/snapshot"
	"github.com/andrianbdn/oddk/internal/util"
	"github.com/andrianbdn/oddk/internal/version"
)

// SnapshotApplyParams configures a whole-deployment restore.
type SnapshotApplyParams struct {
	ArchivePath   string
	MasterKeyPath string
	DataDir       string
	BackupDir     string
	DaemonPort    int
	Docker        *docker.Client

	// NoPauseSchedules skips the automatic pause of every restored schedule.
	//
	// The pause exists because the restored oddk.db carries the SOURCE host's
	// offsite settings alongside its schedules, so an unpaused restore uploads
	// into — and runs RETENTION against — a bucket the source may still be
	// using. Apply cannot tell a rehearsal from a real failover, so it fails
	// safe by default.
	//
	// This flag is the operator asserting the one fact apply cannot check: that
	// no other host is writing to that bucket. It is for the genuine
	// disaster-recovery case, where the source is gone and the replacement must
	// start protecting itself immediately rather than waiting for somebody to
	// notice a paused schedule. Set it when the source is dead; leave it alone
	// for a rehearsal or a staged migration.
	NoPauseSchedules bool

	// Progress receives human-readable status lines during preflight (nil
	// discards them).
	Progress io.Writer

	// PullProgress receives raw Docker pull frames, for a caller that wants to
	// render layer progress. nil discards them; an image pull on a DR host can
	// take minutes, so a CLI should supply one.
	PullProgress io.Writer
}

// PreflightCheck is one line of the pre-apply report. Every check runs before
// anything on the host is modified.
type PreflightCheck struct {
	Label  string
	OK     bool
	Detail string
}

// SnapshotApplyPlan is the validated result of preflight — everything the
// destructive phase needs, resolved while the host is still untouched.
type SnapshotApplyPlan struct {
	Manifest     *SnapshotManifest
	ExtractedDir string
	MasterKey    []byte
	Instances    []*InstanceMeta
	Checks       []PreflightCheck

	// archives opens the snapshot (and is the restored deployment's
	// compressor): built from MasterKey once, in preflight.
	archives *compression.Compressor

	// LogicalInputs holds, per logically captured instance, what its dumps
	// declare (databases.json, the roles in globals.sql). Read in preflight so
	// a truncated logical archive is refused before oddk.db and master.key are
	// replaced, and carried into the rebuild so it is read exactly once.
	LogicalInputs map[string]*logicalRestoreInputs

	// Recheck the target key under the data-dir lock after confirmation.
	existingKey os.FileInfo

	// PulledImages lists images preflight fetched onto this host. Recorded so
	// the summary can be honest that preflight was not purely read-only.
	PulledImages []string

	// Resized lists the instances whose recorded size preflight fitted to this
	// host. Instances already carries the fitted sizes; the destructive phase
	// writes them into the restored oddk.db.
	Resized []ResizedInstance

	params *SnapshotApplyParams
}

// Cleanup removes the extracted staging tree. Safe to call more than once.
func (p *SnapshotApplyPlan) Cleanup() {
	if p != nil && p.ExtractedDir != "" {
		_ = os.RemoveAll(p.ExtractedDir)
	}
}

// SnapshotApplyResult reports what was rebuilt.
type SnapshotApplyResult struct {
	Restored       []string // instances rebuilt with their data
	ConfigOnly     []string // instances whose snapshot held no data
	ReplacedKeyAs  string
	ReplacedDBAs   string
	TokensReplaced bool

	// Backup catalogue reconciliation. BackupsDangling counts records left with
	// neither a local nor a remote copy — the daemon's startup sweep will drop
	// those, so the operator is told rather than finding history gone.
	BackupsRepointed    int
	BackupsLocalCleared int
	BackupsDangling     int

	// Snapshot catalogue reconciliation, same shape and same reason: the
	// restored rows carry the source host's paths.
	SnapshotsRepointed    int
	SnapshotsLocalCleared int
	SnapshotsDangling     int

	// Schedules suspended by this apply. The restored oddk.db carries the SOURCE
	// host's schedule AND its offsite settings, so an unpaused restore starts
	// writing into — and running RETENTION against — a bucket the source may
	// still be using. SnapshotCronPaused is false when the archive carried no
	// snapshot schedule at all.
	SnapshotCronPaused bool
	BackupCronsPaused  int

	// SchedulesLeftRunning records that --no-pause-schedules suppressed the
	// pause, so the CLI can warn about the bucket collision the operator has
	// just taken responsibility for instead of the paused schedules they do not
	// have.
	SchedulesLeftRunning bool
}

// PreflightSnapshotApply validates that this snapshot can be applied to this
// host and prepares everything the destructive phase needs. It modifies
// nothing. On success the caller owns plan.ExtractedDir and must Cleanup().
//
// Checks run cheapest-first so an obvious refusal (wrong version, running
// daemon, non-empty deployment) costs a second rather than the time to
// decompress the whole archive.
func PreflightSnapshotApply(ctx context.Context, params *SnapshotApplyParams) (*SnapshotApplyPlan, error) {
	plan := &SnapshotApplyPlan{params: params}
	fail := func(label, detail string, err error) (*SnapshotApplyPlan, error) {
		plan.Checks = append(plan.Checks, PreflightCheck{Label: label, OK: false, Detail: detail})
		plan.Cleanup()
		return plan, appendNoChanges(err)
	}
	pass := func(label, detail string) {
		plan.Checks = append(plan.Checks, PreflightCheck{Label: label, OK: true, Detail: detail})
	}

	// 1. The master key, then version compatibility. The manifest is the
	//    archive's first member, so this costs kilobytes rather than the whole
	//    archive — but it is inside the encryption, so the key comes first, and
	//    a wrong key is refused here, naming the key the archive needs.
	const keyCheck = "Master key opens the snapshot"
	compressor, masterKey, err := ArchiveCompressorFromKeyFile(params.MasterKeyPath)
	if err != nil {
		return fail(keyCheck, "", err)
	}
	plan.MasterKey = masterKey
	plan.archives = compressor
	manifest, err := ReadSnapshotManifestFromArchive(compressor, params.ArchivePath)
	if errors.Is(err, compression.ErrNotDecryptable) {
		return fail(keyCheck, "", err)
	}
	if err != nil {
		return fail("Snapshot is readable", "", fmt.Errorf("cannot read snapshot manifest: %w", err))
	}
	if encrypted, _ := compression.IsEncrypted(params.ArchivePath); encrypted {
		pass(keyCheck, "key "+crypto.KeyID(masterKey))
	}
	plan.Manifest = manifest

	if manifest.FormatVersion > SnapshotFormatVersion {
		return fail("Snapshot format is supported",
			fmt.Sprintf("archive format v%d, this binary understands v%d", manifest.FormatVersion, SnapshotFormatVersion),
			operr.Invalidf("snapshot uses archive format v%d but this ODDK understands only v%d; upgrade ODDK",
				manifest.FormatVersion, SnapshotFormatVersion))
	}
	if newer, cmpOK := isVersionNewer(manifest.OddkVersion, version.Version); cmpOK && newer {
		return fail("Snapshot version is supported",
			fmt.Sprintf("created by oddk %s, this binary is %s", manifest.OddkVersion, version.Version),
			operr.Invalidf("snapshot was created by oddk %s but this binary is %s; upgrade ODDK to %s or later",
				manifest.OddkVersion, version.Version, manifest.OddkVersion))
	}
	pass("Snapshot version is supported",
		fmt.Sprintf("snapshot %s (this binary: %s)", manifest.OddkVersion, version.Version))

	// 1b. A physical data directory is only supported on the platform that
	//     wrote it. Refusing here — from the manifest alone — beats a cluster
	//     that starts and then corrupts subtly. Logical archives restore on any
	//     architecture; --logical is the documented cross-arch path.
	if err := checkSnapshotArch(manifest); err != nil {
		return fail("Snapshot architecture matches this host",
			fmt.Sprintf("snapshot: %s, this host: %s", manifest.SourceArch, runtime.GOARCH), err)
	}
	if manifestHasPhysicalData(manifest) {
		pass("Snapshot architecture matches this host", runtime.GOARCH)
	}

	// 2. The daemon must not be running: it and this command would both write
	//    oddk.db and drive Docker.
	if daemonIsListening(params.DaemonPort) {
		return fail("Daemon is not running", fmt.Sprintf("something is listening on 127.0.0.1:%d", params.DaemonPort),
			operr.Conflictf("the ODDK daemon appears to be running on 127.0.0.1:%d; stop it first (systemctl stop oddk)", params.DaemonPort))
	}
	pass("Daemon is not running", "")

	// 3. The target deployment must be empty. Applying installs the snapshot's
	//    master.key, which would leave any pre-existing instance's stored
	//    password undecryptable.
	existing, err := existingInstanceNames(params.DataDir)
	if err != nil {
		return fail("Target deployment is empty", "", err)
	}
	if len(existing) > 0 {
		return fail("Target deployment is empty", fmt.Sprintf("%d instance(s): %s", len(existing), strings.Join(existing, ", ")),
			operr.Conflictf("snapshot apply replaces oddk.db and master.key wholesale, which would leave the existing instances (%s) with undecryptable stored passwords. Destroy them first ('oddk instance destroy <name> --force' with the daemon running), or apply to a fresh host. If a previous apply failed part-way and these instances have no containers, remove %s and retry",
				strings.Join(existing, ", "), filepath.Join(params.DataDir, "oddk.db")))
	}
	keyPath := filepath.Join(params.DataDir, "master.key")
	if info, statErr := os.Lstat(keyPath); statErr == nil {
		plan.existingKey = info
		pass("Target deployment is empty", "existing master.key will be replaced")
	} else if os.IsNotExist(statErr) {
		pass("Target deployment is empty", "")
	} else {
		return fail("Target deployment is empty", "", fmt.Errorf("inspect target master.key: %w", statErr))
	}

	// 4. Every image the rebuild needs must be present, pulled now if not.
	//    This runs BEFORE extraction because the manifest already names the
	//    images: a fresh DR host has an empty image cache (the installer never
	//    pulls), and discovering that inside the destructive phase would abort
	//    an apply that has already replaced oddk.db and master.key.
	pulled, err := ensureSnapshotImages(ctx, params, manifest)
	if err != nil {
		return fail("Instance images are available", "", err)
	}
	plan.PulledImages = pulled
	pass("Instance images are available", imageSummary(manifest, pulled))

	// 4b. Each physical entry's image must still serve the recorded major —
	//     a moving tag that drifted majors would produce clusters PostgreSQL
	//     refuses to start, discovered only after the destructive phase.
	if manifestHasPhysicalData(manifest) {
		for _, entry := range manifest.Instances {
			if err := checkPhysicalImageMajor(params.Docker, entry); err != nil {
				return fail("Images match the recorded PostgreSQL majors", "", err)
			}
		}
		pass("Images match the recorded PostgreSQL majors", "")
	}

	// 5. Extract. Everything above was cheap; this is where real work starts,
	//    but it still only writes into a staging directory.
	//
	//    Staged under BackupDir, not DataDir, so the daemon's startup sweep
	//    reclaims it if this process is killed — staleBackupArtifactPrefixes
	//    already covers the ".snapshot-" prefix, and it only scans BackupDir.
	extractedDir, err := os.MkdirTemp(params.BackupDir, SnapshotStagingPrefix+"apply-*")
	if err != nil {
		return fail("Snapshot extracted", "", fmt.Errorf("create staging dir: %w", err))
	}
	plan.ExtractedDir = extractedDir
	if err := compressor.ExtractTarZstd(ctx, params.ArchivePath, extractedDir); err != nil {
		return fail("Snapshot extracted", "", fmt.Errorf("extract snapshot: %w", err))
	}
	snapshotDB := filepath.Join(extractedDir, snapshotStoreFile)
	if _, err := os.Stat(snapshotDB); err != nil {
		return fail("Snapshot extracted", "", fmt.Errorf("snapshot archive has no %s: %w", snapshotStoreFile, err))
	}
	pass("Snapshot extracted", "")

	// 6. The master key must decrypt the snapshot's stored credentials.
	//    Without it, apply would build clusters whose postgres password cannot
	//    be recovered (globals.sql carries only the hash). Step 1 proves the key
	//    only for an encrypted archive; a plaintext one (ODDK <= 0.1.93) is
	//    proved here.
	if err := verifyMasterKeyAgainstSnapshot(snapshotDB, masterKey); err != nil {
		return fail("Master key decrypts instance credentials", "", err)
	}
	pass("Master key decrypts instance credentials", "")

	// 7. Load each instance's configuration from the archive, and prove every
	//    physical entry actually carries its base tar — a truncated archive
	//    must be a refusal here, not a failure after oddk.db was replaced.
	instances, err := loadSnapshotInstances(extractedDir, manifest)
	if err != nil {
		return fail("Instance configuration is readable", "", err)
	}
	plan.LogicalInputs = make(map[string]*logicalRestoreInputs)
	for _, entry := range manifest.Instances {
		if !entry.HasData {
			continue
		}
		instanceDir := filepath.Join(extractedDir, snapshotInstancesDir, entry.Name)
		if entryFormat(entry) == SnapshotFormatPhysical {
			if err := verifyPhysicalStaging(instanceDir, entry.Name); err != nil {
				return fail("Instance configuration is readable", "", err)
			}
			continue
		}
		// Logical entries prove the same thing through their dumps' metadata.
		// It used to be read after the master key had been replaced, which
		// turned a truncated archive into an apply that could not be retried.
		inputs, err := readLogicalRestoreInputs(instanceDir, entry.Name)
		if err != nil {
			return fail("Instance configuration is readable", "", err)
		}
		plan.LogicalInputs[entry.Name] = inputs
	}
	plan.Instances = instances

	// 8. This host must be able to run the instances. The sizes are not just
	//    cgroup limits: RAMMB drives shared_buffers and shm_size. A recorded
	//    size larger than this host is fitted down rather than refused (an
	//    instance keeps its size when its host shrinks), and the restored
	//    oddk.db records the fitted size. What cannot be fitted is a parameter
	//    group that sets memory explicitly, so each one is checked against the
	//    fitted RAM here rather than at container create, after the
	//    destructive phase. A group the archive did not inline (it was
	//    unreadable at capture) is only known at rebuild time, where
	//    CreateContainer checks it.
	const sizeCheck = "Host can run the recorded instance sizes"
	resized, err := fitToHost(instances)
	if err != nil {
		return fail(sizeCheck, "", err)
	}
	plan.Resized = resized
	for _, meta := range instances {
		entry, _ := snapshotEntry(manifest, meta.Name)
		if !entry.HasData || meta.ParameterGroupDefinition == nil {
			continue
		}
		if err := checkParameterGroupFits(meta, meta.ParameterGroupDefinition); err != nil {
			return fail(sizeCheck, "", err)
		}
	}
	if len(resized) > 0 {
		pass(sizeCheck, resizedSummary(resized))
	} else {
		pass(sizeCheck, resourceSummary(instances))
	}

	// 9. Every LOGICALLY captured database must use a locale provider this
	//    restore can reproduce — buildCreateDatabaseSQL only reproduces libc
	//    locales. Physical entries are exempt on purpose: no CREATE DATABASE is
	//    ever issued for them, the collation state arrives byte-for-byte inside
	//    the cluster (and the same-image pull above pins the libc it was built
	//    against), so ICU/builtin databases restore fine physically.
	if err := checkLocaleProviders(extractedDir, logicalInstanceMetas(manifest, instances)); err != nil {
		return fail("Database locales can be reproduced", "", err)
	}
	pass("Database locales can be reproduced", "")

	// 10. Ports must be free.
	if err := checkPortsAvailable(instances); err != nil {
		return fail("Instance ports are available", "", err)
	}
	pass("Instance ports are available", portList(instances))

	return plan, nil
}

// noChangesSuffix closes every preflight refusal. Preflight may pull Docker
// images (additive and reversible), so the promise is specifically about
// ODDK's own state rather than the host in general.
const noChangesSuffix = "No ODDK state on this host was modified."

// noChangesError is a preflight refusal carrying the promise. It wraps the
// refusal so operr markers still classify it, and appendNoChanges recognises it
// by type rather than by searching the message.
type noChangesError struct{ err error }

func (e *noChangesError) Error() string { return e.err.Error() + ". " + noChangesSuffix }
func (e *noChangesError) Unwrap() error { return e.err }

// appendNoChanges guarantees the promise appears on EVERY refusal path rather
// than only the ones someone remembered to write it into.
func appendNoChanges(err error) error {
	if err == nil {
		return nil
	}
	if _, already := errors.AsType[*noChangesError](err); already {
		return err
	}
	return &noChangesError{err: err}
}

// ReadSnapshotManifestFromArchive streams the archive only as far as its
// manifest, which MakeSnapshot writes first precisely so this is cheap. The
// manifest is inside the encryption, so c must hold the archive's key.
func ReadSnapshotManifestFromArchive(c *compression.Compressor, archivePath string) (*SnapshotManifest, error) {
	// Bounded: a manifest is kilobytes; anything larger is not one.
	data, err := c.ReadMember(archivePath, snapshotManifestFile, 8<<20)
	if errors.Is(err, compression.ErrMemberNotFound) {
		return nil, fmt.Errorf("%s not found in archive (is this an ODDK snapshot?)", snapshotManifestFile)
	}
	if err != nil {
		return nil, err
	}
	var manifest SnapshotManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("parse %s: %w", snapshotManifestFile, err)
	}
	return &manifest, nil
}

// isVersionNewer reports whether semantic version a is newer than b. The bool
// is false when either side cannot be parsed, in which case callers skip the
// check rather than refuse on a version string they do not understand.
func isVersionNewer(a, b string) (newer, ok bool) {
	pa, okA := parseSemver(a)
	pb, okB := parseSemver(b)
	if !okA || !okB {
		return false, false
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] > pb[i], true
		}
	}
	return false, true
}

func parseSemver(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.SplitN(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".", 3)
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		// Tolerate a pre-release/build suffix on the patch component.
		if idx := strings.IndexAny(p, "-+"); idx >= 0 {
			p = p[:idx]
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// daemonIsListening reports whether anything answers on the daemon's port.
func daemonIsListening(port int) bool {
	if port == 0 {
		return false
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// existingInstanceNames returns the instances already configured on this host.
//
// It deliberately does NOT use store.NewStore, which is a writing constructor:
// it runs migrations, seeds the default parameter group and KV defaults, and
// takes the app_migrations_lock. Preflight promises it changes nothing, and a
// process killed inside that lock window would leave the lock row behind and
// prevent the daemon from ever starting. A bare read-only query keeps the
// promise true.
func existingInstanceNames(dataDir string) ([]string, error) {
	dbPath := filepath.Join(dataDir, "oddk.db")
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil, nil // fresh host, nothing configured
	}

	db, err := sqlx.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		return nil, fmt.Errorf("open existing store read-only: %w", err)
	}
	defer func() { _ = db.Close() }()

	var names []string
	if err := db.Select(&names, `SELECT name FROM rdbms_instances ORDER BY name`); err != nil {
		// A database with no rdbms_instances table is not a usable ODDK store;
		// treat it as an empty deployment rather than blocking recovery on it.
		// Matched on the text because SQLite reports it as the generic
		// SQLITE_ERROR (code 1) — there is no specific code to test.
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, fmt.Errorf("list existing instances: %w", err)
	}
	return names, nil
}

// verifyMasterKeyAgainstSnapshot proves the supplied key belongs to this
// snapshot by decrypting a stored credential with it.
//
// This is the check that makes the key genuinely required: applying without
// the right key would create clusters with a fresh random postgres password,
// then globals.sql would overwrite the postgres role with the source's hash —
// leaving an instance ODDK can never connect to again.
func verifyMasterKeyAgainstSnapshot(snapshotDBPath string, masterKey []byte) error {
	st, err := store.NewStore(snapshotDBPath, filepath.Dir(snapshotDBPath), masterKey)
	if err != nil {
		return fmt.Errorf("open snapshot store: %w", err)
	}
	defer func() { _ = st.Sqlx.Close() }()

	list, err := st.Instances.List()
	if err != nil {
		return fmt.Errorf("read snapshot instances: %w", err)
	}
	for i := range list {
		if list[i].Password == "" {
			continue
		}
		if _, err := crypto.DecryptPassword(list[i].Password, masterKey); err != nil {
			return operr.Invalidf("master key mismatch: this key cannot decrypt the snapshot's stored credentials. Applying it would create clusters whose postgres password ODDK cannot recover. Nothing was modified")
		}
		return nil
	}

	// No instance carries a credential (an empty deployment). Since 0.1.80 the
	// notification configs are encrypted with the same key, so they are the
	// second thing this key can be proved against — and they matter: an empty
	// deployment can still have channels configured, and installing a key that
	// cannot read them would leave the restored host unable to notify anyone,
	// discovered only when something needed reporting. List() fails on the
	// first row it cannot open; a nil error means either every config decrypted
	// or there were none, and both are fine.
	if _, err := st.Notifications.List(); err != nil {
		if errors.Is(err, notificationstore.ErrConfigUndecryptable) {
			return operr.Invalidf("master key mismatch: this key cannot decrypt the snapshot's stored notification credentials. Nothing was modified")
		}
		return fmt.Errorf("read snapshot notifications: %w", err)
	}
	return nil
}

// loadSnapshotInstances reads instance.json for every instance the manifest
// lists, so the destructive phase never has to discover a missing file.
func loadSnapshotInstances(extractedDir string, manifest *SnapshotManifest) ([]*InstanceMeta, error) {
	out := make([]*InstanceMeta, 0, len(manifest.Instances))
	for _, entry := range manifest.Instances {
		dir := filepath.Join(extractedDir, snapshotInstancesDir, entry.Name)
		meta, found, err := readInstanceMetadata(dir)
		if err != nil {
			return nil, fmt.Errorf("instance %s: %w", entry.Name, err)
		}
		if !found {
			return nil, fmt.Errorf("snapshot lists instance %s but the archive has no %s for it",
				entry.Name, instanceMetadataFile)
		}
		out = append(out, meta)
	}
	return out, nil
}

// checkPortsAvailable refuses if two instances collide, or if something on this
// host already answers on an instance's port.
func checkPortsAvailable(instances []*InstanceMeta) error {
	seen := make(map[int]string, len(instances))
	for _, meta := range instances {
		if other, dup := seen[meta.Port]; dup {
			return operr.Invalidf("snapshot is inconsistent: instances %s and %s both use port %d. Nothing was modified",
				other, meta.Name, meta.Port)
		}
		seen[meta.Port] = meta.Name

		if hostPortAnswers(meta.Port) {
			return operr.Conflictf("instance %q needs port %d but something already answers on %s:%d; free it, or destroy whatever holds it. Nothing was modified",
				meta.Name, meta.Port, util.GatewayIP, meta.Port)
		}
	}
	return nil
}

func portList(instances []*InstanceMeta) string {
	parts := make([]string, 0, len(instances))
	for _, meta := range instances {
		parts = append(parts, strconv.Itoa(meta.Port))
	}
	return strings.Join(parts, ", ")
}

// ExecuteSnapshotApply performs the destructive phase: it installs the
// snapshot's oddk.db and master.key over this host's, then rebuilds every
// instance that carries data.
//
// Everything before this point was read-only. Call it only with a plan from a
// successful PreflightSnapshotApply, and only after the operator has confirmed.
//
// The daemon check is repeated here, not merely inherited from preflight: the
// systemd unit sets Restart=always, so a daemon killed rather than stopped can
// return within seconds — potentially between preflight and now.
func ExecuteSnapshotApply(ctx context.Context, plan *SnapshotApplyPlan, progress io.Writer) (*SnapshotApplyResult, error) {
	params := plan.params
	if daemonIsListening(params.DaemonPort) {
		return nil, operr.Conflictf("the ODDK daemon started while preflight was running; stop it (systemctl stop oddk) and retry. %s", noChangesSuffix)
	}

	// Hold the data-dir lock for the whole destructive phase. The port probe
	// above is a point-in-time check and cannot stop a daemon that starts a
	// moment later (Restart=always brings a killed one back in 5s); the daemon
	// takes this same lock at startup, so while it is held it cannot come up
	// and race us — driving Docker, sweeping our helper containers, and writing
	// the oddk.db we are replacing.
	lock, err := store.AcquireDataDirLock(params.DataDir)
	if err != nil {
		return nil, operr.Conflictf("%v. %s", err, noChangesSuffix)
	}
	defer lock.Release()

	// Preflight can take hours, followed by an interactive confirmation. A
	// daemon or another apply may have come and gone before we took the lock.
	existing, err := existingInstanceNames(params.DataDir)
	if err != nil {
		return nil, appendNoChanges(err)
	}
	if len(existing) != 0 {
		return nil, appendNoChanges(operr.Conflictf("target is no longer empty (instances: %s); run preflight again", strings.Join(existing, ", ")))
	}
	keyPath := filepath.Join(params.DataDir, "master.key")
	keyInfo, err := os.Lstat(keyPath)
	if err != nil && !os.IsNotExist(err) {
		return nil, appendNoChanges(fmt.Errorf("inspect target master.key: %w", err))
	}
	if (keyInfo == nil) != (plan.existingKey == nil) || (keyInfo != nil && !os.SameFile(keyInfo, plan.existingKey)) {
		return nil, appendNoChanges(operr.Conflictf("target master.key changed during preflight; run preflight again"))
	}

	// A crash or a catalogue error after installation must never leave a
	// rehearsal host with the source's live schedules and offsite credentials.
	result := &SnapshotApplyResult{}
	// NewStore creates a missing database. Refuse if the staging area was
	// swept while we waited for confirmation, even on an explicit failover.
	stagedDB := filepath.Join(plan.ExtractedDir, snapshotStoreFile)
	if _, err := os.Stat(stagedDB); err != nil {
		return nil, appendNoChanges(fmt.Errorf("inspect staged oddk.db: %w", err))
	}
	if err := prepareStagedSchedules(stagedDB, plan.MasterKey, result, params.NoPauseSchedules); err != nil {
		return nil, appendNoChanges(err)
	}
	stamp := time.Now().UTC().Format("20060102150405")

	// 1. Install master.key, displacing any generated one. The old key is
	//    renamed rather than deleted: the empty-deployment guard means it
	//    protects nothing, but destroying key material silently is not a habit
	//    worth having.
	if keyInfo != nil {
		replaced := keyPath + ".replaced-" + stamp
		if err := os.Rename(keyPath, replaced); err != nil {
			return nil, fmt.Errorf("set aside existing master.key: %w", err)
		}
		result.ReplacedKeyAs = replaced
	}
	if err := crypto.WriteKeyFile(keyPath, plan.MasterKey); err != nil {
		return nil, err
	}
	emitLine(progress, "  ✓ master.key installed%s", suffixIf(result.ReplacedKeyAs, " (previous key saved as %s)", filepath.Base(result.ReplacedKeyAs)))

	// 2. Install oddk.db. Any pre-existing one belongs to an empty deployment
	//    (preflight proved it), but it holds the token the operator just minted
	//    to verify the install, so keep it rather than drop it.
	dbPath := filepath.Join(params.DataDir, "oddk.db")
	if _, err := os.Stat(dbPath); err == nil {
		replaced := dbPath + ".replaced-" + stamp
		if err := os.Rename(dbPath, replaced); err != nil {
			return nil, fmt.Errorf("set aside existing oddk.db: %w", err)
		}
		result.ReplacedDBAs = replaced
		result.TokensReplaced = true
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("inspect existing oddk.db: %w", err)
	}
	// Never let stale sidecars replay over the prepared database, including
	// after an interrupted earlier apply left only the sidecars behind.
	for _, sidecar := range []string{"-wal", "-shm"} {
		if err := os.Remove(dbPath + sidecar); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("remove stale oddk.db%s: %w", sidecar, err)
		}
	}
	if err := copyFile(stagedDB, dbPath, 0o600); err != nil {
		return nil, fmt.Errorf("install oddk.db: %w", err)
	}
	emitLine(progress, "  ✓ oddk.db installed (%d instances)", len(plan.Manifest.Instances))

	// 3. Reopen the freshly installed store. Migrations run here, which is what
	//    lets an older snapshot land on a newer binary.
	st, err := store.NewStore(dbPath, params.DataDir, plan.MasterKey)
	if err != nil {
		return nil, fmt.Errorf("open restored store: %w", err)
	}
	defer func() { _ = st.Sqlx.Close() }()

	deps := &Dependencies{
		Store:     st,
		Docker:    params.Docker,
		MasterKey: plan.MasterKey,
		Archives:  plan.archives,
		DataDir:   params.DataDir,
		BackupDir: params.BackupDir,
	}

	// 3b. Reconcile the restored backup catalogue against this host's backup
	//     directory. The rows carry the SOURCE host's paths and the archive
	//     carries no backup files, so without this the first ListAllBackups —
	//     run by daemon startup AND by 'oddk checklist', the two things this
	//     command tells the operator to do next — would hard-delete every
	//     local-only record and silently destroy the backup history.
	repointed, cleared, dangling, err := st.Backup.ReconcileLocalLocations(params.BackupDir)
	if err != nil {
		return nil, fmt.Errorf("reconcile backup history: %w", err)
	}
	result.BackupsRepointed = repointed
	result.BackupsLocalCleared = cleared
	result.BackupsDangling = dangling
	if repointed > 0 || cleared > 0 {
		emitLine(progress, "  ✓ Backup catalogue reconciled (%d re-pointed to this host, %d local copies not present here)",
			repointed, cleared)
	}

	// 3c. The SNAPSHOT catalogue needs the same treatment, for the same reason:
	//     its rows carry the source host's paths and this archive contains no
	//     other snapshots. Skipping it would leave 'oddk snapshot list' claiming
	//     local copies that were never on this machine, and retention operating
	//     on paths that do not exist here.
	snapRepointed, snapCleared, snapDangling, err := st.Snapshot.ReconcileLocalLocations(params.BackupDir)
	if err != nil {
		return nil, fmt.Errorf("reconcile snapshot history: %w", err)
	}
	result.SnapshotsRepointed = snapRepointed
	result.SnapshotsLocalCleared = snapCleared
	result.SnapshotsDangling = snapDangling
	if snapRepointed > 0 || snapCleared > 0 {
		emitLine(progress, "  ✓ Snapshot catalogue reconciled (%d re-pointed to this host, %d local copies not present here)",
			snapRepointed, snapCleared)
	}

	// 3d. Report the schedules installed with the staged database.
	switch {
	case params.NoPauseSchedules:
		snapshotActive, backupsActive, countErr := countActiveRestoredSchedules(st)
		if countErr != nil {
			return nil, countErr
		}
		result.SchedulesLeftRunning = snapshotActive || backupsActive > 0
		if result.SchedulesLeftRunning {
			emitLine(progress, "  ○ Restored schedules left RUNNING (%s) — --no-pause-schedules",
				DescribeScheduleSet(snapshotActive, backupsActive))
		}
	case result.SnapshotCronPaused || result.BackupCronsPaused > 0:
		emitLine(progress, "  ✓ Restored schedules PAUSED (%s) — nothing writes to the offsite bucket until you resume",
			DescribeScheduleSet(result.SnapshotCronPaused, result.BackupCronsPaused))
	}

	// 3e. Record the sizes preflight fitted to this host, for configuration-only
	//     entries too: 'oddk list', the checklist, a later 'instance apply' and
	//     the next snapshot must all describe what actually runs here.
	for _, meta := range plan.Instances {
		i := slices.IndexFunc(plan.Resized, func(r ResizedInstance) bool { return r.Name == meta.Name })
		if i < 0 {
			continue
		}
		if err := st.Instances.UpdateResources(meta.Name, meta.Port, meta.CPUCores, meta.RAMMB); err != nil {
			return nil, fmt.Errorf("record the fitted size of %s: %w", meta.Name, err)
		}
		emitLine(progress, "  ✓ %s", plan.Resized[i])
	}

	// 4. Rebuild each instance.
	byName := make(map[string]SnapshotInstanceEntry, len(plan.Manifest.Instances))
	for _, entry := range plan.Manifest.Instances {
		byName[entry.Name] = entry
	}

	for _, meta := range plan.Instances {
		entry := byName[meta.Name]
		if !entry.HasData {
			// No cluster is built for a configuration-only entry. Creating an
			// empty one would leave an instance that looks healthy but has lost
			// its data, which is far worse than one that visibly needs
			// attention.
			if err := markInstanceUnbuilt(st, meta.Name); err != nil {
				return nil, err
			}
			result.ConfigOnly = append(result.ConfigOnly, meta.Name)
			emitLine(progress, "  ○ %s: configuration only, no data in snapshot - left in 'error' for you to destroy or rebuild", meta.Name)
			continue
		}

		emitLine(progress, "Restoring instance %s (this may take a while)...", meta.Name)
		if err := rebuildInstanceFromSnapshot(ctx, deps, plan, entry, meta, progress); err != nil {
			return nil, fmt.Errorf("restore instance %s: %w", meta.Name, err)
		}
		result.Restored = append(result.Restored, meta.Name)
	}

	return result, nil
}

// rebuildInstanceFromSnapshot marks the instance restoring, resolves what the
// rebuild needs from the restored store (the password, the parameter group),
// and hands the cluster build to rebuildInstanceCluster — the same function
// restore-instance uses, so the two cannot diverge on the destructive part.
//
// The password is the crux: a logical rebuild initialises the cluster with the
// very plaintext the source host used (so globals.sql's ALTER ROLE postgres is
// a no-op), and a physical rebuild arrives with the source's password hash
// inside pg_authid, so only that same plaintext authenticates. That is the
// whole reason the master key is required.
func rebuildInstanceFromSnapshot(
	ctx context.Context,
	deps *Dependencies,
	plan *SnapshotApplyPlan,
	entry SnapshotInstanceEntry,
	meta *InstanceMeta,
	progress io.Writer,
) (err error) {
	instance, getErr := deps.Store.Instances.Get(meta.Name)
	if getErr != nil {
		return fmt.Errorf("read restored instance row: %w", getErr)
	}
	if instance == nil {
		return fmt.Errorf("instance %s is in the archive but not in the snapshot's oddk.db", meta.Name)
	}

	// The installed oddk.db carries the SOURCE host's status, which is
	// "running" for every instance being rebuilt here (only running instances
	// are captured with data). Mark it "restoring" before touching Docker so an
	// interrupted apply cannot leave a half-restored cluster recorded as
	// healthy — reconcileInstances converts a stuck "restoring" to "error", and
	// the health checker's bare connect-and-ping would otherwise report an
	// instance missing most of its databases as green.
	if err := deps.Store.Instances.UpdateStatus(meta.Name, instances.StatusRestoring); err != nil {
		return fmt.Errorf("mark instance restoring: %w", err)
	}

	// Any failure below leaves a cluster that is absent, empty or partial.
	// Recording "error" on every one of them — not just the restore branch —
	// is what stops the daemon from later reporting it as running.
	defer func() {
		if err == nil {
			return
		}
		if statusErr := deps.Store.Instances.UpdateStatus(meta.Name, instances.StatusError); statusErr != nil {
			emitLine(progress, "  (also failed to mark %s as error: %v)", meta.Name, statusErr)
		}
	}()

	password, err := crypto.DecryptPassword(instance.Password, deps.MasterKey)
	if err != nil {
		return fmt.Errorf("decrypt password: %w", err)
	}

	parameterGroup := meta.ParameterGroupDefinition
	if parameterGroup == nil {
		// The archive recorded only the name (the group was unreadable at
		// backup time); fall back to whatever the restored store holds.
		group, groupErr := deps.Store.Parameters.GetGroup(meta.ParameterGroup)
		if groupErr != nil {
			return fmt.Errorf("parameter group %q is not in the snapshot or the restored store: %w", meta.ParameterGroup, groupErr)
		}
		parameterGroup = group
	}

	_, err = rebuildInstanceCluster(ctx, deps, instanceRebuild{
		meta:        meta,
		entry:       entry,
		parameters:  parameterGroup.Parameters,
		password:    password,
		instanceDir: filepath.Join(plan.ExtractedDir, snapshotInstancesDir, meta.Name),
		logical:     plan.LogicalInputs[meta.Name],
		progress:    progress,
	})
	return err
}

// checkSnapshotArch refuses a snapshot with physical data captured on a
// different architecture. PostgreSQL data directories are only supported on
// the platform that wrote them; amd64<->arm64 happens to share endianness but
// is unsupported upstream, and a cluster that starts anyway can corrupt
// subtly. Logical archives are exempt — --logical is the cross-arch path.
func checkSnapshotArch(manifest *SnapshotManifest) error {
	if !manifestHasPhysicalData(manifest) {
		return nil
	}
	if manifest.SourceArch == "" || manifest.SourceArch == runtime.GOARCH {
		return nil
	}
	return operr.Invalidf(
		"snapshot holds physical data directories captured on %s, but this host is %s; physical clusters are not portable across architectures. Restore on a %s host, or take a --logical snapshot on the source",
		manifest.SourceArch, runtime.GOARCH, manifest.SourceArch,
	)
}

// manifestHasPhysicalData reports whether any entry carries a physical capture.
func manifestHasPhysicalData(manifest *SnapshotManifest) bool {
	for _, entry := range manifest.Instances {
		if entry.HasData && entryFormat(entry) == SnapshotFormatPhysical {
			return true
		}
	}
	return false
}

// logicalInstanceMetas filters the loaded instance configs down to the ones
// whose data was captured logically — the only ones the locale-provider check
// applies to.
func logicalInstanceMetas(manifest *SnapshotManifest, metas []*InstanceMeta) []*InstanceMeta {
	byName := make(map[string]SnapshotInstanceEntry, len(manifest.Instances))
	for _, entry := range manifest.Instances {
		byName[entry.Name] = entry
	}
	out := make([]*InstanceMeta, 0, len(metas))
	for _, meta := range metas {
		if entryFormat(byName[meta.Name]) == SnapshotFormatLogical {
			out = append(out, meta)
		}
	}
	return out
}

// markInstanceUnbuilt records that an instance exists in configuration but has
// no cluster on this host. "error" is deliberate: the instance genuinely cannot
// start (no volume, no data), and "stopped" would imply that starting it would
// work.
func markInstanceUnbuilt(st *store.Store, name string) error {
	if err := st.Instances.UpdateContainerID(name, ""); err != nil {
		return fmt.Errorf("clear stale container id for %s: %w", name, err)
	}
	if err := st.Instances.UpdateStatus(name, instances.StatusError); err != nil {
		return fmt.Errorf("mark %s unbuilt: %w", name, err)
	}
	return nil
}

// copyFile copies src to dst with the given permissions, atomically and
// durably: temp file in the destination directory -> fsync -> checked close ->
// rename -> directory fsync.
//
// This installs the snapshot's oddk.db onto a disaster-recovery host — a
// machine that by definition holds no other copy of that state. The previous
// version wrote straight to the final path with no fsync, so a crash during
// apply could leave a truncated oddk.db AT the real name, and a power loss just
// after apply could leave one whose data never reached the disk. Either way the
// operator would be recovering a recovery. Same sequence as
// internal/crypto/keyfile.go and compression's writeVerifiedArchive; there is no
// read-back here because the caller immediately opens the file as a SQLite
// database and runs migrations on it, which is a far stronger check than
// re-reading the bytes.
func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src) // #nosec G304 - src is inside our own extracted staging tree
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(dst)+"-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return err
	}
	if _, err := io.Copy(tmp, in); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	syncDir(dir)
	return nil
}

func emitLine(w io.Writer, format string, args ...any) {
	if w == nil {
		return
	}
	_, _ = fmt.Fprintf(w, format+"\n", args...)
}

func suffixIf(value, format string, args ...any) string {
	if value == "" {
		return ""
	}
	return fmt.Sprintf(format, args...)
}

// roleNamesFromGlobals extracts the roles a globals.sql dump will create.
//
// major-upgrade gets this list by querying the live source cluster; a snapshot
// restore has no live source, so the archive itself is the only authority. The
// list feeds RestoreClusterFromArchive's post-restore verification, which
// exists because globals are replayed with ON_ERROR_STOP=0 and a silently
// failed role would otherwise go unnoticed.
//
// Mirrors captureRoleNames' exclusions: the bootstrap postgres role and pinned
// pg_* roles always exist on a fresh cluster.
func roleNamesFromGlobals(globalsPath string) ([]string, error) {
	data, err := os.ReadFile(globalsPath) // #nosec G304 - inside our own extracted staging tree
	if err != nil {
		return nil, fmt.Errorf("read globals.sql: %w", err)
	}

	var out []string
	seen := make(map[string]struct{})
	for line := range strings.SplitSeq(string(data), "\n") {
		name, ok := parseCreateRoleName(strings.TrimSpace(line))
		if !ok {
			continue
		}
		if name == "postgres" || strings.HasPrefix(name, "pg_") {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out, nil
}

// parseCreateRoleName pulls the role name out of a `CREATE ROLE x;` statement,
// handling the quoted form pg_dumpall emits for names needing it (where an
// embedded quote is doubled).
func parseCreateRoleName(line string) (string, bool) {
	const prefix = "CREATE ROLE "
	if !strings.HasPrefix(line, prefix) {
		return "", false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(line, prefix))
	rest = strings.TrimSuffix(rest, ";")
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", false
	}

	if strings.HasPrefix(rest, `"`) {
		var b strings.Builder
		for i := 1; i < len(rest); i++ {
			if rest[i] != '"' {
				b.WriteByte(rest[i])
				continue
			}
			if i+1 < len(rest) && rest[i+1] == '"' { // doubled quote = literal
				b.WriteByte('"')
				i++
				continue
			}
			return b.String(), b.Len() > 0
		}
		return "", false // unterminated quote
	}

	// Unquoted: the name runs to the first whitespace.
	if idx := strings.IndexAny(rest, " \t"); idx >= 0 {
		rest = rest[:idx]
	}
	return rest, rest != ""
}

// ensureSnapshotImages makes sure every image the rebuild will need is present
// locally, pulling the missing ones. It returns the images actually pulled.
//
// Only instances carrying data are considered: configuration-only entries are
// never built, so requiring their image would refuse an otherwise valid
// recovery. Pulling is additive and reversible, which is why it belongs in the
// read-only phase rather than after oddk.db has been replaced.
func ensureSnapshotImages(ctx context.Context, params *SnapshotApplyParams, manifest *SnapshotManifest) ([]string, error) {
	return ensureImagesPresent(ctx, params.Docker, manifest.Instances, params.Progress, params.PullProgress)
}

func imageSummary(manifest *SnapshotManifest, pulled []string) string {
	seen := make(map[string]struct{})
	var images []string
	for _, entry := range manifest.Instances {
		if !entry.HasData || entry.Image == "" {
			continue
		}
		if _, dup := seen[entry.Image]; dup {
			continue
		}
		seen[entry.Image] = struct{}{}
		images = append(images, entry.Image)
	}
	if len(images) == 0 {
		return "none required"
	}
	summary := strings.Join(images, ", ")
	if len(pulled) > 0 {
		summary += fmt.Sprintf("; pulled %d", len(pulled))
	}
	return summary
}

// ResizedInstance is an instance whose recorded size this host cannot
// provide, and the size it was fitted to.
type ResizedInstance struct {
	Name         string
	FromCPUCores int
	CPUCores     int
	FromRAMMB    int
	RAMMB        int
}

func (r ResizedInstance) String() string {
	return fmt.Sprintf("%s: %s to fit this host", r.Name, r.Change())
}

// Change describes the fit without the instance name, e.g. "8192 → 7762 MB".
func (r ResizedInstance) Change() string {
	var parts []string
	if r.RAMMB != r.FromRAMMB {
		parts = append(parts, fmt.Sprintf("%d → %d MB", r.FromRAMMB, r.RAMMB))
	}
	if r.CPUCores != r.FromCPUCores {
		parts = append(parts, fmt.Sprintf("%d → %d CPU", r.FromCPUCores, r.CPUCores))
	}
	return strings.Join(parts, ", ")
}

// fitToHost fits each instance's recorded size to this host; see
// fitInstanceSizes.
func fitToHost(instances []*InstanceMeta) ([]ResizedInstance, error) {
	hostCores, hostRAMMB, err := util.GetSystemResourceLimits()
	if err != nil {
		return nil, fmt.Errorf("read this host's resources: %w", err)
	}
	return fitInstanceSizes(instances, hostCores, hostRAMMB)
}

// fitInstanceSizes lowers each instance's recorded CPU and RAM to at most what
// this host has (the most 'oddk create' accepts), in place, and returns the
// instances it changed. Every caller builds the container from meta, so the
// fitted RAM is also what shared_buffers and shm_size resolve against.
//
// A recorded size larger than the host is routine, not an error: an instance
// keeps its size when its host is resized down, so refusing would stop a host
// from restoring its own snapshot onto an identical machine. Only a size that
// is unusable after fitting is refused.
func fitInstanceSizes(instances []*InstanceMeta, hostCores, hostRAMMB int) ([]ResizedInstance, error) {
	var resized []ResizedInstance
	for _, meta := range instances {
		r := ResizedInstance{
			Name:         meta.Name,
			FromCPUCores: meta.CPUCores,
			CPUCores:     min(meta.CPUCores, hostCores),
			FromRAMMB:    meta.RAMMB,
			RAMMB:        min(meta.RAMMB, hostRAMMB),
		}
		if r.CPUCores <= 0 || r.RAMMB <= 0 {
			return nil, operr.Invalidf("instance %q was recorded with %d CPU / %d MB RAM, which cannot be restored (this host has %d CPU / %d MB)",
				meta.Name, meta.CPUCores, meta.RAMMB, hostCores, hostRAMMB)
		}
		if r.CPUCores != r.FromCPUCores || r.RAMMB != r.FromRAMMB {
			meta.CPUCores, meta.RAMMB = r.CPUCores, r.RAMMB
			resized = append(resized, r)
		}
	}
	return resized, nil
}

// checkParameterGroupFits refuses a parameter group whose shared memory cannot
// fit in the instance's (possibly fitted) RAM. CreateContainer makes the same
// check, but only after the destructive phase has begun; this is the copy that
// runs while a refusal is still free.
func checkParameterGroupFits(meta *InstanceMeta, group *parameters.ParameterGroup) error {
	resolved, err := parameters.ResolveParameters(group.Parameters, meta.CPUCores, meta.RAMMB)
	if err != nil {
		return operr.Invalidf("instance %q: resolve parameter group %q for %d CPU / %d MB RAM: %w",
			meta.Name, meta.ParameterGroup, meta.CPUCores, meta.RAMMB, err)
	}
	if err := parameters.ValidateForContainer(resolved, meta.RAMMB); err != nil {
		return operr.Invalidf("instance %q, parameter group %q: %w. Restore on a host with more RAM, or lower the group's memory settings in the snapshot's source deployment",
			meta.Name, meta.ParameterGroup, err)
	}
	return nil
}

func resizedSummary(resized []ResizedInstance) string {
	parts := make([]string, 0, len(resized))
	for _, r := range resized {
		parts = append(parts, r.String())
	}
	return strings.Join(parts, "; ")
}

func resourceSummary(instances []*InstanceMeta) string {
	parts := make([]string, 0, len(instances))
	for _, meta := range instances {
		parts = append(parts, fmt.Sprintf("%s=%dc/%dMB", meta.Name, meta.CPUCores, meta.RAMMB))
	}
	return strings.Join(parts, " ")
}

// checkLocaleProviders refuses databases whose collation this restore cannot
// reproduce.
//
// buildCreateDatabaseSQL documents that callers must ensure LocProvider == "c";
// major-upgrade enforces that before it touches anything and single-database
// restore falls back with a warning. The shared engine has no such guard, so
// without this an ICU or builtin-locale database would be recreated as libc and
// silently sort differently — with nothing in the output to say so.
func checkLocaleProviders(extractedDir string, instances []*InstanceMeta) error {
	for _, meta := range instances {
		dir := filepath.Join(extractedDir, snapshotInstancesDir, meta.Name)
		dbs, found, err := readDatabaseMetadata(dir)
		if err != nil {
			return fmt.Errorf("instance %s: %w", meta.Name, err)
		}
		if !found {
			continue // configuration-only instance: no databases to restore
		}
		for _, db := range dbs {
			if db.Name == "postgres" || db.LocProvider == "c" {
				continue
			}
			return operr.Invalidf("database %q on instance %q uses locale provider %q; snapshot apply only reproduces libc locales, and restoring it would silently change collation. Restore that database manually",
				db.Name, meta.Name, db.LocProvider)
		}
	}
	return nil
}

// prepareStagedSchedules operates on the extracted copy only. copyFile installs
// just oddk.db, so ensure SQLite has flushed any WAL changes into that file.
func prepareStagedSchedules(stagedDB string, masterKey []byte, result *SnapshotApplyResult, noPause bool) error {
	st, err := store.NewStore(stagedDB, filepath.Dir(stagedDB), masterKey)
	if err != nil {
		return fmt.Errorf("open staged store: %w", err)
	}
	defer func() { _ = st.Sqlx.Close() }()
	// A restored host must never append to or prune the source's WAL stream.
	if _, err = st.Sqlx.Exec("DELETE FROM pitr_streams; DELETE FROM pitr_segments; DELETE FROM pitr_destinations; DELETE FROM pitr_activity"); err != nil {
		return fmt.Errorf("clear source WAL ownership: %w", err)
	}
	result.SnapshotCronPaused, result.BackupCronsPaused, err = pauseRestoredSchedules(st, noPause)
	if err != nil {
		return err
	}
	var busy, frames, checkpointed int
	if err := st.Sqlx.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &checkpointed); err != nil {
		return fmt.Errorf("checkpoint staged store: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("staged store is busy, cannot install paused schedules")
	}
	return nil
}

// pauseRestoredSchedules suspends every schedule the restored oddk.db carried,
// and reports how many of each it touched.
//
// The archive's oddk.db carries the source host's snapshot schedule, its
// per-instance backup schedules AND its offsite credentials and bucket path. On
// a rehearsal or a planned migration — where the source is STILL LIVE — starting
// the daemon here would put two hosts on one bucket: this one uploads under the
// same layout, and its offsite retention deletes objects the source still
// catalogues. That is silent, and it destroys the SOURCE's archives, not this
// host's.
//
// Pausing rather than deleting is deliberate. Deleting the schedule (the
// previously documented workaround) trades a rehearsal hazard for a production
// one: a real DR host whose operator never recreates it is permanently
// unprotected, and nothing says so. A paused schedule keeps every setting,
// resumes with one command, and is reported as a PROBLEM by `oddk checklist`
// plus a daily notification until it is resumed.
//
// The default is not conditional on "is the source alive" — apply cannot know
// that, so it fails safe and makes resuming a deliberate, one-command act.
// noPause is the operator asserting that fact for themselves, for a real
// failover where the source is gone. It LEAVES every plan exactly as the archive
// carried it, which is not the same as resuming: a plan the source had paused
// stays paused, and this function reports nothing paused because it paused
// nothing.
func pauseRestoredSchedules(st *store.Store, noPause bool) (snapshotPaused bool, backupsPaused int, err error) {
	if noPause {
		return false, 0, nil
	}

	reason := fmt.Sprintf("suspended by 'snapshot apply' on %s; resume once you have confirmed no other host is writing to this offsite bucket",
		rfc3339time.Now().UTC().Format("2006-01-02 15:04 MST"))
	if err := st.Snapshot.PausePlan(reason); err != nil {
		// No schedule in the archive is the ordinary case on a deployment that
		// never scheduled one; anything else is a real failure.
		if !errors.Is(err, snapshotstore.ErrNoSnapshotPlan) {
			return false, 0, fmt.Errorf("pause restored snapshot schedule: %w", err)
		}
	} else {
		snapshotPaused = true
	}
	paused, err := st.Cron.PauseAllPlans(reason)
	if err != nil {
		return snapshotPaused, 0, fmt.Errorf("pause restored backup schedules: %w", err)
	}
	return snapshotPaused, int(paused), nil
}

// countActiveRestoredSchedules reports how many of the restored schedules will
// actually run here, for the --no-pause-schedules warning.
//
// It exists so that warning can be TRUE. Keying it off the flag alone would fire
// it on a deployment whose archive carried no schedule at all, telling an
// operator their host is writing to the source's bucket when nothing is
// scheduled to write anywhere — and a warning that cries wolf on the harmless
// case is one that gets skimmed past on the dangerous one. A plan the SOURCE had
// already paused does not count either: --no-pause-schedules skips the pause
// step, it does not resume anything.
func countActiveRestoredSchedules(st *store.Store) (snapshotActive bool, backupsActive int, err error) {
	plan, err := st.Snapshot.GetPlan()
	if err != nil {
		return false, 0, fmt.Errorf("read restored snapshot schedule: %w", err)
	}
	if plan != nil && !plan.IsPaused() {
		snapshotActive = true
	}
	backupPlans, err := st.Cron.GetAllPlans()
	if err != nil {
		return snapshotActive, 0, fmt.Errorf("read restored backup schedules: %w", err)
	}
	for _, p := range backupPlans {
		if !p.IsPaused() {
			backupsActive++
		}
	}
	return snapshotActive, backupsActive, nil
}

// DescribeScheduleSet names a set of schedules — "snapshot schedule + 2 backup
// schedule(s)" — for the apply progress line and the CLI's closing warning, so
// the two cannot drift.
//
// Deliberately neutral about WHY the set is interesting: it renders both the
// schedules apply paused and, under --no-pause-schedules, the ones it left
// running. It was called DescribePausedSchedules until the second caller
// existed, at which point the name would have been describing the opposite of
// what it printed.
func DescribeScheduleSet(hasSnapshotPlan bool, backupCrons int) string {
	switch {
	case hasSnapshotPlan && backupCrons > 0:
		return fmt.Sprintf("snapshot schedule + %d backup schedule(s)", backupCrons)
	case hasSnapshotPlan:
		return "snapshot schedule"
	case backupCrons > 0:
		return fmt.Sprintf("%d backup schedule(s)", backupCrons)
	default:
		return "none"
	}
}
