package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/andrianbdn/oddk/internal/store/pitr"
	"github.com/andrianbdn/oddk/internal/util"
)

func pitrCommands(client *Client) *cli.Command {
	cmd := &cli.Command{Name: "pitr", Usage: "Manage continuous WAL archiving for point-in-time recovery"}
	for _, action := range []struct{ name, usage string }{
		{"enable", "Enable archiving from the next running physical snapshot"},
		{"status", "Show WAL coverage and shipping problems"},
		{"flush", "Commit a heartbeat, switch WAL and archive through it now"},
		{"disable", "Stop archiving and retain WAL needed by existing snapshots"},
	} {
		sub := &cli.Command{
			Name: action.name, Usage: action.usage, ArgsUsage: "<instance>",
			Flags:  []cli.Flag{&cli.BoolFlag{Name: "json", Usage: "Output as JSON"}},
			Action: client.pitrAction,
		}
		if action.name == "enable" {
			sub.Flags = append(sub.Flags, &cli.StringFlag{Name: "archive-interval", Usage: "Force a WAL switch every 1m to 1h (default 5m). Set explicitly to update an active stream."})
		}
		cmd.Commands = append(cmd.Commands, sub)
	}
	return cmd
}

func describePITR(st *pitr.Status) string {
	if st == nil {
		return "disabled"
	}
	if st.BaseID == 0 {
		return st.Problem
	}
	if st.Through.IsZero() || st.Through.Before(st.BaseFrom) {
		if st.Problem != "" {
			return st.Problem
		}
		return fmt.Sprintf("base #%d, awaiting first WAL heartbeat", st.BaseID)
	}
	detail := fmt.Sprintf("base #%d from %s, WAL through %s (%ds lag)", st.BaseID, st.BaseFrom.UTC().Format(time.RFC3339Nano), st.Through.UTC().Format(time.RFC3339Nano), st.LagSeconds)
	if st.Problem != "" {
		return detail + " — " + st.Problem
	}
	if st.Offsite {
		if st.UploadedThrough.IsZero() {
			return detail + ", awaiting S3 upload"
		}
		detail += ", S3 through " + st.UploadedThrough.UTC().Format(time.RFC3339Nano)
	}
	return detail
}

func (c *Client) pitrAction(_ context.Context, cmd *cli.Command) error {
	name := cmd.Args().First()
	if cmd.NArg() != 1 {
		return fmt.Errorf("provide one instance name")
	}
	if err := util.ValidateInstanceName(name); err != nil {
		return err
	}
	method, url := "GET", "/api/rdbms/"+name+"/pitr"
	if cmd.Name != "status" {
		method = "POST"
		url += "/" + cmd.Name
	}
	var body any
	if cmd.Name == "enable" && cmd.IsSet("archive-interval") {
		value := cmd.String("archive-interval")
		if _, err := pitr.ParseArchiveInterval(value); err != nil {
			return err
		}
		// A pre-interval daemon ignores the body of "enable". Use an
		// action it will reject instead of silently changing the policy.
		url += "-with-interval"
		body = map[string]string{"archiveInterval": value}
	}
	raw, err := c.request(method, url, body)
	if err != nil {
		return err
	}
	if cmd.Bool("json") {
		_, _ = fmt.Fprintf(c.out, "%s\n", raw)
		return nil
	}
	var result struct {
		Status *pitr.Status `json:"status"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return err
	}
	st := result.Status
	switch {
	case cmd.Name == "enable":
		_, _ = fmt.Fprintf(c.out, "PITR enabled for %s.\n", name)
		if st == nil || st.BaseID == 0 {
			_, _ = fmt.Fprintln(c.out, "Run oddk snapshot make to start coverage.")
		}
	case cmd.Name == "status" && st != nil && st.Usage != nil:
		c.printPITRStatus(name, st)
		return nil
	default:
		_, _ = fmt.Fprintf(c.out, "%s PITR — %s\n", name, describePITR(st))
	}
	if st != nil && st.ArchiveIntervalSeconds > 0 {
		_, _ = fmt.Fprintf(c.out, "Archive interval  %s\n", time.Duration(st.ArchiveIntervalSeconds)*time.Second)
	}
	return nil
}

func (c *Client) printPITRStatus(name string, st *pitr.Status) {
	stamp := func(t time.Time) string {
		if t.IsZero() {
			return "pending"
		}
		return t.UTC().Format(time.RFC3339Nano)
	}
	_, _ = fmt.Fprintf(c.out, "%s PITR enabled\n", name)
	if st.Problem != "" {
		_, _ = fmt.Fprintf(c.out, "Warning           %s\n", st.Problem)
	}
	_, _ = fmt.Fprintf(c.out, "Archive interval  %s\n", time.Duration(st.ArchiveIntervalSeconds)*time.Second)
	if st.BaseID != 0 {
		_, _ = fmt.Fprintf(c.out, "Latest base       #%d from %s\n", st.BaseID, stamp(st.BaseFrom))
		_, _ = fmt.Fprintf(c.out, "Recoverable from  %s\n", stamp(st.RecoverableFrom))
		_, _ = fmt.Fprintf(c.out, "WAL through       %s", stamp(st.Through))
		if !st.Through.IsZero() {
			_, _ = fmt.Fprintf(c.out, " (%ds lag)", st.LagSeconds)
		}
		_, _ = fmt.Fprintln(c.out)
	}
	if st.Offsite || !st.UploadedThrough.IsZero() {
		_, _ = fmt.Fprintf(c.out, "S3 through        %s\n", stamp(st.UploadedThrough))
	}
	u := st.Usage
	_, _ = fmt.Fprintf(c.out, "Retained          %s local, %s S3, %d pending uploads\n", humanSize(u.LocalBytes), humanSize(u.S3Bytes), u.PendingUploads)
	_, _ = fmt.Fprintf(c.out, "WAL over 24h      %s raw, %s compressed and encrypted", humanSize(u.RawBytes24h), humanSize(u.ArchiveBytes24h))
	if u.CompressionRatio24h > 0 {
		_, _ = fmt.Fprintf(c.out, " (%.1fx)", u.CompressionRatio24h)
	}
	_, _ = fmt.Fprintf(c.out, "\nS3 over 24h       %s in %d uploads\n", humanSize(u.UploadedBytes24h), u.Uploads24h)
}
