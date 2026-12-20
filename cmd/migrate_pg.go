package cmd

import (
	"context"
	"fmt"
	"os"
	"sort"

	"github.com/cloudreve/Cloudreve/v4/pkg/dbmigrate"
	"github.com/spf13/cobra"
)

var (
	pgMigrateSQLitePath         string
	pgMigrateURL                string
	pgMigrateDryRun             bool
	pgMigrateAllowWAL           bool
	pgMigrateAllowExtra         bool
	pgMigrateRepairMediaMeta    bool
)

func init() {
	rootCmd.AddCommand(migratePGCmd)
	migratePGCmd.Flags().StringVar(&pgMigrateSQLitePath, "sqlite", "", "Path to the offline Cloudreve V4 SQLite database file")
	migratePGCmd.Flags().StringVar(&pgMigrateURL, "postgres-url", "", "Target PostgreSQL connection URL (non-superuser role owning the target database/schema)")
	migratePGCmd.Flags().BoolVar(&pgMigrateDryRun, "dry-run", false, "Run full migration and verification inside a transaction, then roll back row writes (note: Schema.Create DDL and PostgreSQL setval sequence updates are non-transactional; use a disposable rehearsal database)")
	migratePGCmd.Flags().BoolVar(&pgMigrateAllowWAL, "allow-wal", false, "Allow migrating a SQLite file that has a non-empty -wal file (only if it is a verified offline snapshot)")
	migratePGCmd.Flags().BoolVar(&pgMigrateAllowExtra, "allow-extra-tables", false, "Ignore unexpected extra tables in the source SQLite database")
	migratePGCmd.Flags().BoolVar(&pgMigrateRepairMediaMeta, "repair-media-metadata", false, "Opt-in: replace invalid UTF-8 with U+FFFD and strip NUL bytes only in recognized music:* metadata.value rows (default remains strict)")
}

var migratePGCmd = &cobra.Command{
	Use:   "migrate-pg",
	Short: "Offline schema-aware V4 SQLite-to-PostgreSQL migration",
	Run: func(cmd *cobra.Command, args []string) {
		ctx := context.Background()
		rep, err := dbmigrate.Run(ctx, dbmigrate.Options{
			SQLitePath:          pgMigrateSQLitePath,
			PostgresURL:         pgMigrateURL,
			DryRun:              pgMigrateDryRun,
			AllowWAL:            pgMigrateAllowWAL,
			AllowExtraTables:    pgMigrateAllowExtra,
			RepairMediaMetadata: pgMigrateRepairMediaMeta,
			Logf: func(format string, a ...any) {
				fmt.Printf(format+"\n", a...)
			},
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Migration failed: %v\n", err)
			os.Exit(1)
		}

		var totalRows int64
		for _, t := range rep.Tables {
			totalRows += t.TargetRows
		}
		mode := "COMMITTED"
		if rep.DryRun {
			mode = "DRY-RUN (row writes rolled back; DDL & setval persist)"
		}
		fmt.Printf("\nMigration %s: %d tables, %d total rows\n", mode, len(rep.Tables), totalRows)
		fmt.Printf("Totals verified: users.storage=%d, entities.size=%d, files.size=%d\n",
			rep.TargetUserStorage, rep.TargetEntityBytes, rep.TargetFileBytes)
		if len(rep.RepairedMetadata) > 0 {
			fmt.Printf("Repaired media metadata rows: %d (values omitted)\n", len(rep.RepairedMetadata))
			keys := make([]string, 0, len(rep.RepairedMetadataByKey))
			for k := range rep.RepairedMetadataByKey {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Printf("  %s: %d\n", k, rep.RepairedMetadataByKey[k])
			}
			for _, rec := range rep.RepairedMetadata {
				fmt.Printf("  repaired metadata id=%d key=%s\n", rec.ID, rec.Key)
			}
		}
	},
}
