package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"text/tabwriter"

	"github.com/urfave/cli/v3"

	"github.com/andrianbdn/oddk/internal/operations"
	"github.com/andrianbdn/oddk/internal/store/parameters"
	"github.com/andrianbdn/oddk/internal/version"
)

// BuildApp creates the CLI application with all commands and subcommands
func BuildApp(client *Client) *cli.Command {
	buildInfo := version.GetBuildInfo()

	return &cli.Command{
		Name:    "oddk",
		Usage:   "Opinionated Database Deployment Kit",
		Version: buildInfo.String(),
		Commands: []*cli.Command{
			daemonCommand(),
			authCommand(),
			pullCommand(client),
			createCommand(client),
			listCommand(client),
			checklistCommand(client),
			instanceCommands(client),
			notifyCommands(client),
			withBackupDeprecationNotices(backupCommands(client)),
			snapshotCommands(client),
			pitrCommands(client),
			cronCommands(client),
			parametersCommands(client),
			customKVCommands(client),
			offsiteCommands(client),
		},
	}
}

func daemonCommand() *cli.Command {
	return &cli.Command{
		Name:  "daemon",
		Usage: "Run the ODDK daemon",
		// Hidden from help: end users install via the script and run the daemon
		// under the dedicated service user via systemd. A user running `oddk
		// daemon` themselves just collides with that daemon (port busy) and
		// leaves stray data behind. Still runnable for the service/dev.
		Hidden: true,
		Flags: []cli.Flag{
			&cli.IntFlag{
				Name:  "port",
				Value: 5442,
				Usage: "Port to listen on",
			},
			&cli.StringFlag{
				Name:  "data-dir",
				Usage: "Data directory for SQLite database",
			},
			&cli.StringFlag{
				Name:  "backup-dir",
				Usage: "Directory for storing backups",
			},
			&cli.BoolFlag{
				Name:  "allow-remote",
				Usage: "Bind on all interfaces instead of loopback. Token transits cleartext HTTP — prefer SSH tunneling.",
			},
		},
		Action: daemonAction,
	}
}

// dataDirFlag is shared by all `auth` subcommands: they talk to oddk.db
// directly (not the daemon HTTP API), so they need to locate the data dir.
func dataDirFlag() cli.Flag {
	return &cli.StringFlag{
		Name:  "data-dir",
		Usage: "Data directory holding oddk.db (defaults to the oddk user's data dir)",
	}
}

func authCommand() *cli.Command {
	return &cli.Command{
		Name:  "auth",
		Usage: "Manage CLI auth tokens (run as the oddk service user)",
		Description: "These subcommands read oddk.db directly, so run them as the oddk " +
			"service user, e.g.:\n   eval \"$(sudo -u oddk /usr/local/bin/oddk auth mint)\"",
		Commands: []*cli.Command{
			{
				Name:  "mint",
				Usage: "Mint a new CLI auth token",
				Description: "Mints a fresh token and emits shell to install it into the " +
					"current user's ~/.config/oddk/cli.json:\n" +
					"   eval \"$(sudo -u oddk /usr/local/bin/oddk auth mint)\"\n" +
					"Use --json to print the config as JSON instead of shell.",
				Flags: []cli.Flag{
					&cli.IntFlag{
						Name:  "port",
						Value: 5442,
						Usage: "Daemon port to record in the CLI config",
					},
					&cli.BoolFlag{
						Name:  "json",
						Usage: "Print the CLI config as JSON instead of eval-able shell",
					},
					dataDirFlag(),
				},
				Action: authMintAction,
			},
			{
				Name:   "list",
				Usage:  "List stored auth tokens (id, prefix, created)",
				Flags:  []cli.Flag{dataDirFlag()},
				Action: authListAction,
			},
			{
				Name:      "delete",
				Usage:     "Revoke an auth token by id",
				ArgsUsage: "<id>",
				Flags:     []cli.Flag{dataDirFlag()},
				Action:    authDeleteAction,
			},
		},
	}
}

func pullCommand(client *Client) *cli.Command {
	return &cli.Command{
		Name:  "pull",
		Usage: "Pull PostgreSQL Docker image",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:  "version",
				Usage: "PostgreSQL version to pull (e.g. " + operations.DefaultPostgresVersion + ")",
			},
			&cli.StringFlag{
				Name:  "image",
				Usage: "Custom Docker image to pull (e.g. pgvector/pgvector:pg18-trixie)",
			},
		},
		Action: client.pullAction,
	}
}

func createCommand(client *Client) *cli.Command {
	return &cli.Command{
		Name:  "create",
		Usage: "Create a new RDBMS instance",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:     "name",
				Required: true,
				Usage:    "Instance name",
			},
			&cli.IntFlag{
				Name:     "cpu",
				Usage:    "CPU cores (required)",
				Required: true,
			},
			&cli.StringFlag{
				Name:     "ram",
				Usage:    "RAM in GB (default) or with suffix M/MB/MiB for megabytes",
				Required: true,
			},
			&cli.StringFlag{
				Name:  "version",
				Usage: "PostgreSQL major version (default: read from --image; " + operations.DefaultPostgresVersion + " when no --image is given)",
			},
			&cli.IntFlag{
				Name:        "port",
				Usage:       "Port number",
				DefaultText: "5432",
			},
			&cli.StringFlag{
				Name:        "parameter-group",
				Usage:       "Parameter group name",
				DefaultText: parameters.DefaultParameterGroup,
			},
			&cli.StringFlag{
				Name:  "image",
				Usage: "Custom Docker image (e.g. pgvector/pgvector:pg17)",
			},
		},
		Action: client.createAction,
	}
}

