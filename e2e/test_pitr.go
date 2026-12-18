//go:build oddk_debug

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Two post-base commits, one timestamp between them. Exercise a mixed
// local/S3 replay and a DR restore with no local catalogue, key or WAL.
func testPITR(h *TestHarness) error {
	defer setHermeticAWSEnv(nil)()
	const name = "oddk-danger-funct-pitr"
	const port = 15507
	run := func(args ...string) error {
		out, err := h.runCLI(args...)
		if err != nil {
			return fmt.Errorf("%v: %w (%s)", args, err, out)
		}
		return nil
	}
	if err := run("create", "--name", name, "--version", "18", "--port", strconv.Itoa(port), "--cpu", "1", "--ram", "512M"); err != nil {
		return err
	}
	pass, err := h.getPasswordCLI(name, "--plain")
	if err != nil {
		return err
	}
	pass = strings.TrimSpace(pass)
	sql := func(stmt string) error { return h.execSQLAsUser(port, "postgres", "postgres", pass, stmt) }
	check := func(want int) error {
		got, err := countRows(port, "postgres", pass, "pitr_rows")
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("after recovery got %d rows, want %d", got, want)
		}
		return nil
	}
	if err := applyOffsiteFakeS3(h, "test-pitr", "site-a/"); err != nil {
		return err
	}
	if err := run("pitr", "enable", name); err != nil {
		return err
	}
	if err := sql("CREATE TABLE pitr_rows(id int primary key)"); err != nil {
		return err
	}
	// Keep committing across the backup stop point. The WAL streamer may
	// include part of the next segment, padded to its nominal file size.
	if err := sql("CREATE TABLE pitr_busy (id bigint)"); err != nil {
		return err
	}
	writer, err := pgConnect(port, "postgres", pass, "postgres")
	if err != nil {
		return err
	}
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		defer func() { _ = writer.Close(ctx) }()
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if _, err := writer.Exec(ctx, "INSERT INTO pitr_busy VALUES (txid_current())"); err != nil {
				done <- err
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	makeErr := run("snapshot", "make")
	close(stop)
	if err := <-done; err != nil {
		return fmt.Errorf("concurrent WAL writer: %w", err)
	}
	if makeErr != nil {
		return makeErr
	}
	if err := run("snapshot", "upload", "1"); err != nil {
		return err
	}
	records, err := listSnapshotRecords(h)
	if err != nil || len(records) != 1 {
		return fmt.Errorf("snapshot catalogue: %v %v", records, err)
	}
	if err := sql("INSERT INTO pitr_rows VALUES (1)"); err != nil {
		return err
	}
	// Keep the target in a later segment than the first post-base write.
	if err := sql("SELECT pg_switch_wal()"); err != nil {
		return err
	}
	target := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	if err := h.restartDaemon(); err != nil {
		return err
	}
	// Recovery after restart must work without a manual flush to start it.
	deadline := time.Now().Add(20 * time.Second)
	for {
		files, _ := filepath.Glob(filepath.Join(h.dataDir, "backups", "wal", "*", "*.age"))
		if len(files) > 0 {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("background archiver did not resume")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := sql("INSERT INTO pitr_rows VALUES (2)"); err != nil {
		return err
	}
	if err := run("pitr", "flush", name); err != nil {
		return err
	}
	if out, err := h.runCLI("checklist", "--json"); err != nil || !strings.Contains(out, "\"through\"") {
		return fmt.Errorf("missing PITR status: %s %v", out, err)
	}
	out, err := h.runCLI("pitr", "status", name, "--json")
	var status struct {
		Status struct {
			Interval        int `json:"archiveIntervalSeconds"`
			RecoverableFrom time.Time
			UploadedThrough time.Time
			Usage           struct{ LocalBytes, S3Bytes, RawBytes24h, ArchiveBytes24h, UploadedBytes24h, Uploads24h, PendingUploads int64 }
		}
	}
	if err != nil || json.Unmarshal([]byte(out), &status) != nil {
		return fmt.Errorf("status %s: %v", out, err)
	}
	u := status.Status.Usage
	if status.Status.Interval != 300 || status.Status.RecoverableFrom.IsZero() || status.Status.UploadedThrough.IsZero() ||
		u.LocalBytes == 0 || u.LocalBytes != u.S3Bytes || u.ArchiveBytes24h != u.LocalBytes ||
		u.UploadedBytes24h != u.S3Bytes || u.Uploads24h < 2 || u.RawBytes24h != u.Uploads24h*(16<<20) || u.PendingUploads != 0 {
		return fmt.Errorf("wrong WAL coverage or usage: %s", out)
	}
	if err := run("pitr", "enable", name, "--archive-interval", "2m"); err != nil {
		return err
	}
	if out, err := h.runCLI("pitr", "status", name); err != nil || !strings.Contains(out, "2m0s") || !strings.Contains(out, "#1 from") {
		return fmt.Errorf("changed active interval: %s %v", out, err)
	}
	local := []string{"snapshot", "restore-instance", "--instance", name, "--id", "1", "--yes", "--to", target}
	// Damage a local segment. Refusal must happen before live teardown.
	files, err := filepath.Glob(filepath.Join(h.dataDir, "backups", "wal", "*", "*.age"))
	if err != nil || len(files) < 2 {
		return fmt.Errorf("archived WAL missing: %v", err)
	}
	file := files[0]
	if err := os.WriteFile(file, []byte("damaged"), 0o600); err != nil {
		return err
	}
	if err := run(local...); err == nil || !strings.Contains(err.Error(), "required WAL") {
		return fmt.Errorf("expected damaged WAL refusal, got %v", err)
	}
	if err := check(2); err != nil {
		return err
	}
	// A newer base is too late for this target. Leave only the S3 copy of
	// the first base and its first segment, with the rest of the WAL local.
	if err := run("snapshot", "make"); err != nil {
		return err
	}
	if err := run("snapshot", "remove-local", "1", "--force"); err != nil {
		return err
	}
	if err := os.Remove(file); err != nil {
		return err
	}
	out, err = h.runCLI("snapshot", "restore-instance", "--instance", name, "--yes", "--to", target, "--json")
	var restored struct{ SnapshotID int }
	if err != nil || json.Unmarshal([]byte(out), &restored) != nil || restored.SnapshotID != 1 {
		return fmt.Errorf("automatic PITR restore: %s %v", out, err)
	}
	if err := check(1); err != nil {
		return err
	}
	if out, err := h.runCLI("pitr", "status", name); err != nil || !strings.Contains(out, "disabled") {
		return fmt.Errorf("old stream still active: %s %v", out, err)
	}
	if err := run("instance", "destroy", name, "--force"); err != nil {
		return err
	}
	if err := h.stopDaemon(); err != nil {
		return err
	}
	// Move the source state out of the new deployment's reach.
	parked := filepath.Join(h.dataDir, "source")
	if err := os.Mkdir(parked, 0o700); err != nil {
		return err
	}
	for _, file := range []string{"backups", "master.key", "oddk.db", "oddk.db-wal", "oddk.db-shm"} {
		if err := os.Rename(filepath.Join(h.dataDir, file), filepath.Join(parked, file)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := h.startDaemon(); err != nil {
		return err
	}
	h.authToken, err = h.server.MintToken()
	if err != nil {
		return err
	}
	cfg, err := json.Marshal(map[string]string{"daemonUrl": h.baseURL, "authToken": h.authToken})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(h.dataDir, ".oddk-cli.json"), cfg, 0o600); err != nil {
		return err
	}
	if err := run("snapshot", "restore-instance", "--instance", name, "--s3-uri", records[0].RemoteLocation, "--endpoint", h.fakeS3URL, "--master-key", filepath.Join(parked, "master.key"), "--yes", "--to", target); err != nil {
		return err
	}
	return check(1)
}
