package dbmigrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql/schema"
	"entgo.io/ent/schema/field"
	"github.com/lib/pq"
)

// checksumTables lists core application tables that undergo normalized
// row-by-row SHA-256 content verification between SQLite and PostgreSQL.
var checksumTables = map[string]bool{
	"users":            true,
	"settings":         true,
	"storage_policies": true,
	"files":            true,
	"entities":         true,
	"file_entities":    true,
}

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
	TwoPassParents  int64  // non-null self-reference parent updates performed
	SourceChecksum  string // normalized SHA-256 hex digest (for core tables)
	TargetChecksum  string
}

// RepairedMetadataRecord identifies a metadata row repaired during migration
// when RepairMediaMetadata is enabled. User metadata values are intentionally
// omitted to avoid leaking sensitive content into reports or logs.
type RepairedMetadataRecord struct {
	ID  int64
	Key string
}

// Report summarizes an entire migration run.
type Report struct {
	Tables                []TableReport
	SourceUserStorage     int64
	TargetUserStorage     int64
	SourceEntityBytes     int64
	TargetEntityBytes     int64
	SourceFileBytes       int64
	TargetFileBytes       int64
	Committed             bool
	DryRun                bool
	ExtraSQLiteTables     []string
	SourceHasActiveWAL    bool
	RepairMediaMetadata   bool
	RepairedMetadata      []RepairedMetadataRecord
	RepairedMetadataByKey map[string]int64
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

type rowQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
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

		if checksumTables[tbl.Name] {
			srcSum, err := computeTableChecksum(ctx, sq, tbl)
			if err != nil {
				return fmt.Errorf("checksum source %s: %w", tbl.Name, err)
			}
			dstSum, err := computeTableChecksum(ctx, pgTx, tbl)
			if err != nil {
				return fmt.Errorf("checksum target %s: %w", tbl.Name, err)
			}
			rep.SourceChecksum = srcSum
			rep.TargetChecksum = dstSum
			if srcSum != dstSum {
				return fmt.Errorf("content checksum mismatch on %s: source=%s target=%s", tbl.Name, srcSum, dstSum)
			}
		}
	}

	return nil
}

// verifyRepairedMetadataRows confirms every intentionally repaired metadata row
// was preserved in PostgreSQL with its expected key (never silently dropped).
func verifyRepairedMetadataRows(ctx context.Context, pgTx *sql.Tx, repaired []RepairedMetadataRecord) error {
	const batchSize = 5000
	expected := make(map[int64]string, len(repaired))
	ids := make([]int64, 0, len(repaired))
	for _, rec := range repaired {
		if _, dup := expected[rec.ID]; !dup {
			expected[rec.ID] = rec.Key
			ids = append(ids, rec.ID)
		}
	}

	found := 0
	for i := 0; i < len(ids); i += batchSize {
		end := min(i+batchSize, len(ids))
		chunk := ids[i:end]
		rows, err := pgTx.QueryContext(ctx, `SELECT id, name FROM metadata WHERE id = ANY($1)`, pq.Array(chunk))
		if err != nil {
			return fmt.Errorf("verify repaired metadata rows: %w", err)
		}
		for rows.Next() {
			var (
				id   int64
				name string
			)
			if err := rows.Scan(&id, &name); err != nil {
				rows.Close()
				return fmt.Errorf("scan repaired metadata row: %w", err)
			}
			want, ok := expected[id]
			if !ok {
				rows.Close()
				return fmt.Errorf("unexpected metadata row id=%d in repair verification", id)
			}
			if name != want {
				rows.Close()
				return fmt.Errorf("repaired metadata key mismatch for id=%d: want %q got %q", id, want, name)
			}
			found++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate repaired metadata rows: %w", err)
		}
		rows.Close()
	}

	if found != len(expected) {
		return fmt.Errorf("repaired metadata row count mismatch: expected %d rows preserved, found %d", len(expected), found)
	}
	return nil
}