func listCommand(client *Client) *cli.Command {
	return &cli.Command{
		Name:   "list",
		Usage:  "List all RDBMS instances",
		Action: client.listAction,
	}
}

func checklistCommand(client *Client) *cli.Command {
	return &cli.Command{
		Name:  "checklist",
		Usage: "Audit overview of all instances: health, parameter groups, snapshot coverage, notifications",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:  "json",
				Usage: "Output as JSON",
			},
		},
		Action: client.checklistAction,
	}
}

func instanceCommands(client *Client) *cli.Command {
	return &cli.Command{
		Name:  "instance",
		Usage: "Manage a specific RDBMS instance",
		Commands: []*cli.Command{
			{
				Name:      "status",
				Usage:     "Get instance status",
				ArgsUsage: "<instance-name>",
				Action:    client.statusAction,
			},
			{
				Name:      "start",
				Usage:     "Start instance",
				ArgsUsage: "<instance-name>",
				Action:    client.startAction,
			},
			{
				Name:      "stop",
				Usage:     "Stop instance",
				ArgsUsage: "<instance-name>",
				Action:    client.stopAction,
			},
			{
				Name:      "destroy",
				Usage:     "Destroy instance and all data",
				ArgsUsage: "<instance-name>",
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:    "force",
						Aliases: []string{"f"},
						Usage:   "Skip confirmation prompt",
					},
				},
				Action: client.destroyAction,
			},
			{
				Name:      "list-dbs",
				Usage:     "List databases in instance",
				ArgsUsage: "<instance-name>",
				Action:    client.listDatabasesAction,
			},
			{
				Name:      "create-db",
				Usage:     "Create a new database (optionally with its owner user in one step)",
				ArgsUsage: "<instance-name>",
				Description: "With --username, the database and its owner user are created together\n" +
					"(if database creation fails, the just-created user is rolled back) — the\n" +
					"right setup for deploying a service that runs its own migrations. The\n" +
					"generated password and connection string are printed once.\n\n" +
					"For read-only or additional users, use add-db-user once the database\n" +
					"exists.",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "database",
						Required: true,
						Usage:    "Database name to create",
					},
					&cli.StringFlag{
						Name:  "username",
						Usage: "Also create this user as the database owner",
					},
				},
				Action: client.createDatabaseAction,
			},
			{
				Name:      "get-postgres-password",
				Usage:     "Get PostgreSQL password",
				ArgsUsage: "<instance-name>",
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:  "plain",
						Usage: "Output password only",
					},
					&cli.BoolFlag{
						Name:  "conn",
						Usage: "Output connection string",
					},
					&cli.BoolFlag{
						Name:  "envs",
						Usage: "Output environment variables",
					},
				},
				Action: client.getPasswordAction,
			},
			{
				Name:      "set-postgres-password",
				Usage:     "Set PostgreSQL password (requires NEW_PGPASSWORD env var)",
				ArgsUsage: "<instance-name>",
				Action:    client.setPasswordAction,
			},
			{
				Name:      "psql",
				Usage:     "Launch interactive PostgreSQL shell",
				ArgsUsage: "<instance-name> [psql-args...]",
				Action:    client.psqlAction,
			},
			{
				Name:      "logs",
				Usage:     "Show container logs for instance",
				ArgsUsage: "<instance-name>",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:  "tail",
						Value: "100",
						Usage: "Number of lines to show from end of logs (or 'all')",
					},
					&cli.BoolFlag{
						Name:    "follow",
						Aliases: []string{"f"},
						Usage:   "Follow log output",
					},
				},
				Action: client.logsAction,
			},
			{
				Name:      "add-db-user",
				Usage:     "Add database user",
				ArgsUsage: "<instance-name>",
				Description: "Adds a user to an existing database.\n\n" +
					"--readonly grants SELECT on the tables and sequences in schema public,\n" +
					"including ones postgres or the database owner creates later. Objects other\n" +
					"users create later, and schemas created later, are not covered: a complete\n" +
					"pg_dump of such a database needs the postgres user.\n\n" +
					"Tip: when provisioning a new service, create the database and its owner\n" +
					"user in one step instead:\n" +
					"   oddk instance create-db <instance> --database <db> --username <user>",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "username",
						Required: true,
						Usage:    "Username to create",
					},
					&cli.StringFlag{
						Name:     "database",
						Required: true,
						Usage:    "Database name",
					},
					&cli.BoolFlag{
						Name:  "readonly",
						Usage: "Grant read-only access",
					},
					&cli.BoolFlag{
						Name:  "owner",
						Usage: "Make user the owner of the database (for running migrations)",
					},
				},
				Action: client.addDatabaseUserAction,
			},
			{
				Name:      "delete-db-user",
				Usage:     "Delete database user",
				ArgsUsage: "<instance-name>",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "username",
						Required: true,
						Usage:    "Username to delete",
					},
					&cli.BoolFlag{
						Name:    "force",
						Aliases: []string{"f"},
						Usage:   "Skip confirmation prompt",
					},
				},
				Action: client.deleteDatabaseUserAction,
			},
			{
				Name:      "reset-db-user-password",
				Usage:     "Reset database user password",
				ArgsUsage: "<instance-name>",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "username",
						Required: true,
						Usage:    "Username to reset password for",
					},
				},
				Action: client.resetDatabaseUserPasswordAction,
			},
			{
				Name:      "apply",
				Usage:     "Reconfigure an instance in place: parameter group, CPU, RAM and/or port (recreates the container; the data volume is kept)",
				ArgsUsage: "<instance-name>",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:  "parameter-group",
						Usage: "Parameter group name to apply",
					},
					&cli.IntFlag{
						Name:  "cpu",
						Usage: "New CPU core count",
					},
					&cli.StringFlag{
						Name:  "ram",
						Usage: "New RAM in GB (default) or with suffix M/MB/MiB for megabytes",
					},
					&cli.IntFlag{
						Name:  "port",
						Usage: "New port number",
					},
				},
				Action: client.applyAction,
			},
			{
				Name:      "switch",
				Usage:     "Switch instance to a different Docker image",
				ArgsUsage: "<instance-name>",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "image",
						Required: true,
						Usage:    "New Docker image (e.g. pgvector/pgvector:pg17)",
					},
					&cli.StringFlag{
						Name:  "version",
						Usage: "PostgreSQL major version of the image (must match the instance's current major; use 'major-upgrade' to change majors)",
					},
				},
				Action: client.switchAction,
			},
			{
				Name:      "update",
				Usage:     "Re-pull the instance's image tag and recreate it if a newer patch is available (same major; brief downtime)",
				ArgsUsage: "<instance-name>",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:  "image",
						Usage: "Override image to pull and switch to (same major; default: the instance's current image)",
					},
				},
				Action: client.updateAction,
			},
			{
				Name:      "major-upgrade",
				Usage:     "Upgrade an instance to a newer PostgreSQL major version (dump/restore; causes downtime)",
				ArgsUsage: "<instance-name>",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "target-version",
						Required: true,
						Usage:    "Target PostgreSQL major version (e.g. 18)",
					},
					&cli.StringFlag{
						Name:  "image",
						Usage: "Target Docker image; required for custom images (e.g. pgvector/pgvector:pg18-trixie)",
					},
					&cli.BoolFlag{
						Name:  "yes",
						Usage: "Skip the confirmation prompt",
					},
				},
				Action: client.majorUpgradeAction,
			},
		},
	}
}

