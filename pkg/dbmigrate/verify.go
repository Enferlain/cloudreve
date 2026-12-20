package dbmigrate

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"entgo.io/ent/dialect/sql/schema"
	"github.com/lib/pq"
)

// TableReport captures per-table migration counts and verification metrics.
type TableReport struct {
	Table           string
	SourceRows      int64
	TargetRows      int64
	SourceMaxID     int64
	TargetMaxID     int64
	SQLiteSeq       int64
	TargetSeq       int64
	TargetSeqCalled bool
	SourceActive    int64 // rows with deleted_at IS NULL (when column exists)
	TargetActive    int64
	TwoPassParents  int64 // non-null self-reference parent updates performed
}

// Report summarizes an entire migration run.
type Report struct {
	Tables             []TableReport
	SourceUserStorage  int64
	TargetUserStorage  int64
	SourceEntityBytes  int64
	TargetEntityBytes  int64
	SourceFileBytes    int64
	TargetFileBytes    int64
	Committed          bool
	DryRun             bool
	ExtraSQLiteTables  []string
	SourceHasActiveWAL bool
}

func tableHasColumn(tbl *schema.Table, name string) bool {
	for _, c := range tbl.Columns {
		if c.Name == name {
			return true
		}
	}
	return false
}

func tableHasIncrementID(tbl *schema.Table) bool {
	for _, c := range tbl.Columns {
		if c.Name == "id" && c.Increment {
			return true
		}
	}
	return false
}

func verifyMigratedData(ctx context.Context, sq *sql.DB, pgTx *sql.Tx, tables []*schema.Table, sqliteSeq map[string]int64, reports map[string]*TableReport) error {
	for _, tbl := range tables {
		rep := reports[tbl.Name]
		qt := pq.QuoteIdentifier(tbl.Name)

		if err := sq.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", qt)).Scan(&rep.SourceRows); err != nil {
			return fmt.Errorf("count source %s: %w", tbl.Name, err)
		}
		if err := pgTx.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", qt)).Scan(&rep.TargetRows); err != nil {
			return fmt.Errorf("count target %s: %w", tbl.Name, err)
		}
		if rep.SourceRows != rep.TargetRows {
			return fmt.Errorf("row count mismatch on %s: source=%d target=%d", tbl.Name, rep.SourceRows, rep.TargetRows)
		}

		if tableHasIncrementID(tbl) {
			if err := sq.QueryRowContext(ctx, fmt.Sprintf("SELECT COALESCE(MAX(id), 0) FROM %s", qt)).Scan(&rep.SourceMaxID); err != nil {
				return fmt.Errorf("max(id) source %s: %w", tbl.Name, err)
			}
			if err := pgTx.QueryRowContext(ctx, fmt.Sprintf("SELECT COALESCE(MAX(id), 0) FROM %s", qt)).Scan(&rep.TargetMaxID); err != nil {
				return fmt.Errorf("max(id) target %s: %w", tbl.Name, err)
			}
			if rep.SourceMaxID != rep.TargetMaxID {
				return fmt.Errorf("max(id) mismatch on %s: source=%d target=%d", tbl.Name, rep.SourceMaxID, rep.TargetMaxID)
			}

			rep.SQLiteSeq = sqliteSeq[tbl.Name]
			wantSeq := max(rep.SQLiteSeq, rep.SourceMaxID)
			var seqName sql.NullString
			if err := pgTx.QueryRowContext(ctx, "SELECT pg_get_serial_sequence($1, 'id')", tbl.Name).Scan(&seqName); err != nil {
				return fmt.Errorf("get sequence for %s: %w", tbl.Name, err)
			}
			if !seqName.Valid || seqName.String == "" {
				return fmt.Errorf("no serial/identity sequence found for %s.id", tbl.Name)
			}
			if err := pgTx.QueryRowContext(ctx, fmt.Sprintf("SELECT last_value, is_called FROM %s", quoteRegclass(seqName.String))).Scan(&rep.TargetSeq, &rep.TargetSeqCalled); err != nil {
				return fmt.Errorf("read sequence %s for %s: %w", seqName.String, tbl.Name, err)
			}
			if wantSeq > 0 && (rep.TargetSeq < wantSeq || !rep.TargetSeqCalled) {
				return fmt.Errorf("sequence mismatch on %s: want >= %d (called=true), got %d (called=%v)", tbl.Name, wantSeq, rep.TargetSeq, rep.TargetSeqCalled)
			}
		}

		if tableHasColumn(tbl, "deleted_at") {
			if err := sq.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE deleted_at IS NULL", qt)).Scan(&rep.SourceActive); err != nil {
				return fmt.Errorf("count active source %s: %w", tbl.Name, err)
			}
			if err := pgTx.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE deleted_at IS NULL", qt)).Scan(&rep.TargetActive); err != nil {
				return fmt.Errorf("count active target %s: %w", tbl.Name, err)
			}
			if rep.SourceActive != rep.TargetActive {
				return fmt.Errorf("active (non-soft-deleted) row count mismatch on %s: source=%d target=%d", tbl.Name, rep.SourceActive, rep.TargetActive)
			}
		}
	}

	return nil
}

func verifyTotals(ctx context.Context, sq *sql.DB, pgTx *sql.Tx, rep *Report) error {
	checks := []struct {
		name string
		sql  string
		src  *int64
		dst  *int64
	}{
		{"users.storage", "SELECT COALESCE(SUM(storage), 0) FROM users", &rep.SourceUserStorage, &rep.TargetUserStorage},
		{"entities.size", "SELECT COALESCE(SUM(size), 0) FROM entities", &rep.SourceEntityBytes, &rep.TargetEntityBytes},
		{"files.size", "SELECT COALESCE(SUM(size), 0) FROM files", &rep.SourceFileBytes, &rep.TargetFileBytes},
	}
	for _, ch := range checks {
		if err := sq.QueryRowContext(ctx, ch.sql).Scan(ch.src); err != nil {
			return fmt.Errorf("sum source %s: %w", ch.name, err)
		}
		if err := pgTx.QueryRowContext(ctx, ch.sql).Scan(ch.dst); err != nil {
			return fmt.Errorf("sum target %s: %w", ch.name, err)
		}
		if *ch.src != *ch.dst {
			return fmt.Errorf("total mismatch for %s: source=%d target=%d", ch.name, *ch.src, *ch.dst)
		}
	}
	return nil
}

// quoteRegclass quotes each dot-separated identifier returned by pg_get_serial_sequence.
func quoteRegclass(name string) string {
	parts := strings.Split(name, ".")
	for i, p := range parts {
		p = strings.Trim(p, `"`)
		parts[i] = pq.QuoteIdentifier(p)
	}
	return strings.Join(parts, ".")
}
