// Package dbmigrate provides a schema-aware offline SQLite-to-PostgreSQL
// migration utility for Cloudreve V4.
//
// Design properties:
//   - Works with a dedicated non-superuser PostgreSQL role and normal
//     constraint enforcement (never disables triggers or foreign keys).
//   - Copies raw SQL rows from all Ent schema tables (including soft-deleted
//     records and exact integer primary keys).
//   - Inserts self-referencing tables (e.g. files.file_children) in two passes
//     so foreign keys remain enforced throughout the load.
//   - Preserves sqlite_sequence high-water marks (taking max(sqlite_sequence,
//     MAX(id))) so previously deleted IDs are never reused.
//   - Performs full verification inside the same PostgreSQL transaction before
//     committing; supports --dry-run rollback validation.
package dbmigrate

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/migrate"
	_ "github.com/cloudreve/Cloudreve/v4/ent/runtime"
	"github.com/lib/pq"
	_ "modernc.org/sqlite"
)

// Options configures a SQLite-to-PostgreSQL migration run.
type Options struct {
	SQLitePath          string
	PostgresURL         string
	DryRun              bool
	AllowWAL            bool
	AllowExtraTables    bool
	RepairMediaMetadata bool
	ParentBatchSize     int
	Logf                func(format string, args ...any)
}