// cronCommands exposes the scheduled-run history. It is its own group rather
// than living under `backup` or `snapshot` because one history covers both:
// per-instance backup runs and the whole-deployment snapshot run share the
// cron_logs table, and "did last night's scheduled work succeed" is one
// question, not two.
//
// The schedules themselves are still set with `backup setup-cron` /
// `snapshot setup-cron`, next to the thing being scheduled.
func cronCommands(client *Client) *cli.Command {
	return &cli.Command{
		Name:  "cron",
		Usage: "Inspect scheduled backup and snapshot runs",
		Commands: []*cli.Command{
			{
				Name:  "logs",
				Usage: "Show the history of scheduled backup and snapshot runs",
				Flags: []cli.Flag{
					&cli.IntFlag{
						Name:  "limit",
						Value: 20,
						Usage: "Maximum number of runs to show",
					},
					&cli.StringFlag{
						Name:  "instance",
						Usage: "Only show runs for this instance (omit for all, including snapshots)",
					},
					&cli.BoolFlag{
						Name:  "failures",
						Usage: "Only show runs that had a failed phase",
					},
					&cli.BoolFlag{
						Name:  "json",
						Usage: "Output as JSON",
					},
				},
				Action: client.cronLogsAction,
			},
		},
	}
}

func notifyCommands(client *Client) *cli.Command {
	return &cli.Command{
		Name:  "notify",
		Usage: "Manage notifications",
		Commands: []*cli.Command{
			{
				Name:   "info",
				Usage:  "Show notification configuration overview",
				Action: client.notifyInfoAction,
			},
			{
				Name:   "get",
				Usage:  "Get configuration in JSON (or template if no configuration)",
				Action: client.notifyGetAction,
			},
			{
				Name:  "apply",
				Usage: "Apply notification configuration from JSON file",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "file",
						Required: true,
						Usage:    "JSON configuration file path containing array of notifications",
					},
				},
				Description: "Apply all notification configurations from a JSON array in the file",
				Action:      client.notifyApplyAction,
			},
			{
				Name:  "remove",
				Usage: "Remove all notification configurations",
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:    "force",
						Aliases: []string{"f"},
						Usage:   "Skip confirmation prompt",
					},
				},
				Action: client.notifyRemoveAction,
			},
			{
				Name:  "help-add",
				Usage: "Show JSON template for specific notification type",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "type",
						Required: true,
						Usage:    "Notification type (email, slack, telegram, webhook)",
					},
				},
				Description: "Output a JSON template for the specified notification type to stdout",
				Action:      client.notifyHelpAddAction,
			},
			{
				Name:   "test",
				Usage:  "Send test notification",
				Action: client.notifyTestAction,
			},
			{
				Name:  "logs",
				Usage: "View notification logs",
				Flags: []cli.Flag{
					&cli.IntFlag{
						Name:  "limit",
						Value: 50,
						Usage: "Number of log entries to show",
					},
				},
				Action: client.notifyLogsAction,
			},
		},
	}
}