func computeTableChecksum(ctx context.Context, q rowQueryer, tbl *schema.Table) (string, error) {
	colNames := make([]string, len(tbl.Columns))
	for i, c := range tbl.Columns {
		colNames[i] = pq.QuoteIdentifier(c.Name)
	}
	orderCols := make([]string, len(tbl.PrimaryKey))
	for i, pk := range tbl.PrimaryKey {
		orderCols[i] = pq.QuoteIdentifier(pk.Name) + " ASC"
	}
	query := fmt.Sprintf("SELECT %s FROM %s", strings.Join(colNames, ", "), pq.QuoteIdentifier(tbl.Name))
	if len(orderCols) > 0 {
		query += " ORDER BY " + strings.Join(orderCols, ", ")
	}

	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	h := sha256.New()
	rawVals := make([]any, len(tbl.Columns))
	scanDest := make([]any, len(tbl.Columns))
	for i := range rawVals {
		scanDest[i] = &rawVals[i]
	}

	var lenBuf [8]byte
	for rows.Next() {
		if err := rows.Scan(scanDest...); err != nil {
			return "", err
		}
		for i, col := range tbl.Columns {
			norm, isNull, err := normalizeValueForChecksum(tbl.Name, col, rawVals[i])
			if err != nil {
				return "", fmt.Errorf("normalize %s.%s: %w", tbl.Name, col.Name, err)
			}
			if isNull {
				h.Write([]byte{0})
				continue
			}
			h.Write([]byte{1})
			binary.BigEndian.PutUint64(lenBuf[:], uint64(len(norm)))
			h.Write(lenBuf[:])
			h.Write(norm)
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// normalizeValueForChecksum converts a value from either SQLite or PostgreSQL
// into a deterministic canonical byte representation accounting for legitimate
// cross-database representation differences (UTC microsecond timestamps, jsonb
// key ordering/whitespace, bytea hex, bool, lowercase UUID).
func normalizeValueForChecksum(table string, col *schema.Column, raw any) ([]byte, bool, error) {
	if raw == nil {
		return nil, true, nil
	}
	val, err := convertSQLiteValue(table, col, raw)
	if err != nil {
		return nil, false, err
	}
	if val == nil {
		return nil, true, nil
	}

	switch col.Type {
	case field.TypeBool:
		if val.(bool) {
			return []byte("true"), false, nil
		}
		return []byte("false"), false, nil
	case field.TypeInt, field.TypeInt64:
		return []byte(strconv.FormatInt(val.(int64), 10)), false, nil
	case field.TypeTime:
		// PostgreSQL timestamptz stores microsecond precision and rounds half-up.
		t := val.(time.Time).UTC().Round(time.Microsecond)
		return []byte(t.Format("2006-01-02T15:04:05.000000Z")), false, nil
	case field.TypeBytes:
		return []byte(hex.EncodeToString(val.([]byte))), false, nil
	case field.TypeJSON:
		canon, err := canonicalizeJSON(val.(string))
		if err != nil {
			return nil, false, err
		}
		return canon, false, nil
	case field.TypeUUID:
		return []byte(strings.ToLower(val.(string))), false, nil
	case field.TypeString, field.TypeEnum:
		return []byte(val.(string)), false, nil
	default:
		return nil, false, fmt.Errorf("unsupported checksum type %s", col.Type)
	}
}

func canonicalizeJSON(s string) ([]byte, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, err
	}
	parsed = normalizeJSONNumbers(parsed)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(parsed); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// normalizeJSONNumbers rewrites JSON number lexemes (e.g. "1e2", "-0", "1.50")
// into a single canonical decimal form matching PostgreSQL jsonb normalization.
func normalizeJSONNumbers(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, elem := range x {
			x[k] = normalizeJSONNumbers(elem)
		}
		return x
	case []any:
		for i, elem := range x {
			x[i] = normalizeJSONNumbers(elem)
		}
		return x
	case json.Number:
		r, ok := new(big.Rat).SetString(x.String())
		if !ok {
			return x
		}
		if r.Sign() == 0 {
			return json.Number("0")
		}
		if r.IsInt() {
			return json.Number(r.Num().String())
		}
		// Exact finite decimal for JSON numbers (denominator has only 2 and 5 factors).
		prec, exact := r.FloatPrec()
		if exact {
			return json.Number(r.FloatString(prec))
		}
		return x
	default:
		return v
	}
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