// Run executes the offline SQLite-to-PostgreSQL migration and verification.
func Run(ctx context.Context, opts Options) (*Report, error) {
	if opts.SQLitePath == "" {
		return nil, fmt.Errorf("SQLite path is required")
	}
	if opts.PostgresURL == "" {
		return nil, fmt.Errorf("PostgreSQL URL is required")
	}
	const maxParentBatchSize = 32767 // 2 params/row stays under PG's 65535 limit
	if opts.ParentBatchSize <= 0 {
		opts.ParentBatchSize = 5000
	} else if opts.ParentBatchSize > maxParentBatchSize {
		opts.ParentBatchSize = maxParentBatchSize
	}
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	if _, err := os.Stat(opts.SQLitePath); err != nil {
		return nil, fmt.Errorf("stat SQLite DB %q: %w", opts.SQLitePath, err)
	}

	rep := &Report{DryRun: opts.DryRun, RepairMediaMetadata: opts.RepairMediaMetadata}
	if info, err := os.Stat(opts.SQLitePath + "-wal"); err == nil && info.Size() > 0 {
		rep.SourceHasActiveWAL = true
		if !opts.AllowWAL {
			return nil, fmt.Errorf("SQLite WAL file %q is non-empty (%d bytes); stop Cloudreve and checkpoint/close the DB first (or pass --allow-wal for a verified consistent snapshot)", opts.SQLitePath+"-wal", info.Size())
		}
		logf("Warning: proceeding with non-empty WAL file (%d bytes)", info.Size())
	}

	// Open SQLite strictly read-only (while still honoring committed WAL frames).
	// Encode the path as an RFC 3986 file URI so characters like '#', '?', '%',
	// and spaces cannot corrupt query/fragment parsing.
	sqDSN, err := sqliteReadOnlyDSN(opts.SQLitePath)
	if err != nil {
		return nil, fmt.Errorf("build SQLite URI for %q: %w", opts.SQLitePath, err)
	}
	sqDB, err := sql.Open("sqlite", sqDSN)
	if err != nil {
		return nil, fmt.Errorf("open SQLite %q: %w", opts.SQLitePath, err)
	}
	defer sqDB.Close()
	sqDB.SetMaxOpenConns(1)
	if _, err := sqDB.ExecContext(ctx, "PRAGMA query_only = ON;"); err != nil {
		return nil, fmt.Errorf("set SQLite query_only: %w", err)
	}

	tables, err := topologicalTables(migrate.Tables)
	if err != nil {
		return nil, err
	}

	extraTables, err := validateSQLiteSchema(ctx, sqDB, tables, opts.AllowExtraTables)
	if err != nil {
		return nil, err
	}
	rep.ExtraSQLiteTables = extraTables

	sqliteSeq, err := readSQLiteSequences(ctx, sqDB)
	if err != nil {
		return nil, err
	}

	// Open PostgreSQL target and ensure Ent schema exists (works with a
	// non-superuser role owning the target database/schema).
	pgDrv, err := entsql.Open(dialect.Postgres, opts.PostgresURL)
	if err != nil {
		return nil, fmt.Errorf("open PostgreSQL: %w", err)
	}
	defer pgDrv.Close()

	entClient := ent.NewClient(ent.Driver(pgDrv))
	logf("Ensuring target PostgreSQL schema via Ent...")
	if err := entClient.Schema.Create(ctx); err != nil {
		return nil, fmt.Errorf("create target PostgreSQL schema: %w", err)
	}

	pgDB := pgDrv.DB()
	pgTx, err := pgDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin PostgreSQL transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = pgTx.Rollback()
		}
	}()

	// Refuse to load into non-empty target tables.
	for _, tbl := range tables {
		var n int64
		if err := pgTx.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", pq.QuoteIdentifier(tbl.Name))).Scan(&n); err != nil {
			return nil, fmt.Errorf("check target table %s emptiness: %w", tbl.Name, err)
		}
		if n > 0 {
			return nil, fmt.Errorf("target PostgreSQL table %s is not empty (%d rows); refusing to overwrite", tbl.Name, n)
		}
	}

	reportsByName := make(map[string]*TableReport, len(tables))
	for _, tbl := range tables {
		tr := &TableReport{Table: tbl.Name}
		reportsByName[tbl.Name] = tr

		selfRefCols := selfReferenceColumns(tbl)
		copied, updatedParents, repaired, err := copyTable(ctx, sqDB, pgTx, tbl, selfRefCols, opts.ParentBatchSize, opts.RepairMediaMetadata)
		if err != nil {
			return nil, fmt.Errorf("copy table %s: %w", tbl.Name, err)
		}
		tr.TwoPassParents = updatedParents
		if len(repaired) > 0 {
			if rep.RepairedMetadataByKey == nil {
				rep.RepairedMetadataByKey = make(map[string]int64)
			}
			for _, rec := range repaired {
				rep.RepairedMetadata = append(rep.RepairedMetadata, rec)
				rep.RepairedMetadataByKey[rec.Key]++
			}
			logf("Repaired %d malformed media metadata value(s) in %s (values omitted from log)", len(repaired), tbl.Name)
		}
		logf("Copied %s: %d rows", tbl.Name, copied)
	}

	// Reset all PostgreSQL sequences preserving SQLite high-water marks.
	for _, tbl := range tables {
		if !tableHasIncrementID(tbl) {
			continue
		}
		if err := resetSequence(ctx, pgTx, tbl, sqliteSeq[tbl.Name]); err != nil {
			return nil, err
		}
	}

	logf("Verifying row counts, IDs, soft-deletes, sequences, and accounting totals...")
	if err := verifyMigratedData(ctx, sqDB, pgTx, tables, sqliteSeq, reportsByName); err != nil {
		return nil, fmt.Errorf("verification failed: %w", err)
	}
	if len(rep.RepairedMetadata) > 0 {
		if err := verifyRepairedMetadataRows(ctx, pgTx, rep.RepairedMetadata); err != nil {
			return nil, fmt.Errorf("verification failed: %w", err)
		}
	}
	if err := verifyTotals(ctx, sqDB, pgTx, rep); err != nil {
		return nil, fmt.Errorf("verification failed: %w", err)
	}

	rep.Tables = make([]TableReport, 0, len(tables))
	for _, tbl := range tables {
		rep.Tables = append(rep.Tables, *reportsByName[tbl.Name])
	}

	if opts.DryRun {
		logf("Dry-run verification succeeded; rolling back PostgreSQL transaction.")
		if err := pgTx.Rollback(); err != nil {
			return nil, fmt.Errorf("rollback dry-run transaction: %w", err)
		}
		committed = true // prevent defer double-rollback
		return rep, nil
	}

	if err := pgTx.Commit(); err != nil {
		return nil, fmt.Errorf("commit PostgreSQL transaction: %w", err)
	}
	committed = true
	rep.Committed = true
	logf("Migration committed successfully (%d tables).", len(rep.Tables))
	return rep, nil
}

func sqliteReadOnlyDSN(path string) (string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: "mode=ro",
	}
	return u.String(), nil
}