// snapshotCommands groups whole-deployment operations. `backup` is
// per-instance; `snapshot` is the entire deployment including oddk.db.
func snapshotCommands(client *Client) *cli.Command {
	return &cli.Command{
		Name:  "snapshot",
		Usage: "Capture or restore the whole deployment (all instances + configuration)",
		Commands: []*cli.Command{
			{
				Name:  "make",
				Usage: "Capture every instance and the ODDK configuration into a single archive",
				Description: "Snapshots are PHYSICAL by default: each running instance is captured\n" +
					"with pg_basebackup (fast, low server strain, byte-for-byte fidelity) and\n" +
					"each stopped instance as a cold copy of its data directory. Pass --logical\n" +
					"for the portable pg_dump-based format (cross-architecture restores, and\n" +
					"UNLOGGED table rows that a physical restore would empty). Physical restore\n" +
					"requires the same PG major and CPU architecture. To restore a single\n" +
					"database, use 'oddk backup restore --database', not a snapshot command.",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:  "comment",
						Usage: "Note stored with the snapshot (e.g. \"before major upgrade\")",
					},
					&cli.BoolFlag{
						Name:  "logical",
						Usage: "Portable pg_dump-based snapshot (cross-arch / UNLOGGED rows); default is physical",
					},
					&cli.BoolFlag{
						Name:  "json",
						Usage: "Output as JSON",
					},
				},
				Action: client.snapshotMakeAction,
			},
			{
				Name:  "list",
				Usage: "List snapshots recorded on this host",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "json", Usage: "Output as JSON"},
				},
				Action: client.snapshotListAction,
			},
			{
				Name:      "upload",
				Usage:     "Upload a snapshot to S3 (requires offsite configuration)",
				ArgsUsage: "<snapshot-id>",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "json", Usage: "Output as JSON"},
				},
				Action: client.snapshotUploadAction,
			},
			{
				Name:      "download",
				Usage:     "Download a snapshot from S3 back to this host",
				ArgsUsage: "<snapshot-id>",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "json", Usage: "Output as JSON"},
				},
				Action: client.snapshotDownloadAction,
			},
			{
				Name:      "verify",
				Usage:     "Check a snapshot's stored copies for damage or replacement",
				ArgsUsage: "<snapshot-id> | --all",
				Description: "Reads the local copy in full (decrypt, decompress, structure check) and\n" +
					"compares its SHA-256 with the one catalogued when the archive was written.\n" +
					"The S3 copy is checked for existence and size; --deep downloads it and\n" +
					"verifies it the same way, without writing it to disk.\n\n" +
					"Exits non-zero when any copy is missing, damaged, replaced, or could not\n" +
					"be checked. Run it from cron to find bit rot before a restore needs the copy.",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "all", Usage: "Verify every catalogued snapshot"},
					&cli.BoolFlag{Name: "deep", Usage: "Also download and verify the S3 copy (costs a full download)"},
					&cli.BoolFlag{Name: "json", Usage: "Output as JSON"},
				},
				Action: client.snapshotVerifyAction,
			},
			{
				Name:      "remove-local",
				Usage:     "Remove a snapshot's local copy (keeps the S3 copy if there is one)",
				ArgsUsage: "<snapshot-id>",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "force", Usage: "Skip the confirmation prompt"},
				},
				Action: client.snapshotRemoveLocalAction,
			},
			{
				Name:      "remove-remote",
				Usage:     "Remove a snapshot's S3 copy (keeps the local copy if there is one)",
				ArgsUsage: "<snapshot-id>",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "force", Usage: "Skip the confirmation prompt"},
				},
				Action: client.snapshotRemoveRemoteAction,
			},
			{
				Name:  "setup-cron",
				Usage: "Schedule whole-deployment snapshots (one schedule per deployment)",
				Description: "A snapshot covers every instance, so there is exactly one schedule.\n" +
					"--interval-hours must divide 24 evenly, so the pattern does not drift\n" +
					"across midnight; the default of 24 means once a day at --utc-hour.",
				Flags: []cli.Flag{
					&cli.IntFlag{
						Name:  "utc-hour",
						Usage: "Hour (UTC) the schedule is anchored to",
					},
					&cli.IntFlag{
						Name:  "interval-hours",
						Usage: "Run every N hours from the anchor (1,2,3,4,6,8,12,24)",
						Value: 24,
					},
					&cli.IntFlag{
						Name:  "cleanup-local-days",
						Usage: "Days to keep local snapshot archives",
						Value: 7,
					},
					&cli.IntFlag{
						Name:  "cleanup-remote-days",
						Usage: "Days to keep offsite snapshot copies",
						Value: 14,
					},
					&cli.BoolFlag{
						Name:  "logical",
						Usage: "Schedule portable pg_dump-based snapshots instead of the physical (binary) default (--logical=false switches back)",
					},
					&cli.BoolFlag{
						Name:  "remove",
						Usage: "Remove the snapshot schedule",
					},
					&cli.BoolFlag{
						Name:  "pause",
						Usage: "Suspend the schedule without deleting it (keeps every setting)",
					},
					&cli.BoolFlag{
						Name:  "resume",
						Usage: "Resume a paused schedule (e.g. after 'oddk snapshot apply')",
					},
				},
				Action: client.snapshotSetupCronAction,
			},
			{
				Name:  "list-cron",
				Usage: "Show the snapshot schedule",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "json", Usage: "Output as JSON"},
				},
				Action: client.snapshotListCronAction,
			},
			{
				Name:  "migrate-from-backups",
				Usage: "Adopt the per-instance backup schedules as the snapshot schedule, then remove them",
				Description: "Transitional command for deployments that still schedule per-instance backups.\n" +
					"Derives one deployment-wide snapshot schedule from the existing backup\n" +
					"schedules (most common hour; the LONGEST retention window, so nothing is\n" +
					"shortened), then removes them. Offsite settings are global and shared by\n" +
					"both paths already, so there is nothing there to migrate.\n\n" +
					"Snapshots are scheduled BEFORE the backup schedules are removed, so an\n" +
					"interrupted run leaves both active rather than neither.\n\n" +
					"Existing backups are NOT deleted, but note that removing a backup schedule\n" +
					"also ends age-based cleanup of that instance's archives — the command\n" +
					"reports what is left for you to prune once you trust the new schedule.",
				Flags: []cli.Flag{
					&cli.IntFlag{Name: "utc-hour", Usage: "Override the derived anchor hour (UTC)"},
					&cli.IntFlag{Name: "interval-hours", Usage: "Override the interval (1,2,3,4,6,8,12,24; default 24 to match backups)"},
					&cli.IntFlag{Name: "cleanup-local-days", Usage: "Override the derived local retention"},
					&cli.IntFlag{Name: "cleanup-remote-days", Usage: "Override the derived offsite retention"},
					&cli.BoolFlag{Name: "dry-run", Usage: "Show what would change and exit without changing anything"},
					&cli.BoolFlag{Name: "yes", Usage: "Skip the confirmation prompt"},
					&cli.BoolFlag{Name: "json", Usage: "Output as JSON; requires --yes or --dry-run"},
				},
				Action: client.snapshotMigrateFromBackupsAction,
			},
			{
				Name:  "restore-instance",
				Usage: "Restore ONE instance out of a snapshot into this live deployment",
				Description: "With --to, omit the source to select the latest catalogued PITR base\n" +
					"covering the target. Otherwise choose exactly one of --file (a path on the DAEMON's\n" +
					"filesystem), --id (this host's catalogue; downloaded from S3 first if the\n" +
					"local copy is gone), or --s3-uri (any snapshot archive in S3, incl. another\n" +
					"deployment's — needs that deployment's --master-key). With --s3-uri the\n" +
					"daemon authenticates with, in order: its offsite settings (same bucket),\n" +
					"credentials resolved from THIS shell's AWS environment, or its own EC2\n" +
					"instance role.\n" +
					"If the instance exists its cluster is destroyed and rebuilt from the snapshot;\n" +
					"otherwise it is created. Other instances are untouched.\n" +
					"Use 'snapshot apply' instead to rebuild a whole host.",
				Flags: append([]cli.Flag{
					&cli.StringFlag{
						Name:     "instance",
						Usage:    "Instance to restore out of the snapshot",
						Required: true,
					},
					&cli.StringFlag{Name: "to", Usage: "Replay archived WAL through this RFC3339 timestamp (requires a PITR base)"},
				}, append(snapshotArchiveSourceFlags(),
					&cli.BoolFlag{
						Name:  "yes",
						Usage: "Skip the confirmation prompt",
					},
					&cli.BoolFlag{
						Name:  "json",
						Usage: "Output as JSON (requires --yes)",
					},
				)...),
				Action: client.snapshotRestoreInstanceAction,
			},
			{
				Name:  "restore-database",
				Usage: "Restore ONE database out of a snapshot into a live instance, as a new database",
				Description: "Creates the database on the running instance from the snapshot's copy of it.\n" +
					"--from-instance reads it from another instance's copy instead (e.g. prod's\n" +
					"database into staging); the snapshot's copy must not be a newer PostgreSQL\n" +
					"major than the target.\n" +
					"Nothing else changes: not the instance's other databases, its roles, its\n" +
					"password or its configuration. The database must not already exist — use\n" +
					"--restore-as to restore it next to the current one under another name.\n" +
					"Objects come back owned by postgres, without object privileges (as with\n" +
					"'backup restore'); database-level CREATE grants are replayed for roles\n" +
					"that exist here.\n" +
					"A physical snapshot has no per-database dumps, so the instance's copy is\n" +
					"started as an isolated scratch cluster (no network) and the database is\n" +
					"dumped out of it. That needs free disk for the whole cluster, and\n" +
					"UNLOGGED tables come back empty.\n" +
					"The snapshot comes from exactly one of --file, --id or --s3-uri, as for\n" +
					"'snapshot restore-instance'.",
				Flags: append([]cli.Flag{
					&cli.StringFlag{
						Name:     "instance",
						Usage:    "Running instance to restore into",
						Required: true,
					},
					&cli.StringFlag{
						Name:     "database",
						Usage:    "Database to restore out of the snapshot",
						Required: true,
					},
					&cli.StringFlag{
						Name:  "from-instance",
						Usage: "Read the database from this instance's copy in the snapshot (default: --instance), e.g. prod's database into staging",
					},
					&cli.StringFlag{
						Name:  "restore-as",
						Usage: "Create it under this name instead (the original name must otherwise be free)",
					},
				}, append(snapshotArchiveSourceFlags(),
					&cli.BoolFlag{
						Name:  "yes",
						Usage: "Skip the confirmation prompt",
					},
					&cli.BoolFlag{
						Name:  "json",
						Usage: "Output as JSON (requires --yes)",
					},
				)...),
				Action: client.snapshotRestoreDatabaseAction,
			},
			{
				Name:      "list-remote",
				Usage:     "List snapshot archives in S3 (the bucket's truth, not this host's catalogue)",
				ArgsUsage: "[s3://bucket[/path]]",
				Description: "With no argument, asks the daemon to list the configured offsite bucket.\n" +
					"With an s3:// URI, lists that bucket DIRECTLY using this shell's ambient AWS\n" +
					"credentials (AWS_* env vars, ~/.aws profile, EC2 instance role) — no daemon,\n" +
					"no token, which is exactly what a disaster-recovery host has. ODDK uploads\n" +
					"snapshots under <path>/*snapshots*/, and that segment is appended for you\n" +
					"unless --all is given.",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:  "region",
						Usage: "AWS region (default: this shell's AWS config, then us-east-1)",
					},
					&cli.StringFlag{
						Name:  "endpoint",
						Usage: "Custom S3 endpoint URL (S3-compatible storage)",
					},
					&cli.StringFlag{
						Name:  "aws-profile",
						Usage: "AWS shared-config profile to resolve credentials from",
					},
					&cli.BoolFlag{
						Name:  "all",
						Usage: "List the given path as-is instead of appending the *snapshots*/ layout segment",
					},
					&cli.BoolFlag{
						Name:  "json",
						Usage: "Output as JSON",
					},
				},
				Action: client.snapshotListRemoteAction,
			},
			{
				Name:  "apply",
				Usage: "Rebuild THIS host from a snapshot (replaces oddk.db, master.key and all instance data)",
				Description: "Runs locally against the data directory, not the daemon, so it works when the\n" +
					"daemon cannot start. Stop the daemon first and run as the data-dir owner,\n" +
					"e.g. sudo -u oddk. The target deployment must have no instances.\n" +
					"The snapshot comes from --file, or straight from S3 with --s3-uri using this\n" +
					"process's ambient AWS credentials — an EC2 instance role works under\n" +
					"sudo -u oddk with no flags; env vars need sudo --preserve-env=AWS_...",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:  "file",
						Usage: "Path to the snapshot archive (.tar.zst.age; .tar.zst before 0.1.94)",
					},
					&cli.StringFlag{
						Name:  "s3-uri",
						Usage: "s3://bucket/key of the snapshot ('oddk snapshot list-remote'); downloaded with this process's AWS credentials",
					},
					&cli.StringFlag{
						Name:  "region",
						Usage: "AWS region for --s3-uri (default: ambient AWS config, then us-east-1)",
					},
					&cli.StringFlag{
						Name:  "endpoint",
						Usage: "Custom S3 endpoint URL for --s3-uri (S3-compatible storage)",
					},
					&cli.StringFlag{
						Name:  "aws-profile",
						Usage: "AWS shared-config profile to resolve credentials from for --s3-uri",
					},
					&cli.StringFlag{
						Name:     "master-key",
						Usage:    "Path to the source host's master.key (required: without it the restored clusters' postgres password cannot be recovered)",
						Required: true,
					},
					dataDirFlag(),
					&cli.StringFlag{
						Name:  "backup-dir",
						Usage: "Backup directory (defaults to the same one the daemon uses: the oddk user's ~/backups, or <data-dir>/backups when --data-dir is given)",
					},
					&cli.IntFlag{
						Name:  "daemon-port",
						Usage: "Port the daemon would listen on, checked to ensure it is stopped",
						Value: 5442,
					},
					&cli.BoolFlag{
						Name:  "no-pause-schedules",
						Usage: "Do not pause the restored schedules (DANGEROUS: they carry the SOURCE host's offsite settings, so this host will upload into and expire objects from the source's bucket; only for a real failover where the source is gone)",
					},
					&cli.BoolFlag{
						Name:  "yes",
						Usage: "Skip the confirmation prompt",
					},
				},
				Action: client.snapshotApplyAction,
			},
			{
				Name:  "decrypt",
				Usage: "Write the plain .tar.zst inside an encrypted snapshot or backup, or print the age secret that decrypts it",
				Description: "Runs locally; no daemon needed. Archives written by ODDK 0.1.94 and later are\n" +
					"age-encrypted with a key derived from master.key. This writes the plain\n" +
					"tar.zst next to the archive (or at --out), verified first, mode 0600.\n\n" +
					"--print-age-identity prints the derived age secret instead, so the stock age\n" +
					"CLI can decrypt without ODDK. Set umask 077 first, or the secret and the\n" +
					"plaintext land world-readable:\n" +
					"  (umask 077; oddk snapshot decrypt --master-key k --print-age-identity > identity.txt;\n" +
					"   age -d -i identity.txt -o x.tar.zst x.tar.zst.age)\n" +
					"It is as sensitive as master.key itself: it decrypts every archive.",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:  "file",
						Usage: "Path to the encrypted archive (.tar.zst.age)",
					},
					&cli.StringFlag{
						Name:     "master-key",
						Usage:    "Path to the master.key the archive was written with",
						Required: true,
					},
					&cli.StringFlag{
						Name:  "out",
						Usage: "Where to write the plain archive (default: --file without .age); never overwritten",
					},
					&cli.BoolFlag{
						Name:  "print-age-identity",
						Usage: "Print the age secret derived from --master-key to stdout and exit",
					},
				},
				Action: client.snapshotDecryptAction,
			},
		},
	}
}

