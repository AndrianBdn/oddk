package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"text/tabwriter"

	"github.com/moby/moby/client/pkg/jsonmessage"
	"github.com/moby/term"
	"github.com/urfave/cli/v3"

	"github.com/andrianbdn/oddk/internal/compression"
	"github.com/andrianbdn/oddk/internal/crypto"
	"github.com/andrianbdn/oddk/internal/docker"
	"github.com/andrianbdn/oddk/internal/operations"
	s3service "github.com/andrianbdn/oddk/internal/services/s3"
)

type snapshotInstanceEntry struct {
	PITR *struct {
		From string `json:"from"`
	} `json:"pitr"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Image       string `json:"image"`
	HasData     bool   `json:"hasData"`
	CaptureMode string `json:"captureMode,omitempty"`
	SkipReason  string `json:"skipReason,omitempty"`
}

type snapshotCaptureFailure struct {
	Instance     string `json:"instance"`
	Stage        string `json:"stage"`
	Error        string `json:"error"`
	DataCaptured bool   `json:"dataCaptured,omitempty"`
}

type snapshotMakeResult struct {
	ID                int                      `json:"id"`
	Path              string                   `json:"path"`
	Size              int64                    `json:"size"`
	Timestamp         string                   `json:"timestamp"`
	Format            string                   `json:"format"`
	Instances         []snapshotInstanceEntry  `json:"instances"`
	InstancesWithData int                      `json:"instancesWithData"`
	ConfigOnly        int                      `json:"configOnly"`
	CaptureFailures   []snapshotCaptureFailure `json:"captureFailures,omitempty"`
}

func (c *Client) snapshotMakeAction(ctx context.Context, cmd *cli.Command) error {
	// Not in --json mode: the whole point of --json is that stdout can be piped
	// into a parser, and a human progress line ahead of the body breaks that.
	if !cmd.Bool("json") {
		_, _ = fmt.Fprintln(c.out, "Snapshotting deployment (this may take a while)...")
	}

	body := map[string]string{}
	if comment := cmd.String("comment"); comment != "" {
		body["comment"] = comment
	}
	if cmd.Bool("logical") {
		body["format"] = "logical"
	}
	resp, err := c.request("POST", "/api/snapshot", body)
	if err != nil {
		return err
	}

	var result snapshotMakeResult
	if err := json.Unmarshal(resp, &result); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}

	if cmd.Bool("json") {
		_, _ = fmt.Fprintf(c.out, "%s\n", resp)
		// stdout stays valid JSON; the non-zero exit is what a script reads.
		return snapshotCaptureError(result.CaptureFailures)
	}

	if len(result.Instances) > 0 {
		_, _ = fmt.Fprintln(c.out)
		w := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
		for _, inst := range result.Instances {
			if inst.HasData {
				if inst.PITR != nil {
					_, _ = fmt.Fprintf(w, "  %s %s\tPostgreSQL %s (PITR base from %s)\n", glyphOK, inst.Name, inst.Version, inst.PITR.From)
					continue
				}
				// A cold capture is a real capture, but the operator should see
				// that the instance was stopped — its restore comes back stopped.
				if inst.CaptureMode == "cold" {
					_, _ = fmt.Fprintf(w, "  %s %s\tPostgreSQL %s (stopped; captured cold)\n", glyphOK, inst.Name, inst.Version)
					continue
				}
				_, _ = fmt.Fprintf(w, "  %s %s\tPostgreSQL %s\n", glyphOK, inst.Name, inst.Version)
				continue
			}
			// Configuration-only entries must be impossible to miss: the
			// instance will come back with no databases.
			_, _ = fmt.Fprintf(w, "  %s %s\t%s\n", glyphTodo, inst.Name, inst.SkipReason)
		}
		_ = w.Flush()
	}

	_, _ = fmt.Fprintln(c.out)
	// The ID is what 'snapshot upload/download/remove-*' take, so printing only
	// the path would mean looking it up with 'snapshot list' every time.
	if result.ID > 0 {
		_, _ = fmt.Fprintf(c.out, "Snapshot: %s (id %d)\n", result.Path, result.ID)
	} else {
		_, _ = fmt.Fprintf(c.out, "Snapshot: %s\n", result.Path)
	}
	// humanSize, matching 'snapshot list' — the same value was rendered two
	// different ways. The exact byte count is still in --json.
	_, _ = fmt.Fprintf(c.out, "Size: %s\n", humanSize(result.Size))
	_, _ = fmt.Fprintf(c.out, "Format: %s\n", describeSnapshotFormat(result.Format))
	// The per-instance list above already names every instance, so spelling out
	// "N with data, 0 configuration-only" just restates the total. Break it down
	// only when there is actually a split to report.
	if result.ConfigOnly > 0 {
		_, _ = fmt.Fprintf(c.out, "Instances: %d (%d with data, %d configuration-only)\n",
			len(result.Instances), result.InstancesWithData, result.ConfigOnly)
	} else {
		_, _ = fmt.Fprintf(c.out, "Instances: %d\n", len(result.Instances))
	}

	// Two different reasons an instance can hold no data, and they need different
	// reactions: one is a deployment that was not running, the other is broken.
	var missing []snapshotCaptureFailure
	for _, f := range result.CaptureFailures {
		if f.DataCaptured {
			_, _ = fmt.Fprintf(c.out, "\n%s %s — physical backup captured, PITR unavailable (%s)\n", glyphBad, f.Instance, f.Error)
		} else {
			missing = append(missing, f)
		}
	}
	if skipped := result.ConfigOnly - len(missing); skipped > 0 {
		_, _ = fmt.Fprintf(c.out,
			"\n⚠️  %d instance(s) were not running and hold NO database contents in this snapshot.\n",
			skipped)
	}
	if len(missing) > 0 {
		_, _ = fmt.Fprintf(c.out,
			"\n❌ %d instance(s) FAILED to be captured and hold NO database contents in this snapshot:\n",
			len(missing))
		for _, f := range missing {
			_, _ = fmt.Fprintf(c.out, "   %s — %s: %s\n", f.Instance, f.Stage, f.Error)
		}
		_, _ = fmt.Fprintf(c.out,
			"   The archive was kept: it is still the newest restore point for every other\n"+
				"   instance. Fix the cause and take another snapshot.\n")
	}

	// Load-bearing and easy to get wrong, so it is shown on the success path
	// rather than left to the documentation: the archive is encrypted to a key
	// derived from master.key, so without that file it is unrecoverable.
	_, _ = fmt.Fprintf(c.out,
		"\n⚠️  The snapshot is encrypted with a key derived from this host's master.key.\n"+
			"   Without that file it cannot be restored or read. Back master.key up separately, off this host.\n")

	return snapshotCaptureError(result.CaptureFailures)
}

// snapshotCaptureError turns a degraded capture into a non-zero exit. The
// archive is real and was kept, but `oddk snapshot make` was asked to capture
// the deployment and did not — a script that checks the exit code must not read
// this as a complete snapshot.
func snapshotCaptureError(failures []snapshotCaptureFailure) error {
	if len(failures) == 0 {
		return nil
	}
	names := make([]string, 0, len(failures))
	for _, f := range failures {
		names = append(names, f.Instance)
	}
	return fmt.Errorf("snapshot is incomplete: %d instance(s) had capture errors (%s)",
		len(failures), strings.Join(names, ", "))
}

type snapshotPlan struct {
	UTCHour           int    `json:"utcHour"`
	IntervalHours     int    `json:"intervalHours"`
	CleanupLocalDays  int    `json:"cleanupLocalDays"`
	CleanupRemoteDays int    `json:"cleanupRemoteDays"`
	Format            string `json:"format"`
	UpdatedAt         string `json:"updatedAt"`
	PausedAt          string `json:"pausedAt"`
	PausedReason      string `json:"pausedReason"`
}

func (p *snapshotPlan) isPaused() bool { return p.PausedAt != "" }

type snapshotRecord struct {
	Instances         []snapshotInstanceEntry `json:"instances"`
	ID                int                     `json:"id"`
	Filename          string                  `json:"filename"`
	CreatedAt         string                  `json:"createdAt"`
	Size              int64                   `json:"size"`
	Status            string                  `json:"status"`
	Format            string                  `json:"format"`
	InstancesWithData int                     `json:"instancesWithData"`
	ConfigOnly        int                     `json:"configOnly"`
	LocalLocation     string                  `json:"localLocation,omitempty"`
	RemoteLocation    string                  `json:"remoteLocation,omitempty"`
	Comment           string                  `json:"comment,omitempty"`
}

// describeSnapshotFormat renders a format value for humans, tolerating the
// empty string an old daemon (or an old catalogue row) reports.
func describeSnapshotFormat(format string) string {
	switch format {
	case "physical":
		return "physical (pg_basebackup)"
	case "logical", "":
		return "logical (portable pg_dump)"
	default:
		return format
	}
}

// snapshotSetupCronAction configures (or removes) the deployment-wide snapshot
// schedule. There is at most one — a snapshot covers every instance.
func (c *Client) snapshotSetupCronAction(ctx context.Context, cmd *cli.Command) error {
	if cmd.Bool("remove") {
		if _, err := c.request("DELETE", "/api/cron/snapshot", nil); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(c.out, "Scheduled snapshots removed")
		return nil
	}

	if cmd.Bool("pause") && cmd.Bool("resume") {
		return fmt.Errorf("--pause and --resume are mutually exclusive")
	}
	if cmd.Bool("pause") || cmd.Bool("resume") {
		verb := "resume"
		if cmd.Bool("pause") {
			verb = "pause"
		}
		resp, err := c.request("POST", "/api/cron/snapshot/"+verb, map[string]any{})
		if err != nil {
			return err
		}
		var wrapper struct {
			Plan *snapshotPlan `json:"plan"`
		}
		if err := json.Unmarshal(resp, &wrapper); err != nil {
			return fmt.Errorf("parse response: %w", err)
		}
		if wrapper.Plan == nil {
			return fmt.Errorf("no snapshot schedule is configured")
		}
		if verb == "resume" {
			_, _ = fmt.Fprintln(c.out, "Snapshot schedule resumed.")
		} else {
			_, _ = fmt.Fprintln(c.out, "Snapshot schedule paused.")
		}
		printSnapshotPlan(c.out, wrapper.Plan)
		return nil
	}

	if !cmd.IsSet("utc-hour") {
		return fmt.Errorf("--utc-hour is required (or --remove/--pause/--resume)")
	}

	// Send ONLY what the operator actually set, so the daemon can merge with the
	// existing plan. Sending the flag defaults unconditionally would make
	// `setup-cron --utc-hour 4` silently reset a 6-hour interval back to daily.
	body := map[string]any{"utcHour": cmd.Int("utc-hour")}
	if cmd.IsSet("interval-hours") {
		body["intervalHours"] = cmd.Int("interval-hours")
	}
	if cmd.IsSet("cleanup-local-days") {
		body["cleanupLocalDays"] = cmd.Int("cleanup-local-days")
	}
	if cmd.IsSet("cleanup-remote-days") {
		body["cleanupRemoteDays"] = cmd.Int("cleanup-remote-days")
	}
	// IsSet-gated like the rest: --logical selects logical, an explicit
	// --logical=false switches an existing plan back to physical, and leaving
	// the flag off preserves whatever the plan already uses.
	if cmd.IsSet("logical") {
		if cmd.Bool("logical") {
			body["format"] = "logical"
		} else {
			body["format"] = "physical"
		}
	}

	resp, err := c.request("POST", "/api/cron/snapshot", body)
	if err != nil {
		return err
	}
	var plan snapshotPlan
	if err := json.Unmarshal(resp, &plan); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}

	printSnapshotPlan(c.out, &plan)
	return nil
}

func (c *Client) snapshotListCronAction(ctx context.Context, cmd *cli.Command) error {
	resp, err := c.request("GET", "/api/cron/snapshot", nil)
	if err != nil {
		return err
	}
	if cmd.Bool("json") {
		_, _ = fmt.Fprintf(c.out, "%s\n", resp)
		return nil
	}

	var wrapper struct {
		Plan *snapshotPlan `json:"plan"`
	}
	if err := json.Unmarshal(resp, &wrapper); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}
	if wrapper.Plan == nil {
		_, _ = fmt.Fprintln(c.out, "No scheduled snapshots configured")
		_, _ = fmt.Fprintln(c.out, "Configure with: oddk snapshot setup-cron --utc-hour 3")
		return nil
	}
	printSnapshotPlan(c.out, wrapper.Plan)
	return nil
}

func printSnapshotPlan(out io.Writer, plan *snapshotPlan) {
	// Printed before the schedule itself: a paused plan's hours are what it
	// WOULD do, not what it does, and an operator skimming the output must not
	// read "daily at 03:00 UTC" as protection that is running.
	if plan.isPaused() {
		_, _ = fmt.Fprintf(out, "⚠️  PAUSED since %s — no snapshots are being taken.\n", plan.PausedAt)
		if plan.PausedReason != "" {
			_, _ = fmt.Fprintf(out, "   Reason: %s\n", plan.PausedReason)
		}
		_, _ = fmt.Fprintln(out, "   Resume with: oddk snapshot setup-cron --resume")
		_, _ = fmt.Fprintln(out)
	}
	if plan.IntervalHours >= 24 {
		_, _ = fmt.Fprintf(out, "Scheduled snapshot: daily at %02d:00 UTC\n", plan.UTCHour)
	} else {
		_, _ = fmt.Fprintf(out, "Scheduled snapshot: every %d hours, anchored at %02d:00 UTC\n",
			plan.IntervalHours, plan.UTCHour)
		_, _ = fmt.Fprintf(out, "  Runs at: %s UTC\n", snapshotRunHours(plan))
	}
	_, _ = fmt.Fprintf(out, "  Format: %s\n", describeSnapshotFormat(plan.Format))
	_, _ = fmt.Fprintf(out, "  Keep local:  %d days\n", plan.CleanupLocalDays)
	_, _ = fmt.Fprintf(out, "  Keep offsite: %d days\n", plan.CleanupRemoteDays)
}

// snapshotRunHours spells out the hours a sub-daily plan fires, so the operator
// can see the anchor's effect rather than having to compute it.
func snapshotRunHours(plan *snapshotPlan) string {
	if plan.IntervalHours <= 0 {
		return ""
	}
	var hours []string
	for h := range 24 {
		if ((h-plan.UTCHour)%plan.IntervalHours+plan.IntervalHours)%plan.IntervalHours == 0 {
			hours = append(hours, fmt.Sprintf("%02d:00", h))
		}
	}
	return strings.Join(hours, ", ")
}

func (c *Client) snapshotListAction(ctx context.Context, cmd *cli.Command) error {
	resp, err := c.request("GET", "/api/snapshots", nil)
	if err != nil {
		return err
	}
	if cmd.Bool("json") {
		_, _ = fmt.Fprintf(c.out, "%s\n", resp)
		return nil
	}

	var records []snapshotRecord
	if err := json.Unmarshal(resp, &records); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}
	if len(records) == 0 {
		_, _ = fmt.Fprintln(c.out, "No snapshots recorded")
		return nil
	}

	w := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ID\tCREATED\tSIZE\tFORMAT\tINSTANCES\tCOPIES\tCOMMENT")
	for _, r := range records {
		format := r.Format
		if format == "" {
			format = "logical" // pre-0.1.61 rows predate the column
		}
		_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%d+%d\t%s\t%s\n",
			r.ID, r.CreatedAt, humanSize(r.Size), format,
			r.InstancesWithData, r.ConfigOnly,
			copiesLabel(r.LocalLocation, r.RemoteLocation), r.Comment)
		for _, inst := range r.Instances {
			if inst.PITR != nil {
				_, _ = fmt.Fprintf(w, "\t%s PITR base from %s\n", inst.Name, inst.PITR.From)
			}
		}
	}
	_ = w.Flush()
	return nil
}

// copiesLabel mirrors 'oddk checklist': where a snapshot actually exists is the
// thing an operator needs to see at a glance.
func copiesLabel(local, remote string) string {
	switch {
	case local != "" && remote != "":
		return "local+s3"
	case remote != "":
		return "s3"
	case local != "":
		return "local"
	default:
		return "none"
	}
}

func humanSize(size int64) string {
	const unit = 1024
	if size < unit {
		return fmt.Sprintf("%d B", size)
	}
	div, exp := int64(unit), 0
	for n := size / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(size)/float64(div), "KMGTPE"[exp])
}

func (c *Client) snapshotUploadAction(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() != 1 {
		return fmt.Errorf("usage: oddk snapshot upload <snapshot-id>")
	}
	id := cmd.Args().First()

	_, _ = fmt.Fprintf(c.out, "Uploading snapshot %s (this may take a while)...\n", id)
	resp, err := c.request("POST", fmt.Sprintf("/api/snapshot/%s/upload", id), nil)
	if err != nil {
		return err
	}
	if cmd.Bool("json") {
		_, _ = fmt.Fprintf(c.out, "%s\n", resp)
		return nil
	}

	var result struct {
		Filename       string `json:"filename"`
		Size           int64  `json:"size"`
		RemoteLocation string `json:"remoteLocation"`
	}
	if err := json.Unmarshal(resp, &result); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}
	_, _ = fmt.Fprintf(c.out, "Uploaded %s (%s) to %s\n",
		result.Filename, humanSize(result.Size), result.RemoteLocation)
	return nil
}

// snapshotDownloadAction retrieves a snapshot from S3 back onto this host.
//
// Without it the offsite copy is write-only: retention removes the local copy
// and the primary DR artifact can no longer be fetched through ODDK.
func (c *Client) snapshotDownloadAction(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() != 1 {
		return fmt.Errorf("usage: oddk snapshot download <snapshot-id>")
	}
	id := cmd.Args().First()

	_, _ = fmt.Fprintf(c.out, "Downloading snapshot %s (this may take a while)...\n", id)
	resp, err := c.request("POST", fmt.Sprintf("/api/snapshot/%s/download", id), nil)
	if err != nil {
		return err
	}
	if cmd.Bool("json") {
		_, _ = fmt.Fprintf(c.out, "%s\n", resp)
		return nil
	}
	var result struct {
		Filename  string `json:"filename"`
		Size      int64  `json:"size"`
		LocalPath string `json:"localPath"`
	}
	if err := json.Unmarshal(resp, &result); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}
	_, _ = fmt.Fprintf(c.out, "Downloaded %s (%s) to %s\n",
		result.Filename, humanSize(result.Size), result.LocalPath)
	return nil
}

func (c *Client) snapshotRemoveLocalAction(ctx context.Context, cmd *cli.Command) error {
	return c.snapshotRemoveCopy(cmd, "local")
}

func (c *Client) snapshotRemoveRemoteAction(ctx context.Context, cmd *cli.Command) error {
	return c.snapshotRemoveCopy(cmd, "remote")
}

// snapshotRemoveCopy deletes one copy of a snapshot. When it is the last copy
// the catalogue record goes with it, because a record describing neither a local
// nor a remote copy is forbidden by the schema and would describe nothing.
func (c *Client) snapshotRemoveCopy(cmd *cli.Command, which string) error {
	if cmd.Args().Len() != 1 {
		return fmt.Errorf("usage: oddk snapshot remove-%s <snapshot-id>", which)
	}
	id := cmd.Args().First()

	if !cmd.Bool("force") {
		confirmed, err := c.cliConfirm(fmt.Sprintf(
			"Remove the %s copy of snapshot %s? (if it is the only copy, the record is removed too) [y/N]: ", which, id,
		))
		if err != nil {
			return err
		}
		if !confirmed {
			_, _ = fmt.Fprintln(c.out, "Cancelled")
			return nil
		}
	}

	if _, err := c.request("DELETE", fmt.Sprintf("/api/snapshot/%s/%s", id, which), nil); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(c.out, "Removed %s copy of snapshot %s\n", which, id)
	return nil
}

type snapshotArchiveOrigin struct {
	Kind             string `json:"kind"`
	Path             string `json:"path"`
	DownloadedBytes  int64  `json:"downloadedBytes"`
	CredentialSource string `json:"credentialSource"`
}

type snapshotRestoreInstanceResult struct {
	SnapshotID      int                    `json:"snapshotId"`
	RecoveredTo     string                 `json:"recoveredTo"`
	PITRDisabled    bool                   `json:"pitrDisabled"`
	Instance        string                 `json:"instance"`
	Created         bool                   `json:"created"`
	Replaced        bool                   `json:"replaced"`
	Databases       int                    `json:"databases"`
	SourceHost      string                 `json:"sourceHost"`
	SnapshotAt      string                 `json:"snapshotAt"`
	Port            int                    `json:"port"`
	CPUCores        int                    `json:"cpuCores"`
	RAMMB           int                    `json:"ramMb"`
	Image           string                 `json:"image"`
	Resized         string                 `json:"resized"`
	PasswordChanged bool                   `json:"passwordChanged"`
	Format          string                 `json:"format"`
	FinalStatus     string                 `json:"finalStatus"`
	ArchiveOrigin   *snapshotArchiveOrigin `json:"archiveOrigin"`
}

// snapshotRestoreInstanceAction restores ONE instance out of a snapshot into
// this live deployment.
//
// Unlike `snapshot apply` this goes through the daemon, so --file names a path
// on the DAEMON's filesystem (as `backup restore --file` already does). The
// client therefore cannot preflight the archive itself; the daemon validates and
// refuses before touching anything. The --id and --s3-uri forms skip the
// filesystem question entirely: the daemon fetches the archive itself.
func (c *Client) snapshotRestoreInstanceAction(ctx context.Context, cmd *cli.Command) error {
	instance := cmd.String("instance")
	target := cmd.String("to")
	if cmd.IsSet("to") {
		if _, err := operations.ParseRecoveryTarget(target); err != nil {
			return err
		}
	}
	if instance == "" {
		return fmt.Errorf("--instance is required (which instance to restore out of the snapshot)")
	}
	sourceDesc, err := describeSnapshotArchiveSource(cmd)
	if err != nil {
		return err
	}
	if err := requireYesForJSON(cmd); err != nil {
		return err
	}
	notes := c.notesWriter(cmd.Bool("json"))

	if !cmd.Bool("yes") {
		_, _ = fmt.Fprintf(c.out, "About to restore instance %q from %s\n\n", instance, sourceDesc)
		_, _ = fmt.Fprintln(c.out, "  - If the instance exists here, its container and DATA VOLUME are destroyed and")
		if target != "" {
			_, _ = fmt.Fprintf(c.out, "    rebuilt through %s. Later writes are lost.\n", target)
		} else {
			_, _ = fmt.Fprintln(c.out, "    rebuilt from the snapshot. Data written since the snapshot is lost.")
		}
		_, _ = fmt.Fprintln(c.out, "  - If enabled, PITR stops. Re-enable it and take a fresh physical snapshot after restore.")
		_, _ = fmt.Fprintln(c.out, "  - Its port, resources, image and parameter group are set to the SNAPSHOT's,")
		_, _ = fmt.Fprintln(c.out, "    not whatever they are now (CPU and RAM fitted to this host if larger).")
		_, _ = fmt.Fprintln(c.out, "  - Its postgres password becomes the snapshot's. The archive carries only a")
		_, _ = fmt.Fprintln(c.out, "    hash, so the source's password is the only one that can still authenticate.")
		_, _ = fmt.Fprintln(c.out, "  - Other instances are untouched.")
		_, _ = fmt.Fprintln(c.out, "  - A physical restore empties UNLOGGED tables (crash-recovery semantics).")
		_, _ = fmt.Fprintln(c.out)

		confirmed, err := c.cliConfirm(fmt.Sprintf("Restore instance %q from this snapshot? [y/N]: ", instance))
		if err != nil {
			return err
		}
		if !confirmed {
			_, _ = fmt.Fprintln(c.out, "Cancelled")
			return nil
		}
	}

	body := map[string]any{"instance": instance}
	if err := c.addSnapshotArchiveSource(ctx, cmd, body, notes); err != nil {
		return err
	}

	if cmd.String("file") == "" {
		_, _ = fmt.Fprintf(notes, "\nFetching the snapshot archive if needed, then restoring %s (this may take a while)...\n", instance)
	} else {
		_, _ = fmt.Fprintf(notes, "\nRestoring %s (this may take a while)...\n", instance)
	}
	endpoint := "/api/snapshot/restore-instance"
	if target != "" {
		endpoint += "-to"
		body["to"] = target
	}
	resp, err := c.request("POST", endpoint, body)
	if err != nil {
		return err
	}

	if cmd.Bool("json") {
		_, _ = fmt.Fprintf(c.out, "%s\n", resp)
		return nil
	}

	var result snapshotRestoreInstanceResult
	if err := json.Unmarshal(resp, &result); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}

	verb := "Restored"
	if result.Created {
		verb = "Created and restored"
	}
	_, _ = fmt.Fprintf(c.out, "\n%s instance %s\n", verb, result.Instance)
	if result.RecoveredTo != "" {
		if result.SnapshotID > 0 {
			_, _ = fmt.Fprintf(c.out, "  PITR base snapshot #%d\n", result.SnapshotID)
		}
		_, _ = fmt.Fprintf(c.out, "  Recovered through %s\n", result.RecoveredTo)
	}
	if result.PITRDisabled {
		_, _ = fmt.Fprintf(c.out, "  PITR stopped. Run oddk pitr enable %s and take a new physical snapshot.\n", result.Instance)
	}
	_, _ = fmt.Fprintf(c.out, "  Databases: %d\n", result.Databases)
	_, _ = fmt.Fprintf(c.out, "  Config:    port %d, %d CPU, %d MB, image %s\n",
		result.Port, result.CPUCores, result.RAMMB, result.Image)
	if result.Resized != "" {
		_, _ = fmt.Fprintf(c.out, "  Resized:   %s to fit this host\n", result.Resized)
	}
	if result.Format != "" {
		_, _ = fmt.Fprintf(c.out, "  Format:    %s\n", describeSnapshotFormat(result.Format))
	}
	if result.SourceHost != "" {
		_, _ = fmt.Fprintf(c.out, "  Source:    %s (snapshot taken %s)\n", result.SourceHost, result.SnapshotAt)
	}
	c.printSnapshotArchiveOrigin(result.ArchiveOrigin)
	if result.FinalStatus == "stopped" {
		// A cold-captured instance comes back the way it was captured. Saying
		// nothing would read as a restore that failed to start the instance.
		_, _ = fmt.Fprintf(c.out,
			"\n  The instance was STOPPED when this snapshot was taken, so it has been\n"+
				"  restored, verified, and left stopped. Start it with: oddk instance start %s\n",
			result.Instance)
	}
	if result.PasswordChanged {
		// Anything holding the previous credential is now broken, so this cannot
		// be left to the documentation.
		_, _ = fmt.Fprintf(c.out,
			"\n⚠️  The postgres password is now the snapshot's. Re-read it with\n"+
				"   'oddk instance get-postgres-password %s' and update anything that stored it.\n",
			result.Instance)
	}

	return nil
}

type snapshotRestoreDatabaseResult struct {
	Instance          string                 `json:"instance"`
	SourceInstance    string                 `json:"sourceInstance"`
	SourceDatabase    string                 `json:"sourceDatabase"`
	TargetDatabase    string                 `json:"targetDatabase"`
	Format            string                 `json:"format"`
	SourceHost        string                 `json:"sourceHost"`
	SnapshotAt        string                 `json:"snapshotAt"`
	SkippedGrantRoles []string               `json:"skippedGrantRoles"`
	Warnings          []string               `json:"warnings"`
	ArchiveOrigin     *snapshotArchiveOrigin `json:"archiveOrigin"`
}

// snapshotRestoreDatabaseAction restores ONE database out of a snapshot into a
// live instance, as a new database.
//
// The prompt spells out what does NOT happen, because the operator reaching
// for this is choosing it over restore-instance precisely for that, and the
// two commands differ by one word.
func (c *Client) snapshotRestoreDatabaseAction(ctx context.Context, cmd *cli.Command) error {
	instance := cmd.String("instance")
	database := cmd.String("database")
	restoreAs := cmd.String("restore-as")
	fromInstance := cmd.String("from-instance")
	if instance == "" || database == "" {
		return fmt.Errorf("--instance and --database are required")
	}
	if fromInstance == instance {
		fromInstance = ""
	}
	sourceDesc, err := describeSnapshotArchiveSource(cmd)
	if err != nil {
		return err
	}
	if err := requireYesForJSON(cmd); err != nil {
		return err
	}
	notes := c.notesWriter(cmd.Bool("json"))
	target := database
	if restoreAs != "" {
		target = restoreAs
	}

	if !cmd.Bool("yes") {
		source := instance
		if fromInstance != "" {
			source = fromInstance
		}
		_, _ = fmt.Fprintf(c.out, "About to restore database %q of instance %q from %s", database, source, sourceDesc)
		if fromInstance != "" {
			_, _ = fmt.Fprintf(c.out, " into instance %q", instance)
		}
		if restoreAs != "" {
			_, _ = fmt.Fprintf(c.out, " as %q", restoreAs)
		}
		_, _ = fmt.Fprint(c.out, "\n\n")
		_, _ = fmt.Fprintf(c.out, "  - Creates database %q on %s. It must not exist yet; nothing is overwritten.\n", target, instance)
		_, _ = fmt.Fprintln(c.out, "  - The instance's other databases, roles, password and configuration are")
		_, _ = fmt.Fprintln(c.out, "    untouched, and it keeps serving throughout.")
		_, _ = fmt.Fprintln(c.out, "  - Objects come back owned by postgres, without object privileges; re-grant")
		_, _ = fmt.Fprintln(c.out, "    what your application needs (e.g. 'oddk instance add-db-user ... --owner').")
		_, _ = fmt.Fprintln(c.out, "  - From a physical snapshot, the instance's copy is started as an isolated")
		_, _ = fmt.Fprintln(c.out, "    scratch cluster first: that needs free disk for the whole cluster, and")
		_, _ = fmt.Fprintln(c.out, "    UNLOGGED tables come back empty.")
		_, _ = fmt.Fprintln(c.out)

		confirmed, err := c.cliConfirm(fmt.Sprintf("Restore database %q into %q? [y/N]: ", target, instance))
		if err != nil {
			return err
		}
		if !confirmed {
			_, _ = fmt.Fprintln(c.out, "Cancelled")
			return nil
		}
	}

	body := map[string]any{"instance": instance, "database": database}
	if restoreAs != "" {
		body["restoreAs"] = restoreAs
	}
	if fromInstance != "" {
		body["fromInstance"] = fromInstance
	}
	if err := c.addSnapshotArchiveSource(ctx, cmd, body, notes); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(notes, "\nRestoring %s into %s (this may take a while)...\n", target, instance)
	resp, err := c.request("POST", "/api/snapshot/restore-database", body)
	if err != nil {
		return err
	}
	if cmd.Bool("json") {
		_, _ = fmt.Fprintf(c.out, "%s\n", resp)
		return nil
	}

	var result snapshotRestoreDatabaseResult
	if err := json.Unmarshal(resp, &result); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}
	_, _ = fmt.Fprintf(c.out, "\nRestored database %s on instance %s\n", result.TargetDatabase, result.Instance)
	if result.SourceInstance != "" && result.SourceInstance != result.Instance {
		_, _ = fmt.Fprintf(c.out, "  From:      database %s of instance %s in the snapshot\n", result.SourceDatabase, result.SourceInstance)
	} else if result.TargetDatabase != result.SourceDatabase {
		_, _ = fmt.Fprintf(c.out, "  From:      database %s in the snapshot\n", result.SourceDatabase)
	}
	if result.Format != "" {
		_, _ = fmt.Fprintf(c.out, "  Format:    %s\n", describeSnapshotFormat(result.Format))
	}
	if result.SourceHost != "" {
		_, _ = fmt.Fprintf(c.out, "  Source:    %s (snapshot taken %s)\n", result.SourceHost, result.SnapshotAt)
	}
	c.printSnapshotArchiveOrigin(result.ArchiveOrigin)
	for _, w := range result.Warnings {
		_, _ = fmt.Fprintf(c.out, "\n⚠️  %s\n", w)
	}
	if len(result.SkippedGrantRoles) > 0 {
		_, _ = fmt.Fprintf(c.out,
			"\n⚠️  CREATE on the database was granted to roles that do not exist here, so it was\n"+
				"   not replayed for: %s\n", strings.Join(result.SkippedGrantRoles, ", "))
	}
	return nil
}

// notesWriter is where a command's progress lines and advisories go: stdout
// normally, stderr under --json, where stdout must carry nothing but the JSON
// document. A script parsing a restore's output used to fail AFTER the restore
// had happened — and a naive retry of restore-database is then refused (the
// database exists), while one of restore-instance rebuilds the instance again.
func (c *Client) notesWriter(jsonMode bool) io.Writer {
	if jsonMode {
		return os.Stderr
	}
	return c.out
}

// requireYesForJSON refuses --json without --yes: the confirmation prompt is
// interactive and would land on the same stdout the JSON does. Same rule as
// migrate-from-backups and dangerously-drop-all.
func requireYesForJSON(cmd *cli.Command) error {
	if cmd.Bool("json") && !cmd.Bool("yes") {
		return fmt.Errorf("--json requires --yes (the confirmation prompt would corrupt the JSON output)")
	}
	return nil
}

// describeSnapshotArchiveSource validates the archive-selection flags shared
// by restore-instance and restore-database and describes the choice for the
// confirmation prompt. It resolves nothing: that happens after the prompt.
func describeSnapshotArchiveSource(cmd *cli.Command) (string, error) {
	archivePath := cmd.String("file")
	snapshotID := cmd.Int("id")
	s3URI := cmd.String("s3-uri")
	if cmd.IsSet("id") && snapshotID <= 0 || cmd.IsSet("file") && archivePath == "" || cmd.IsSet("s3-uri") && s3URI == "" {
		return "", fmt.Errorf("provide a positive --id or a nonempty --file or --s3-uri")
	}
	sources := 0
	for _, set := range []bool{archivePath != "", snapshotID != 0, s3URI != ""} {
		if set {
			sources++
		}
	}
	auto := cmd.Name == "restore-instance" && cmd.IsSet("to") && !cmd.IsSet("file") && !cmd.IsSet("id") && !cmd.IsSet("s3-uri")
	if sources != 1 && !auto {
		return "", fmt.Errorf("exactly one of --file, --id or --s3-uri is required (the snapshot to restore from)")
	}
	if s3URI == "" && (cmd.String("region") != "" || cmd.String("endpoint") != "" || cmd.String("aws-profile") != "") {
		return "", fmt.Errorf("--region, --endpoint and --aws-profile are only meaningful with --s3-uri")
	}
	switch {
	case auto:
		if cmd.IsSet("master-key") {
			return "", fmt.Errorf("--master-key requires an explicit archive")
		}
		return "the latest catalogued PITR base covering the target", nil
	case snapshotID != 0:
		return fmt.Sprintf("snapshot id %d (this host's catalogue)", snapshotID), nil
	case s3URI != "":
		return s3URI, nil
	default:
		return archivePath, nil
	}
}

// addSnapshotArchiveSource writes the archive selection into a restore
// request body. For --s3-uri it resolves this shell's ambient AWS credentials,
// which is why it runs only after the operator has confirmed.
func (c *Client) addSnapshotArchiveSource(ctx context.Context, cmd *cli.Command, body map[string]any, notes io.Writer) error {
	switch {
	case cmd.String("file") != "":
		body["filePath"] = cmd.String("file")
	case cmd.Int("id") != 0:
		body["snapshotId"] = cmd.Int("id")
	case cmd.String("s3-uri") != "":
		body["s3Uri"] = cmd.String("s3-uri")
		// Best-effort: attach this shell's resolved ambient credentials so the
		// daemon can reach a bucket its offsite settings do not cover. An empty
		// shell attaches nothing — the daemon's rung order (offsite settings →
		// request → its own instance role) decides what authenticates.
		creds, resolvedRegion, err := c.resolveAmbientAWSCredentials(ctx, cmd.String("aws-profile"), notes)
		if err != nil {
			return err
		}
		if creds != nil {
			body["credentials"] = creds
			c.warnIfRemoteDaemonCreds(notes)
		}
		region := cmd.String("region")
		if region == "" {
			region = resolvedRegion
		}
		if region != "" {
			body["region"] = region
		}
		if endpoint := cmd.String("endpoint"); endpoint != "" {
			body["endpoint"] = endpoint
		}
	}
	if key := cmd.String("master-key"); key != "" {
		body["masterKeyPath"] = key
	}
	return nil
}

// printSnapshotArchiveOrigin reports where a restore's archive came from.
func (c *Client) printSnapshotArchiveOrigin(o *snapshotArchiveOrigin) {
	if o == nil {
		return
	}
	switch o.Kind {
	case "catalogue-downloaded":
		_, _ = fmt.Fprintf(c.out, "  Archive:   downloaded from S3 (%s) to %s — now the snapshot's local copy\n",
			humanSize(o.DownloadedBytes), o.Path)
	case "s3-download":
		_, _ = fmt.Fprintf(c.out, "  Archive:   downloaded from S3 (%s) to %s\n"+
			"             (kept for further restores; the daemon prunes it after 7 days)\n",
			humanSize(o.DownloadedBytes), o.Path)
	case "s3-cached":
		_, _ = fmt.Fprintf(c.out, "  Archive:   reused previously downloaded copy at %s\n"+
			"             (kept for further restores; the daemon prunes it after 7 days)\n", o.Path)
	}
}

// snapshotApplyAction rebuilds this host from a snapshot.
//
// Unlike every other CLI command this does NOT talk to the daemon: disaster
// recovery has to work when the daemon cannot start, which is frequently why
// the operator is here. It follows the `oddk auth` precedent of opening the
// data dir directly, and so must run as the data-dir owner.
func (c *Client) snapshotApplyAction(ctx context.Context, cmd *cli.Command) error {
	archivePath := cmd.String("file")
	s3URI := cmd.String("s3-uri")
	masterKeyPath := cmd.String("master-key")
	if (archivePath == "") == (s3URI == "") {
		return fmt.Errorf("exactly one of --file or --s3-uri is required (the snapshot to apply)")
	}
	if s3URI == "" && (cmd.String("region") != "" || cmd.String("endpoint") != "" || cmd.String("aws-profile") != "") {
		return fmt.Errorf("--region, --endpoint and --aws-profile are only meaningful with --s3-uri")
	}
	if masterKeyPath == "" {
		return fmt.Errorf("--master-key is required: without the source host's master.key, the restored clusters would have a postgres password ODDK cannot recover")
	}

	dataDir, err := resolveLocalDataDir(cmd)
	if err != nil {
		return err
	}
	backupDir, err := resolveLocalBackupDir(cmd, dataDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(backupDir, 0o750); err != nil {
		return fmt.Errorf("create backup dir: %w", err)
	}

	// Fetch from S3 before anything else: this process's ambient AWS
	// credential chain (env vars, profile, EC2 instance role) is the authority
	// — a DR host has no daemon, no offsite settings and no catalogue, which is
	// exactly why the download lives here. The archive lands in the managed
	// downloads area, additively; a matching previous download is reused.
	var fetched *operations.FetchResult
	if s3URI != "" {
		fetch, err := operations.FetchSnapshotForApply(ctx, &operations.RemoteSnapshotSpec{
			URI:      s3URI,
			Region:   cmd.String("region"),
			Endpoint: cmd.String("endpoint"),
			Profile:  cmd.String("aws-profile"),
		}, masterKeyPath, backupDir, c.out)
		if err != nil {
			return err
		}
		fetched = fetch
		archivePath = fetch.Path
		if fetch.Reused {
			_, _ = fmt.Fprintf(c.out, "Reusing previously downloaded archive at %s (size matches S3)\n", fetch.Path)
		} else {
			_, _ = fmt.Fprintf(c.out, "Downloaded %s (%s) to %s\n", s3URI, humanSize(fetch.Size), fetch.Path)
		}
	}

	dockerClient, err := docker.NewClient()
	if err != nil {
		return wrapApplyS3Retry(fmt.Errorf("connect to Docker: %w", err), fetched)
	}

	// Image pulls happen in preflight and can take minutes on a DR host, so
	// render Docker's layer progress rather than appearing to hang.
	pullProgress, closePullProgress := c.dockerProgressWriter()
	defer closePullProgress()

	params := &operations.SnapshotApplyParams{
		ArchivePath:   archivePath,
		MasterKeyPath: masterKeyPath,
		DataDir:       dataDir,
		BackupDir:     backupDir,
		DaemonPort:    cmd.Int("daemon-port"),
		Docker:        dockerClient,
		Progress:      c.out,
		PullProgress:  pullProgress,

		NoPauseSchedules: cmd.Bool("no-pause-schedules"),
	}

	_, _ = fmt.Fprintln(c.out, "Reading snapshot...")
	plan, preflightErr := operations.PreflightSnapshotApply(ctx, params)
	defer plan.Cleanup()

	if plan.Manifest != nil {
		_, _ = fmt.Fprintf(c.out, "  Created:   %s by oddk %s on %s\n",
			plan.Manifest.CreatedAt.Format("2006-01-02 15:04:05 UTC"),
			plan.Manifest.OddkVersion, plan.Manifest.SourceHost)
		_, _ = fmt.Fprintf(c.out, "  Instances: %s\n", describeSnapshotInstances(plan.Manifest))
	}

	closePullProgress()

	_, _ = fmt.Fprintln(c.out, "\nPreflight:")
	for _, check := range plan.Checks {
		glyph := glyphOK
		if !check.OK {
			glyph = glyphBad
		}
		if check.Detail != "" {
			_, _ = fmt.Fprintf(c.out, "  %s %s (%s)\n", glyph, check.Label, check.Detail)
		} else {
			_, _ = fmt.Fprintf(c.out, "  %s %s\n", glyph, check.Label)
		}
	}
	if preflightErr != nil {
		return wrapApplyS3Retry(preflightErr, fetched)
	}

	if !cmd.Bool("yes") {
		_, _ = fmt.Fprintln(c.out, "\nAbout to apply this snapshot to this host.")
		_, _ = fmt.Fprintln(c.out)
		_, _ = fmt.Fprintln(c.out, "  - This REPLACES the entire ODDK deployment here: oddk.db, master.key and all")
		_, _ = fmt.Fprintln(c.out, "    instance data.")
		_, _ = fmt.Fprintln(c.out, "  - Physical restores empty UNLOGGED tables (crash-recovery semantics).")
		if cmd.Bool("no-pause-schedules") {
			_, _ = fmt.Fprintln(c.out, "  - --no-pause-schedules: the restored schedules will NOT be paused. They keep")
			_, _ = fmt.Fprintln(c.out, "    the source's offsite settings, so this host will upload into the SOURCE's")
			_, _ = fmt.Fprintln(c.out, "    bucket and run retention against it — deleting archives the source still")
			_, _ = fmt.Fprintln(c.out, "    catalogues. Correct only if the source host is gone. If it is still live,")
			_, _ = fmt.Fprintln(c.out, "    press N and re-run without this flag.")
		} else {
			_, _ = fmt.Fprintln(c.out, "  - The restored schedules are PAUSED automatically. They keep the source's")
			_, _ = fmt.Fprintln(c.out, "    offsite settings, so running them here would write to — and expire")
			_, _ = fmt.Fprintln(c.out, "    objects from — the same bucket the source may still be using. Nothing")
			_, _ = fmt.Fprintln(c.out, "    is scheduled here until you resume them.")
		}
		if len(plan.PulledImages) > 0 {
			_, _ = fmt.Fprintf(c.out, "  - No ODDK state has been modified yet. (%d Docker image(s) were pulled\n    above; that is additive and safe to leave behind.)\n", len(plan.PulledImages))
		} else {
			_, _ = fmt.Fprintln(c.out, "  - Nothing has been modified yet; everything above was read-only.")
		}
		if fetched != nil {
			_, _ = fmt.Fprintf(c.out, "  - The downloaded archive at %s is additive too;\n    it is kept for retries and pruned after 7 days.\n", fetched.Path)
		}
		_, _ = fmt.Fprintln(c.out)

		confirmed, err := c.cliConfirm("Proceed with applying snapshot to this host? [y/N]: ")
		if err != nil {
			return err
		}
		if !confirmed {
			_, _ = fmt.Fprintln(c.out, "Cancelled")
			return nil
		}
	}

	_, _ = fmt.Fprintln(c.out, "\nInstalling configuration...")
	result, err := operations.ExecuteSnapshotApply(ctx, plan, c.out)
	if err != nil {
		return wrapApplyS3Retry(err, fetched)
	}

	_, _ = fmt.Fprintln(c.out, "\nSnapshot applied.")
	_, _ = fmt.Fprintf(c.out, "Instances: %d restored, %d configuration-only\n",
		len(result.Restored), len(result.ConfigOnly))
	_, _ = fmt.Fprintln(c.out, "Next: start the daemon (systemctl start oddk), then run 'oddk checklist'.")

	if result.SchedulesLeftRunning {
		_, _ = fmt.Fprintln(c.out,
			"\n⚠️  SCHEDULES WERE NOT PAUSED (--no-pause-schedules).\n"+
				"   This host now runs the snapshot's schedules against the snapshot's offsite\n"+
				"   settings — the SOURCE host's bucket. If that host is still live, its archives\n"+
				"   will be overwritten and expired by this one. Stop it now, or repoint this host\n"+
				"   at its own bucket with 'oddk offsite apply' before the next scheduled run.\n"+
				"\n"+
				"   To suspend them after the fact:\n"+
				"     oddk snapshot setup-cron --pause\n"+
				"     oddk backup setup-cron --instance <name> --pause   # per instance")
	}

	if result.SnapshotCronPaused || result.BackupCronsPaused > 0 {
		_, _ = fmt.Fprintf(c.out,
			"\n⚠️  SCHEDULES ARE PAUSED: %s.\n"+
				"   This host is therefore NOT protecting itself — no snapshots will be taken\n"+
				"   until you resume. That is deliberate: the restored offsite settings point at\n"+
				"   the SOURCE host's bucket, and an unpaused restore would upload into it and\n"+
				"   run retention against it, deleting archives the source still catalogues.\n"+
				"\n"+
				"   If this host REPLACES a dead source, resume now:\n",
			operations.DescribeScheduleSet(result.SnapshotCronPaused, result.BackupCronsPaused))
		if result.SnapshotCronPaused {
			_, _ = fmt.Fprintln(c.out, "     oddk snapshot setup-cron --resume")
		}
		if result.BackupCronsPaused > 0 {
			_, _ = fmt.Fprintln(c.out, "     oddk backup setup-cron --instance <name> --resume   # per instance")
		}
		_, _ = fmt.Fprintln(c.out, "\n   If the source is STILL LIVE (rehearsal or staged migration), leave them")
		_, _ = fmt.Fprintln(c.out, "   paused, or point this host at its own bucket with 'oddk offsite apply'.")
		_, _ = fmt.Fprintln(c.out, "   'oddk checklist' reports a paused schedule as a problem until it is resumed.")
	}

	if len(result.ConfigOnly) > 0 {
		_, _ = fmt.Fprintf(c.out,
			"\n⚠️  These instances held NO data in the snapshot and were left in 'error' with no\n"+
				"   cluster: %s\n"+
				"   Do not destroy and recreate them — that would build an empty healthy cluster.\n"+
				"   Restore from a per-instance backup if you have one; otherwise treat them as\n"+
				"   new instances to provision.\n",
			strings.Join(result.ConfigOnly, ", "))
	}
	if result.BackupsRepointed > 0 || result.BackupsLocalCleared > 0 {
		_, _ = fmt.Fprintf(c.out, "\nBackup catalogue: %d record(s) re-pointed to this host, %d had no local copy here.\n",
			result.BackupsRepointed, result.BackupsLocalCleared)
	}
	if result.BackupsDangling > 0 {
		_, _ = fmt.Fprintf(c.out,
			"\n⚠️  %d backup record(s) now reference neither a local nor an offsite copy and will be\n"+
				"   dropped from the catalogue when the daemon starts. If you intend to copy the old\n"+
				"   host's backup directory across, do it BEFORE starting the daemon and re-run apply,\n"+
				"   or those records are lost (the backup files themselves are untouched).\n",
			result.BackupsDangling)
	}
	if result.SnapshotsRepointed > 0 || result.SnapshotsLocalCleared > 0 {
		_, _ = fmt.Fprintf(c.out, "\nSnapshot catalogue: %d record(s) re-pointed to this host, %d had no local copy here.\n",
			result.SnapshotsRepointed, result.SnapshotsLocalCleared)
	}
	if result.SnapshotsDangling > 0 {
		// Reported for the same reason as the backup count: these are silently
		// wrong otherwise, and the operator is the only one who can fix them by
		// copying the old host's archives across.
		_, _ = fmt.Fprintf(c.out,
			"\n⚠️  %d snapshot record(s) reference neither a local nor an offsite copy. The archives\n"+
				"   are not on this host. Copy the old host's backup directory across and re-run apply,\n"+
				"   or those snapshots are unreachable (the records remain, pointing at nothing).\n",
			result.SnapshotsDangling)
	}
	if result.TokensReplaced {
		_, _ = fmt.Fprintf(c.out,
			"\n⚠️  Auth tokens were replaced by the source host's. Any token minted on THIS host\n"+
				"   no longer works; the source host's existing ~/.config/oddk/cli.json does.\n")
	}
	if result.ReplacedKeyAs != "" {
		_, _ = fmt.Fprintf(c.out, "\nPrevious master.key saved as %s\n", filepath.Base(result.ReplacedKeyAs))
	}
	if result.ReplacedDBAs != "" {
		_, _ = fmt.Fprintf(c.out, "Previous oddk.db saved as %s\n", filepath.Base(result.ReplacedDBAs))
	}

	return nil
}

// wrapApplyS3Retry appends the retry story to an apply failure when the
// archive was fetched from S3: the download survives the failure, so the
// retry must not pay for it again — and the operator should know that.
func wrapApplyS3Retry(err error, fetched *operations.FetchResult) error {
	if err == nil || fetched == nil {
		return err
	}
	return fmt.Errorf("%w\n\nThe downloaded archive remains at %s;\nre-running with the same --s3-uri reuses it, or pass it directly with --file", err, fetched.Path)
}

// snapshotListRemoteAction lists snapshot archives in S3 — the BUCKET's truth,
// as opposed to `snapshot list`, which is this host's catalogue.
//
// Zero-arg: the daemon lists its configured offsite bucket (it holds the
// credentials). With an s3:// URI: fully local, using this shell's ambient
// AWS credentials — no daemon and no token, which is exactly what a
// disaster-recovery host has before `snapshot apply`.
func (c *Client) snapshotListRemoteAction(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() > 1 {
		return fmt.Errorf("usage: oddk snapshot list-remote [s3://bucket[/path]]")
	}

	if cmd.Args().Len() == 0 {
		if cmd.String("region") != "" || cmd.String("endpoint") != "" || cmd.String("aws-profile") != "" || cmd.Bool("all") {
			return fmt.Errorf("--region, --endpoint, --aws-profile and --all apply to the direct s3:// form; without a URI the daemon lists its configured offsite bucket")
		}
		resp, err := c.request("GET", "/api/snapshots/remote", nil)
		if err != nil {
			return err
		}
		if cmd.Bool("json") {
			_, _ = fmt.Fprintf(c.out, "%s\n", resp)
			return nil
		}
		var listing struct {
			Bucket    string                            `json:"bucket"`
			Prefix    string                            `json:"prefix"`
			Objects   []operations.RemoteSnapshotObject `json:"objects"`
			Truncated bool                              `json:"truncated"`
		}
		if err := json.Unmarshal(resp, &listing); err != nil {
			return fmt.Errorf("parse response: %w", err)
		}
		c.printRemoteSnapshots(listing.Bucket, listing.Prefix, listing.Objects, listing.Truncated)
		return nil
	}

	uri := cmd.Args().First()
	bucket, prefix, err := s3service.ParseS3BucketURI(uri)
	if err != nil {
		return err
	}
	// ODDK uploads snapshots under <bucketPath>*snapshots*/<date>/<file>; the
	// layout segment is ODDK's own invariant, so append it rather than making
	// every operator remember it. --all lists the given path as-is.
	if !cmd.Bool("all") && !strings.Contains(prefix, operations.SnapshotS3Prefix) {
		if prefix != "" && !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		prefix += operations.SnapshotS3Prefix + "/"
	}

	client, err := s3service.NewClientAmbient(ctx, s3service.Target{
		Bucket:   bucket,
		Region:   cmd.String("region"),
		Endpoint: cmd.String("endpoint"),
	}, cmd.String("aws-profile"))
	if err != nil {
		return fmt.Errorf("%w\nSet AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY, configure a profile (--aws-profile or AWS_PROFILE), or run on a host with an EC2 instance role", err)
	}

	objects, truncated, err := operations.ListRemoteSnapshots(ctx, client, bucket, prefix)
	if err != nil {
		return err
	}

	if cmd.Bool("json") {
		data, err := json.Marshal(map[string]any{
			"bucket": bucket, "prefix": prefix, "objects": objects, "truncated": truncated,
		})
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(c.out, "%s\n", data)
		return nil
	}
	c.printRemoteSnapshots(bucket, prefix, objects, truncated)
	return nil
}

func (c *Client) printRemoteSnapshots(bucket, prefix string, objects []operations.RemoteSnapshotObject, truncated bool) {
	if len(objects) == 0 {
		_, _ = fmt.Fprintf(c.out, "No snapshot objects under s3://%s/%s\n", bucket, prefix)
		return
	}

	w := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "LAST MODIFIED\tSIZE\tURI")
	for _, o := range objects {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n",
			o.LastModified.UTC().Format("2006-01-02 15:04"), humanSize(o.Size), o.URI)
	}
	_ = w.Flush()
	if truncated {
		_, _ = fmt.Fprintf(c.out, "(listing truncated at %d objects; narrow the path)\n", operations.MaxRemoteSnapshotListing)
	}

	// The listing exists to be acted on; hand over the exact next commands.
	_, _ = fmt.Fprintln(c.out)
	_, _ = fmt.Fprintln(c.out, "Restore one instance:  oddk snapshot restore-instance --instance <name> --s3-uri <uri>")
	_, _ = fmt.Fprintln(c.out, "Rebuild a whole host:  oddk snapshot apply --s3-uri <uri> --master-key <path>")
}

// describeSnapshotInstances renders the manifest's instance inventory,
// flagging configuration-only entries up front so the operator sees before
// confirming that some instances carry no data.
func describeSnapshotInstances(manifest *operations.SnapshotManifest) string {
	if len(manifest.Instances) == 0 {
		return "(none)"
	}
	parts := make([]string, 0, len(manifest.Instances))
	for _, inst := range manifest.Instances {
		if inst.HasData {
			parts = append(parts, fmt.Sprintf("%s (pg%s)", inst.Name, inst.Version))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s (pg%s, configuration-only)", inst.Name, inst.Version))
	}
	return strings.Join(parts, ", ")
}

// dockerProgressWriter returns a writer that renders raw Docker JSON progress
// frames to c.out — layer bars on a terminal, plain status lines otherwise —
// and a function that flushes and stops it. Safe to call the closer twice.
//
// The daemon-backed commands get this rendering from streamProgress over HTTP;
// 'snapshot apply' runs daemon-less, so it renders the frames itself.
func (c *Client) dockerProgressWriter() (io.Writer, func()) {
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fd, isTerm := term.GetFdInfo(c.out)
		_ = jsonmessage.DisplayJSONMessagesStream(pr, c.out, fd, isTerm, nil)
	}()

	var once sync.Once
	return pw, func() {
		once.Do(func() {
			_ = pw.Close()
			<-done
		})
	}
}

// snapshotDecryptAction is `oddk snapshot decrypt`: local, daemon-less, so an
// operator can get at an archive's contents — or hand the stock age CLI the
// key — on a host where ODDK itself is not running.
func (c *Client) snapshotDecryptAction(_ context.Context, cmd *cli.Command) error {
	key, err := crypto.ReadKeyFileAt(cmd.String("master-key"))
	if err != nil {
		return err
	}
	archiveKey, err := crypto.NewArchiveKey(key)
	if err != nil {
		return err
	}

	if cmd.Bool("print-age-identity") {
		if cmd.String("file") != "" || cmd.String("out") != "" {
			return fmt.Errorf("--print-age-identity takes only --master-key")
		}
		// stdout carries only the secret, so `> identity.txt` captures exactly
		// what age -i reads; the warning goes to stderr.
		_, _ = fmt.Fprintf(os.Stderr, "This age secret decrypts every archive written with master key %s. Treat it like master.key itself:\n"+
			"redirect it under umask 077 (a plain '> file' is world-readable with the usual umask 022), and delete it when done.\n", archiveKey.ID())
		_, _ = fmt.Fprintf(c.out, "# ODDK archive key for master key %s\n%s\n", archiveKey.ID(), archiveKey.AgeSecret())
		return nil
	}

	archivePath := cmd.String("file")
	if archivePath == "" {
		return fmt.Errorf("--file is required (or --print-age-identity)")
	}
	out := cmd.String("out")
	if out == "" {
		trimmed, ok := strings.CutSuffix(archivePath, ".age")
		if !ok {
			return fmt.Errorf("%s does not end in .age; pass --out", archivePath)
		}
		out = trimmed
	}
	_, _ = fmt.Fprintf(c.out, "Verifying and decrypting %s (master key %s)...\n", archivePath, archiveKey.ID())
	if err := compression.NewCompressor(archiveKey).DecryptTo(archivePath, out); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(c.out, "Wrote %s (mode 0600). It holds every database's contents in the clear: delete it when done.\n", out)
	return nil
}