// topologicalTables orders Ent schema tables so every FK target appears before
// its referencing table. Self-referencing FKs (e.g. files.file_children) are
// handled via two-pass loading and ignored during cycle checks.
func topologicalTables(all []*schema.Table) ([]*schema.Table, error) {
	byName := make(map[string]*schema.Table, len(all))
	inDegree := make(map[string]int, len(all))
	dependents := make(map[string][]string, len(all))

	for _, t := range all {
		byName[t.Name] = t
		inDegree[t.Name] = 0
	}

	for _, t := range all {
		seenDeps := make(map[string]struct{})
		for _, fk := range t.ForeignKeys {
			if fk.RefTable == nil || fk.RefTable.Name == t.Name {
				continue
			}
			dep := fk.RefTable.Name
			if _, ok := seenDeps[dep]; ok {
				continue
			}
			seenDeps[dep] = struct{}{}
			inDegree[t.Name]++
			dependents[dep] = append(dependents[dep], t.Name)
		}
	}

	var queue []string
	for _, t := range all {
		if inDegree[t.Name] == 0 {
			queue = append(queue, t.Name)
		}
	}
	sort.Strings(queue)

	ordered := make([]*schema.Table, 0, len(all))
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		ordered = append(ordered, byName[name])

		var ready []string
		for _, child := range dependents[name] {
			inDegree[child]--
			if inDegree[child] == 0 {
				ready = append(ready, child)
			}
		}
		if len(ready) > 0 {
			queue = append(queue, ready...)
			sort.Strings(queue)
		}
	}

	if len(ordered) != len(all) {
		return nil, fmt.Errorf("cyclic foreign key dependency detected across non-self-referencing tables (ordered %d of %d)", len(ordered), len(all))
	}
	return ordered, nil
}

func selfReferenceColumns(tbl *schema.Table) map[string]bool {
	res := make(map[string]bool)
	for _, fk := range tbl.ForeignKeys {
		if fk.RefTable != nil && fk.RefTable.Name == tbl.Name {
			for _, c := range fk.Columns {
				res[c.Name] = true
			}
		}
	}
	return res
}

func validateSQLiteSchema(ctx context.Context, sq *sql.DB, tables []*schema.Table, allowExtra bool) ([]string, error) {
	rows, err := sq.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list SQLite tables: %w", err)
	}
	defer rows.Close()

	sqliteTables := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		sqliteTables[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	expected := make(map[string]bool, len(tables))
	for _, tbl := range tables {
		expected[tbl.Name] = true
		if !sqliteTables[tbl.Name] {
			return nil, fmt.Errorf("source SQLite database is missing required table %q (run Cloudreve V4 schema migration first)", tbl.Name)
		}

		cols, err := readSQLiteColumns(ctx, sq, tbl.Name)
		if err != nil {
			return nil, err
		}
		schemaCols := make(map[string]bool, len(tbl.Columns))
		for _, c := range tbl.Columns {
			schemaCols[c.Name] = true
			if !cols[c.Name] {
				return nil, fmt.Errorf("source SQLite table %q is missing required column %q", tbl.Name, c.Name)
			}
		}
		for col := range cols {
			if !schemaCols[col] {
				return nil, fmt.Errorf("source SQLite table %q contains unexpected column %q not in Ent schema", tbl.Name, col)
			}
		}
	}

	var extra []string
	for name := range sqliteTables {
		if !expected[name] {
			extra = append(extra, name)
		}
	}
	sort.Strings(extra)
	if len(extra) > 0 && !allowExtra {
		return extra, fmt.Errorf("source SQLite database contains unexpected table(s): %s (pass --allow-extra-tables to ignore)", strings.Join(extra, ", "))
	}
	return extra, nil
}