func backupCommands(client *Client) *cli.Command {
	return &cli.Command{
		Name:  "backup",
		Usage: "Manage per-instance backups (DEPRECATED — removed after 2026-12-31; use 'oddk snapshot')",
		Commands: []*cli.Command{
			{
				Name:      "make",
				Usage:     "Create a backup",
				ArgsUsage: "<instance-name>",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:  "comment",
						Usage: "Optional comment for the backup",
					},
				},
				Action: client.backupMakeAction,
			},
			{
				Name:  "list",
				Usage: "List all backups",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:  "instance",
						Usage: "Filter by instance name",
					},
				},
				Action: client.backupListAction,
			},
			{
				Name:      "upload",
				Usage:     "Upload a backup to S3",
				ArgsUsage: "<instance-name> <backup-id>",
				Action:    client.backupUploadAction,
			},
			{
				Name:      "download",
				Usage:     "Download a backup from S3 to local storage",
				ArgsUsage: "<instance-name> <backup-id>",
				Action:    client.backupDownloadAction,
			},
			{
				Name:  "setup-cron",
				Usage: "Setup or remove scheduled daily backup for an instance",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "instance",
						Required: true,
						Usage:    "Instance name",
					},
					&cli.IntFlag{
						Name:  "utc-hour",
						Usage: "Hour in UTC (0-23) when backup should run (required to create a new schedule; omitted fields are preserved on update)",
					},
					&cli.IntFlag{
						Name:  "cleanup-local-days",
						Usage: "Number of days to keep local backups",
						Value: 7,
					},
					&cli.IntFlag{
						Name:  "cleanup-remote-days",
						Usage: "Number of days to keep remote backups (S3)",
						Value: 14,
					},
					&cli.BoolFlag{
						Name:  "remove",
						Usage: "Remove scheduled backup for this instance",
					},
					&cli.BoolFlag{
						Name:  "pause",
						Usage: "Suspend this instance's schedule without deleting it",
					},
					&cli.BoolFlag{
						Name:  "resume",
						Usage: "Resume this instance's paused schedule",
					},
				},
				Action: client.backupSetupCronAction,
			},
			{
				Name:   "list-cron",
				Usage:  "List all scheduled backups",
				Action: client.backupListCronAction,
			},
			{
				Name:      "remove-local",
				Usage:     "Remove local copy of a backup",
				ArgsUsage: "<instance-name> <backup-id>",
				Action:    client.backupRemoveLocalAction,
			},
			{
				Name:      "remove-remote",
				Usage:     "Remove remote (S3) copy of a backup",
				ArgsUsage: "<instance-name> <backup-id>",
				Action:    client.backupRemoveRemoteAction,
			},
			{
				Name:  "dangerously-drop-all",
				Usage: "Delete EVERY backup — local archives, S3 copies, and the whole history (legacy decommissioning; snapshots are untouched)",
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:  "apply",
						Usage: "Actually delete (without it, the run is a preview that changes nothing)",
					},
					&cli.BoolFlag{
						Name:  "yes",
						Usage: "Skip the confirmation prompt (requires --apply)",
					},
					&cli.BoolFlag{
						Name:  "json",
						Usage: "Machine-readable report (with --apply requires --yes)",
					},
				},
				Action: client.backupDangerouslyDropAllAction,
			},
			{
				Name:  "restore",
				Usage: "Restore a database from a backup",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:  "id",
						Usage: "Backup ID from backup list (mutually exclusive with --file)",
					},
					&cli.StringFlag{
						Name:  "file",
						Usage: "Path to backup file (.tar.zst.age; .tar.zst before 0.1.94) (mutually exclusive with --id)",
					},
					&cli.StringFlag{
						Name:     "instance",
						Required: true,
						Usage:    "Target instance name to restore to",
					},
					&cli.StringFlag{
						Name:     "database",
						Required: true,
						Usage:    "Database name inside the backup to restore",
					},
					&cli.StringFlag{
						Name:  "restore-as",
						Usage: "Restore under a different database name",
					},
				},
				Action: client.backupRestoreAction,
			},
		},
	}
}

func parametersCommands(client *Client) *cli.Command {
	return &cli.Command{
		Name:  "parameters",
		Usage: "Manage parameter groups",
		Commands: []*cli.Command{
			{
				Name:  "get",
				Usage: "Get parameter group(s)",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:  "name",
						Usage: "Parameter group name (if empty, lists all)",
					},
					&cli.BoolFlag{
						Name:  "json",
						Usage: "Output as JSON",
					},
				},
				Action: client.parametersGetAction,
			},
			{
				Name:      "put",
				Usage:     "Create a new parameter group from JSON",
				ArgsUsage: "<group-name>",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "file",
						Required: true,
						Usage:    "JSON file containing parameters",
					},
				},
				Action: client.parametersPutAction,
			},
			{
				Name:      "delete",
				Usage:     "Delete a parameter group",
				ArgsUsage: "<group-name>",
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:    "force",
						Aliases: []string{"f"},
						Usage:   "Skip confirmation prompt",
					},
				},
				Action: client.parametersDeleteAction,
			},
		},
	}
}

func customKVCommands(client *Client) *cli.Command {
	return &cli.Command{
		Name:  "customkv",
		Usage: "Manage custom key-value settings",
		Commands: []*cli.Command{
			{
				Name:   "list",
				Usage:  "List all custom key-value pairs",
				Action: client.customKVListAction,
			},
			{
				Name:      "get",
				Usage:     "Get a custom key-value pair",
				ArgsUsage: "<key>",
				Action:    client.customKVGetAction,
			},
			{
				Name:      "set",
				Usage:     "Set a custom key-value pair",
				ArgsUsage: "<key>",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "value",
						Required: true,
						Usage:    "Value to set for the key",
					},
				},
				Description: "Key must end with .str (for strings) or .int (for integers).\n" +
					"   For .int keys, value must be a valid integer.",
				Action: client.customKVSetAction,
			},
		},
	}
}