func readSQLiteColumns(ctx context.Context, sq *sql.DB, table string) (map[string]bool, error) {
	rows, err := sq.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", pq.QuoteIdentifier(table)))
	if err != nil {
		return nil, fmt.Errorf("read SQLite columns for %s: %w", table, err)
	}
	defer rows.Close()

	cols := make(map[string]bool)
	for rows.Next() {
		var (
			cid       int
			name      string
			typ       string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dfltValue, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func readSQLiteSequences(ctx context.Context, sq *sql.DB) (map[string]int64, error) {
	seqs := make(map[string]int64)
	var exists int
	if err := sq.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'sqlite_sequence'`).Scan(&exists); err != nil {
		return nil, fmt.Errorf("check sqlite_sequence: %w", err)
	}
	if exists == 0 {
		return seqs, nil
	}

	rows, err := sq.QueryContext(ctx, `SELECT name, seq FROM sqlite_sequence`)
	if err != nil {
		return nil, fmt.Errorf("read sqlite_sequence: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			name string
			seq  int64
		)
		if err := rows.Scan(&name, &seq); err != nil {
			return nil, err
		}
		seqs[name] = seq
	}
	return seqs, rows.Err()
}

type deferredSelfRef struct {
	id       int64
	colName  string
	parentID int64
}

func copyTable(ctx context.Context, sq *sql.DB, pgTx *sql.Tx, tbl *schema.Table, selfRefCols map[string]bool, batchSize int, repairMediaMetadata bool) (int64, int64, []RepairedMetadataRecord, error) {
	colNames := make([]string, len(tbl.Columns))
	quotedCols := make([]string, len(tbl.Columns))
	idIdx := -1
	nameIdx := -1
	for i, c := range tbl.Columns {
		colNames[i] = c.Name
		quotedCols[i] = pq.QuoteIdentifier(c.Name)
		if c.Name == "id" {
			idIdx = i
		}
		if c.Name == "name" {
			nameIdx = i
		}
	}
	isMetadataTable := tbl.Name == "metadata"

	selectSQL := fmt.Sprintf("SELECT %s FROM %s", strings.Join(quotedCols, ", "), pq.QuoteIdentifier(tbl.Name))
	rows, err := sq.QueryContext(ctx, selectSQL)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("query SQLite: %w", err)
	}
	defer rows.Close()

	copyStmt, err := pgTx.PrepareContext(ctx, pq.CopyIn(tbl.Name, colNames...))
	if err != nil {
		return 0, 0, nil, fmt.Errorf("prepare COPY IN: %w", err)
	}

	rawVals := make([]any, len(tbl.Columns))
	scanDest := make([]any, len(tbl.Columns))
	for i := range rawVals {
		scanDest[i] = &rawVals[i]
	}
	converted := make([]any, len(tbl.Columns))
	deferred := make([]deferredSelfRef, 0)
	var repaired []RepairedMetadataRecord

	var count int64
	for rows.Next() {
		if err := rows.Scan(scanDest...); err != nil {
			_ = copyStmt.Close()
			return count, 0, repaired, fmt.Errorf("scan SQLite row %d: %w", count+1, err)
		}

		metaKey := ""
		if repairMediaMetadata && isMetadataTable && nameIdx >= 0 && rawVals[nameIdx] != nil {
			switch v := rawVals[nameIdx].(type) {
			case string:
				metaKey = v
			case []byte:
				metaKey = string(v)
			}
		}

		for i, col := range tbl.Columns {
			var (
				val         any
				wasRepaired bool
			)
			if isMetadataTable && col.Name == "value" && rawVals[i] != nil {
				val, wasRepaired, err = convertMetadataValueStrictOrRepair(rawVals[i], metaKey, repairMediaMetadata)
				if err != nil {
					_ = copyStmt.Close()
					return count, 0, repaired, fmt.Errorf("convert %s.%s (row %d): %w", tbl.Name, col.Name, count+1, err)
				}
				if wasRepaired {
					var rowID int64
					if idIdx >= 0 {
						rowID, err = convertInt64(rawVals[idIdx])
						if err != nil {
							_ = copyStmt.Close()
							return count, 0, repaired, fmt.Errorf("read %s.id (row %d): %w", tbl.Name, count+1, err)
						}
					}
					repaired = append(repaired, RepairedMetadataRecord{ID: rowID, Key: metaKey})
				}
			} else {
				val, err = convertSQLiteValue(tbl.Name, col, rawVals[i])
				if err != nil {
					_ = copyStmt.Close()
					return count, 0, repaired, fmt.Errorf("convert %s.%s (row %d): %w", tbl.Name, col.Name, count+1, err)
				}
			}
			if selfRefCols[col.Name] && val != nil {
				if idIdx < 0 {
					_ = copyStmt.Close()
					return count, 0, repaired, fmt.Errorf("self-referencing table %s has no id column", tbl.Name)
				}
				parentID, err := convertInt64(rawVals[i])
				if err != nil {
					_ = copyStmt.Close()
					return count, 0, repaired, err
				}
				rowID, err := convertInt64(rawVals[idIdx])
				if err != nil {
					_ = copyStmt.Close()
					return count, 0, repaired, err
				}
				deferred = append(deferred, deferredSelfRef{id: rowID, colName: col.Name, parentID: parentID})
				converted[i] = nil
			} else {
				converted[i] = val
			}
		}

		if _, err := copyStmt.ExecContext(ctx, converted...); err != nil {
			_ = copyStmt.Close()
			return count, 0, repaired, fmt.Errorf("COPY row %d: %w", count+1, err)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		_ = copyStmt.Close()
		return count, 0, repaired, fmt.Errorf("iterate SQLite rows: %w", err)
	}
	if _, err := copyStmt.ExecContext(ctx); err != nil {
		_ = copyStmt.Close()
		return count, 0, repaired, fmt.Errorf("flush COPY IN: %w", err)
	}
	if err := copyStmt.Close(); err != nil {
		return count, 0, repaired, fmt.Errorf("close COPY IN: %w", err)
	}

	// Pass 2: apply deferred self-referencing foreign keys with full FK checks active.
	var updated int64
	if len(deferred) > 0 {
		byCol := make(map[string][]deferredSelfRef)
		for _, d := range deferred {
			byCol[d.colName] = append(byCol[d.colName], d)
		}
		for col, items := range byCol {
			for i := 0; i < len(items); i += batchSize {
				end := min(i+batchSize, len(items))
				chunk := items[i:end]
				if err := applySelfRefBatch(ctx, pgTx, tbl.Name, col, chunk); err != nil {
					return count, updated, repaired, err
				}
				updated += int64(len(chunk))
			}
		}
	}

	return count, updated, repaired, nil
}

func applySelfRefBatch(ctx context.Context, pgTx *sql.Tx, table, col string, batch []deferredSelfRef) error {
	var b strings.Builder
	args := make([]any, 0, len(batch)*2)
	b.WriteString("UPDATE ")
	b.WriteString(pq.QuoteIdentifier(table))
	b.WriteString(" AS t SET ")
	b.WriteString(pq.QuoteIdentifier(col))
	b.WriteString(" = v.parent_id FROM (VALUES ")
	for i, item := range batch {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "($%d::bigint, $%d::bigint)", i*2+1, i*2+2)
		args = append(args, item.id, item.parentID)
	}
	b.WriteString(") AS v(id, parent_id) WHERE t.id = v.id")

	res, err := pgTx.ExecContext(ctx, b.String(), args...)
	if err != nil {
		return fmt.Errorf("update self-ref %s.%s: %w", table, col, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected self-ref %s.%s: %w", table, col, err)
	}
	if affected != int64(len(batch)) {
		return fmt.Errorf("self-ref update mismatch on %s.%s: expected %d rows, updated %d", table, col, len(batch), affected)
	}
	return nil
}

func resetSequence(ctx context.Context, pgTx *sql.Tx, tbl *schema.Table, sqliteSeq int64) error {
	var maxID int64
	if err := pgTx.QueryRowContext(ctx, fmt.Sprintf("SELECT COALESCE(MAX(id), 0) FROM %s", pq.QuoteIdentifier(tbl.Name))).Scan(&maxID); err != nil {
		return fmt.Errorf("query max(id) for sequence %s: %w", tbl.Name, err)
	}
	highWater := max(sqliteSeq, maxID)

	var seqName sql.NullString
	if err := pgTx.QueryRowContext(ctx, "SELECT pg_get_serial_sequence($1, 'id')", tbl.Name).Scan(&seqName); err != nil {
		return fmt.Errorf("lookup sequence for %s.id: %w", tbl.Name, err)
	}
	if !seqName.Valid || seqName.String == "" {
		return fmt.Errorf("no serial/identity sequence for %s.id", tbl.Name)
	}

	if highWater > 0 {
		if _, err := pgTx.ExecContext(ctx, "SELECT setval($1::regclass, $2, true)", seqName.String, highWater); err != nil {
			return fmt.Errorf("setval(%s, %d, true): %w", seqName.String, highWater, err)
		}
	} else {
		if _, err := pgTx.ExecContext(ctx, "SELECT setval($1::regclass, 1, false)", seqName.String); err != nil {
			return fmt.Errorf("setval(%s, 1, false): %w", seqName.String, err)
		}
	}
	return nil
}