func offsiteCommands(client *Client) *cli.Command {
	return &cli.Command{
		Name:  "offsite",
		Usage: "Manage offsite backup configuration (S3)",
		Commands: []*cli.Command{
			{
				Name:   "info",
				Usage:  "Show offsite configuration details (except secret)",
				Action: client.offsiteInfoAction,
			},
			{
				Name:  "logs",
				Usage: "Show offsite upload logs",
				Flags: []cli.Flag{
					&cli.IntFlag{
						Name:  "limit",
						Value: 50,
						Usage: "Number of log entries to show",
					},
				},
				Action: client.offsiteLogsAction,
			},
			{
				Name:   "get",
				Usage:  "Get configuration in JSON (or template if no configuration)",
				Action: client.offsiteGetAction,
			},
			{
				Name:  "apply",
				Usage: "Apply offsite configuration",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "file",
						Required: true,
						Usage:    "JSON configuration file path",
					},
				},
				Description: "If secret_access_key is '%SAME-AS-BEFORE%', uses the previous secret key",
				Action:      client.offsiteApplyAction,
			},
			{
				Name:  "remove",
				Usage: "Remove offsite configuration",
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:    "force",
						Aliases: []string{"f"},
						Usage:   "Skip confirmation prompt",
					},
				},
				Action: client.offsiteRemoveAction,
			},
			{
				Name:   "test",
				Usage:  "Test offsite configuration by uploading, downloading, and deleting a test file",
				Action: client.offsiteTestAction,
			},
		},
	}
}

func daemonAction(ctx context.Context, cmd *cli.Command) error {
	port := cmd.Int("port")
	dataDir := cmd.String("data-dir")
	backupDir := cmd.String("backup-dir")
	allowRemote := cmd.Bool("allow-remote")

	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("could not determine home directory: %w", err)
	}

	username, err := user.Current()
	if err != nil {
		return fmt.Errorf("failed to get current user name: %w", err)
	}

	if dataDir == "" {
		if username.Username == "oddk" {
			dataDir = filepath.Join(home, "data")
		} else {
			cwd, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("failed to get current directory: %w", err)
			}
			dataDir = cwd
		}
	}

	if backupDir == "" {
		if username.Username == "oddk" {
			backupDir = oddkUserBackupDir(home)
		} else {
			cwd, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("failed to get current directory: %w", err)
			}
			backupDir = cwd
		}
	}

	return runDaemon(port, dataDir, backupDir, allowRemote)
}

// Helper function to write tabular output
func writeTable(out io.Writer, headers []string, rows [][]string) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)

	// Write headers
	for i, h := range headers {
		if i > 0 {
			if _, err := fmt.Fprint(w, "\t"); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprint(w, h); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(w); err != nil {
		return err
	}

	// Write rows
	for _, row := range rows {
		for i, col := range row {
			if i > 0 {
				if _, err := fmt.Fprint(w, "\t"); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprint(w, col); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
	}

	return w.Flush()
}

// snapshotArchiveSourceFlags are the flags that choose the archive a snapshot
// restore reads, shared by restore-instance and restore-database so the two
// cannot drift apart. The master key belongs here too: it is a property of
// where the archive came from.
func snapshotArchiveSourceFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:  "file",
			Usage: "Path to the snapshot archive (.tar.zst.age; .tar.zst before 0.1.94) on the daemon's filesystem",
		},
		&cli.IntFlag{
			Name:  "id",
			Usage: "Catalogue ID of the snapshot ('oddk snapshot list'); auto-downloaded from S3 if the local copy is gone",
		},
		&cli.StringFlag{
			Name:  "s3-uri",
			Usage: "s3://bucket/key of a snapshot archive ('oddk snapshot list-remote'); downloaded to the daemon's managed downloads area",
		},
		&cli.StringFlag{
			Name:  "region",
			Usage: "AWS region for --s3-uri (default: this shell's AWS config, then us-east-1)",
		},
		&cli.StringFlag{
			Name:  "endpoint",
			Usage: "Custom S3 endpoint URL for --s3-uri (S3-compatible storage)",
		},
		&cli.StringFlag{
			Name:  "aws-profile",
			Usage: "AWS shared-config profile to resolve credentials from for --s3-uri",
		},
		&cli.StringFlag{
			Name:  "master-key",
			Usage: "Path to the SOURCE host's master.key; only needed when the snapshot came from another deployment",
		},
	}
}
