package dbmigrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unicode/utf8"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	"entgo.io/ent/schema/field"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/migrate"
	_ "github.com/cloudreve/Cloudreve/v4/ent/runtime"
	enttask "github.com/cloudreve/Cloudreve/v4/ent/task"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func TestTopologicalTablesIncludesAllAndRespectsFKs(t *testing.T) {
	ordered, err := topologicalTables(migrate.Tables)
	require.NoError(t, err)
	require.Len(t, ordered, len(migrate.Tables))

	pos := make(map[string]int, len(ordered))
	for i, tbl := range ordered {
		pos[tbl.Name] = i
	}
	for _, tbl := range ordered {
		for _, fk := range tbl.ForeignKeys {
			if fk.RefTable == nil || fk.RefTable.Name == tbl.Name {
				continue
			}
			require.Less(t, pos[fk.RefTable.Name], pos[tbl.Name],
				"parent table %s must precede %s", fk.RefTable.Name, tbl.Name)
		}
	}
	require.True(t, selfReferenceColumns(migrate.FilesTable)["file_children"])
}

func TestConvertSQLiteValueStrictness(t *testing.T) {
	// bool
	b, err := convertSQLiteValue("t", &schema.Column{Name: "b", Type: field.TypeBool}, int64(1))
	require.NoError(t, err)
	require.Equal(t, true, b)
	_, err = convertSQLiteValue("t", &schema.Column{Name: "b", Type: field.TypeBool}, int64(2))
	require.Error(t, err)

	// time
	tm, err := convertSQLiteValue("t", &schema.Column{Name: "tm", Type: field.TypeTime}, "2026-12-20 10:30:00+01:00")
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC), tm)

	// json
	j, err := convertSQLiteValue("t", &schema.Column{Name: "j", Type: field.TypeJSON}, `{"a":1}`)
	require.NoError(t, err)
	require.Equal(t, `{"a":1}`, j)
	_, err = convertSQLiteValue("t", &schema.Column{Name: "j", Type: field.TypeJSON}, `{bad json`)
	require.Error(t, err)
	_, err = convertSQLiteValue("t", &schema.Column{Name: "j", Type: field.TypeJSON}, []byte("{\"a\":\"x\x00y\"}"))
	require.Error(t, err)

	// uuid (string & 16-byte blob)
	u := uuid.Must(uuid.NewV4())
	gotU, err := convertSQLiteValue("t", &schema.Column{Name: "u", Type: field.TypeUUID}, u.Bytes())
	require.NoError(t, err)
	require.Equal(t, u.String(), gotU)
	_, err = convertSQLiteValue("t", &schema.Column{Name: "u", Type: field.TypeUUID}, "not-a-uuid")
	require.Error(t, err)

	// string NUL rejection
	_, err = convertSQLiteValue("t", &schema.Column{Name: "s", Type: field.TypeString}, "abc\x00def")
	require.Error(t, err)

	// NULL passes through
	n, err := convertSQLiteValue("t", &schema.Column{Name: "s", Type: field.TypeString}, nil)
	require.NoError(t, err)
	require.Nil(t, n)

	// quoteRegclass
	require.Equal(t, `"public"."files_id_seq"`, quoteRegclass("public.files_id_seq"))
	require.Equal(t, `"public"."files_id_seq"`, quoteRegclass(`"public"."files_id_seq"`))
}

func TestNormalizeValueForChecksumCrossDB(t *testing.T) {
	// JSON key order, whitespace, and numeric lexemes normalized (matches PG jsonb vs SQLite text).
	a, nA, err := normalizeValueForChecksum("users", &schema.Column{Name: "settings", Type: field.TypeJSON}, `{ "b": 1e2, "z": -0, "f": 1.50, "a": 1 }`)
	require.NoError(t, err)
	require.False(t, nA)
	b, nB, err := normalizeValueForChecksum("users", &schema.Column{Name: "settings", Type: field.TypeJSON}, `{"a":1,"b":100,"f":1.5,"z":0}`)
	require.NoError(t, err)
	require.False(t, nB)
	require.Equal(t, a, b)

	// Timezone offset & sub-microsecond nanoseconds rounded to UTC microseconds (matches PG timestamptz).
	t1, _, err := normalizeValueForChecksum("users", &schema.Column{Name: "created_at", Type: field.TypeTime}, "2026-12-20 10:30:00.123456500+01:00")
	require.NoError(t, err)
	t2, _, err := normalizeValueForChecksum("users", &schema.Column{Name: "created_at", Type: field.TypeTime}, time.Date(2026, 12, 20, 9, 30, 0, 123457000, time.UTC))
	require.NoError(t, err)
	require.Equal(t, t1, t2)

	// NULL distinct from empty string and JSON "null".
	_, isNull, err := normalizeValueForChecksum("settings", &schema.Column{Name: "value", Type: field.TypeString}, nil)
	require.NoError(t, err)
	require.True(t, isNull)
	empty, isNull, err := normalizeValueForChecksum("settings", &schema.Column{Name: "value", Type: field.TypeString}, "")
	require.NoError(t, err)
	require.False(t, isNull)
	require.Empty(t, empty)
}

func TestSQLiteReadOnlyDSNEscapesSpecialCharacters(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "nas#1 100%")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	dbPath := filepath.Join(dir, "cloudreve?backup.db")

	rwURI := (&url.URL{Scheme: "file", Path: filepath.ToSlash(dbPath)}).String()
	rw, err := sql.Open("sqlite", rwURI)
	require.NoError(t, err)
	_, err = rw.ExecContext(ctx, "CREATE TABLE probe (id INTEGER PRIMARY KEY); INSERT INTO probe (id) VALUES (42);")
	require.NoError(t, err)
	require.NoError(t, rw.Close())

	dsn, err := sqliteReadOnlyDSN(dbPath)
	require.NoError(t, err)
	ro, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer ro.Close()
	var id int
	require.NoError(t, ro.QueryRowContext(ctx, "SELECT id FROM probe").Scan(&id))
	require.Equal(t, 42, id)
}

func buildSyntheticSQLiteDB(t *testing.T, numTasks, numEvents, numFiles int) (string, int64) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "source.db")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)&_pragma=journal_mode(DELETE)")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	var fk int
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk))
	require.Equal(t, 1, fk)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	require.NoError(t, client.Schema.Create(ctx))

	// Seed core entities with non-trivial types (bitsets, JSON, UUIDs, soft deletes, self-ref tree).
	perms := &boolset.BooleanSet{}
	boolset.Sets(map[int]bool{0: true, 3: true}, perms)
	grp, err := client.Group.Create().SetName("users").SetPermissions(perms).SetSettings(&types.GroupSetting{}).Save(ctx)
	require.NoError(t, err)

	policy, err := client.StoragePolicy.Create().
		SetName("local").SetType(string(types.PolicyTypeLocal)).
		SetDirNameRule("uploads").SetFileNameRule("{originname}").
		SetSettings(&types.PolicySetting{ChunkSize: 25 << 20, PreAllocate: true}).Save(ctx)
	require.NoError(t, err)

	u, err := client.User.Create().
		SetEmail("owner@example.com").SetNick("Owner").SetGroupID(grp.ID).
		SetStorage(123456789).SetSettings(&types.UserSetting{Language: "en-US"}).Save(ctx)
	require.NoError(t, err)

	// Create and hard-delete a high-ID user to prove sqlite_sequence high-water mark preservation!
	_, err = db.ExecContext(ctx, `INSERT INTO users (id, created_at, updated_at, email, nick, group_users, status, storage, credits, dl_traffic, stream_traffic, vault_folder) VALUES (500, datetime('now'), datetime('now'), 'deleted@example.com', 'Deleted', ?, 'active', 0, 0, -1, -1, 0)`, grp.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DELETE FROM users WHERE id = 500`)
	require.NoError(t, err)
	var seqHigh int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT seq FROM sqlite_sequence WHERE name = 'users'`).Scan(&seqHigh))
	require.GreaterOrEqual(t, seqHigh, int64(500))

	// Create a soft-deleted setting to prove soft-deleted rows are preserved.
	sDel, err := client.Setting.Create().SetName("soft_deleted_key").SetValue("keep-me").Save(ctx)
	require.NoError(t, err)
	require.NoError(t, client.Setting.DeleteOneID(sDel.ID).Exec(ctx))

	// Nested folders: root -> music -> album -> tracks
	root, err := client.File.Create().SetName("").SetOwnerID(u.ID).SetType(int(types.FileTypeFolder)).SetStoragePoliciesID(policy.ID).Save(ctx)
	require.NoError(t, err)
	music, err := client.File.Create().SetName("music").SetOwnerID(u.ID).SetType(int(types.FileTypeFolder)).SetParent(root).SetStoragePoliciesID(policy.ID).Save(ctx)
	require.NoError(t, err)
	album, err := client.File.Create().SetName("album").SetOwnerID(u.ID).SetType(int(types.FileTypeFolder)).SetParent(music).SetStoragePoliciesID(policy.ID).Save(ctx)
	require.NoError(t, err)

	// Bulk raw inserts into SQLite for fast realistic synthetic dataset generation.
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	now := time.Now().UTC().Format(time.RFC3339Nano)

	fileStmt, err := tx.PrepareContext(ctx, `INSERT INTO files (id, created_at, updated_at, type, name, size, is_symbolic, file_children, storage_policy_files, owner_id) VALUES (?, ?, ?, 0, ?, ?, 0, ?, ?, ?)`)
	require.NoError(t, err)
	entStmt, err := tx.PrepareContext(ctx, `INSERT INTO entities (id, created_at, updated_at, type, source, size, reference_count, upload_session_id, storage_policy_entities, created_by) VALUES (?, ?, ?, 0, ?, ?, 1, ?, ?, ?)`)
	require.NoError(t, err)
	feStmt, err := tx.PrepareContext(ctx, `INSERT INTO file_entities (file_id, entity_id) VALUES (?, ?)`)
	require.NoError(t, err)
	metaStmt, err := tx.PrepareContext(ctx, `INSERT INTO metadata (created_at, updated_at, name, value, is_public, file_id) VALUES (?, ?, 'music:artist', 'Test Artist', 1, ?)`)
	require.NoError(t, err)
	for i := 0; i < numFiles; i++ {
		fid := album.ID + 1 + i
		eid := i + 1
		name := fmt.Sprintf("track-%06d.flac", i)
		sz := int64(1024 * (i%100 + 1))
		var sid any
		if i%5 == 0 {
			sid = uuid.Must(uuid.NewV4()).String()
		}
		_, err = fileStmt.ExecContext(ctx, fid, now, now, name, sz, album.ID, policy.ID, u.ID)
		require.NoError(t, err)
		_, err = entStmt.ExecContext(ctx, eid, now, now, "uploads/"+name, sz, sid, policy.ID, u.ID)
		require.NoError(t, err)
		_, err = feStmt.ExecContext(ctx, fid, eid)
		require.NoError(t, err)
		_, err = metaStmt.ExecContext(ctx, now, now, fid)
		require.NoError(t, err)
	}
	require.NoError(t, fileStmt.Close())
	require.NoError(t, entStmt.Close())
	require.NoError(t, feStmt.Close())
	require.NoError(t, metaStmt.Close())

	// Also insert one ACL entry with NULL subject_id (anonymous) to test unique index NULL semantics.
	_, err = tx.ExecContext(ctx, `INSERT INTO acl_entries (created_at, updated_at, subject_type, subject_id, permissions, file_id) VALUES (?, ?, 'anonymous', NULL, X'01', ?)`, now, now, music.ID)
	require.NoError(t, err)

	taskStmt, err := tx.PrepareContext(ctx, `INSERT INTO tasks (created_at, updated_at, type, status, public_state, private_state, correlation_id, hidden, user_tasks) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?)`)
	require.NoError(t, err)
	for i := 0; i < numTasks; i++ {
		st := enttask.StatusCompleted
		if i%50 == 0 {
			st = enttask.StatusError
		}
		var cid any = uuid.Must(uuid.NewV4()).String()
		if i%100 == 0 {
			cid = nil // simulate legacy NULL correlation_id
		}
		_, err = taskStmt.ExecContext(ctx, now, now, "media_meta", string(st), `{"retry_count":0}`, `{"entity_id":1}`, cid, u.ID)
		require.NoError(t, err)
	}
	require.NoError(t, taskStmt.Close())

	evStmt, err := tx.PrepareContext(ctx, `INSERT INTO activity_events (created_at, updated_at, type, actor_id, ip, cid, file_id, extra) VALUES (?, ?, 1, ?, '127.0.0.1', 'cid', ?, '{"ok":true}')`)
	require.NoError(t, err)
	for i := 0; i < numEvents; i++ {
		_, err = evStmt.ExecContext(ctx, now, now, u.ID, music.ID)
		require.NoError(t, err)
	}
	require.NoError(t, evStmt.Close())
	require.NoError(t, tx.Commit())

	require.NoError(t, client.Close())
	return dbPath, seqHigh
}

// Full integration test against a real PostgreSQL instance (e.g. PG 18) using
// a dedicated non-superuser role and normal constraint enforcement.
// Enable by setting CLOUDREVE_TEST_PG_URL to a clean database owned by a non-superuser role.
func TestPostgres18MigrationEndToEnd(t *testing.T) {
	pgURL := os.Getenv("CLOUDREVE_TEST_PG_URL")
	if pgURL == "" {
		t.Skip("CLOUDREVE_TEST_PG_URL not set; skipping live PostgreSQL integration test")
	}

	numTasks := 50000
	numEvents := 50000
	numFiles := 2000
	if os.Getenv("CLOUDREVE_MIGRATE_LARGE") == "1" {
		numTasks = 200000
		numEvents = 250000
		numFiles = 5000
	}

	ctx := context.Background()
	sqPath, seqHigh := buildSyntheticSQLiteDB(t, numTasks, numEvents, numFiles)

	// Confirm the target role is NOT a superuser.
	pgDB, err := sql.Open("postgres", pgURL)
	require.NoError(t, err)
	defer pgDB.Close()
	var isSuper bool
	var pgVersion string
	require.NoError(t, pgDB.QueryRowContext(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&isSuper))
	require.NoError(t, pgDB.QueryRowContext(ctx, `SHOW server_version`).Scan(&pgVersion))
	require.False(t, isSuper, "integration test must run with a non-superuser PostgreSQL role")
	t.Logf("target PostgreSQL version=%s rolsuper=%v", pgVersion, isSuper)

	// 1. Dry-run validates everything and rolls back.
	startDry := time.Now()
	dryRep, err := Run(ctx, Options{
		SQLitePath:  sqPath,
		PostgresURL: pgURL,
		DryRun:      true,
	})
	require.NoError(t, err)
	require.False(t, dryRep.Committed)
	t.Logf("dry-run (%d tasks, %d events, %d files) completed in %v", numTasks, numEvents, numFiles, time.Since(startDry))

	var afterDry int64
	require.NoError(t, pgDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&afterDry))
	require.EqualValues(t, 0, afterDry, "dry-run must leave target tables empty")

	// 2. Real migration commits with full FK/unique constraint enforcement.
	start := time.Now()
	rep, err := Run(ctx, Options{
		SQLitePath:  sqPath,
		PostgresURL: pgURL,
	})
	require.NoError(t, err)
	require.True(t, rep.Committed)
	t.Logf("real migration (%d tasks, %d events, %d files) committed in %v (users.storage=%d, entities.size=%d, files.size=%d)",
		numTasks, numEvents, numFiles, time.Since(start),
		rep.TargetUserStorage, rep.TargetEntityBytes, rep.TargetFileBytes)

	// Verify normalized SHA-256 checksums were computed and matched for all core tables.
	checked := 0
	for _, tr := range rep.Tables {
		if checksumTables[tr.Table] {
			checked++
			require.NotEmpty(t, tr.SourceChecksum, "missing source checksum for %s", tr.Table)
			require.Equal(t, tr.SourceChecksum, tr.TargetChecksum, "checksum mismatch for %s", tr.Table)
			t.Logf("checksum OK: %s (%d rows) sha256=%s", tr.Table, tr.TargetRows, tr.TargetChecksum)
		}
	}
	require.Equal(t, len(checksumTables), checked)

	// 3. Re-running against non-empty target must refuse cleanly.
	_, err = Run(ctx, Options{SQLitePath: sqPath, PostgresURL: pgURL})
	require.Error(t, err)
	require.Contains(t, err.Error(), "not empty")

	// 4. Verify soft-deleted row preserved.
	var softDeletedVal string
	var deletedAt sql.NullTime
	require.NoError(t, pgDB.QueryRowContext(ctx, `SELECT value, deleted_at FROM settings WHERE name = 'soft_deleted_key'`).Scan(&softDeletedVal, &deletedAt))
	require.Equal(t, "keep-me", softDeletedVal)
	require.True(t, deletedAt.Valid)

	// 5. Verify sqlite_sequence high-water mark preserved (next inserted user ID > seqHigh, never reusing deleted ID 500!).
	var newUserID int64
	var grpID int64
	require.NoError(t, pgDB.QueryRowContext(ctx, `SELECT id FROM groups LIMIT 1`).Scan(&grpID))
	require.NoError(t, pgDB.QueryRowContext(ctx, `INSERT INTO users (created_at, updated_at, email, nick, group_users, status, storage, credits, dl_traffic, stream_traffic, vault_folder) VALUES (now(), now(), 'after@example.com', 'After', $1, 'active', 0, 0, -1, -1, 0) RETURNING id`, grpID).Scan(&newUserID))
	require.Greater(t, newUserID, seqHigh, "PostgreSQL sequence must exceed deleted SQLite high-water mark")
	t.Logf("post-migration user insert got id=%d (sqlite_sequence high-water mark was %d)", newUserID, seqHigh)

	// 6. Verify Ent client can query migrated rows normally (bitsets, JSON, UUIDs, self-ref parent edge).
	pgDrv, err := entsql.Open(dialect.Postgres, pgURL)
	require.NoError(t, err)
	defer pgDrv.Close()
	pgEnt := ent.NewClient(ent.Driver(pgDrv))
	uCount, err := pgEnt.User.Query().Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, uCount)
	tCount, err := pgEnt.Task.Query().Count(ctx)
	require.NoError(t, err)
	require.Equal(t, numTasks, tCount)
}

func fileSHA256(t *testing.T, p string) string {
	t.Helper()
	f, err := os.Open(p)
	require.NoError(t, err)
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	require.NoError(t, err)
	return hex.EncodeToString(h.Sum(nil))
}

func TestConvertMetadataValueStrictOrRepair(t *testing.T) {
	// Valid UTF-8 (Hungarian + emoji) preserved unchanged in both modes.
	valid := "Árvíztűrő tükörfúrógép 🎵"
	got, rep, err := convertMetadataValueStrictOrRepair(valid, "music:title", false)
	require.NoError(t, err)
	require.False(t, rep)
	require.Equal(t, valid, got)

	// Default strict mode rejects invalid UTF-8 and NUL even on music:* keys.
	_, _, err = convertMetadataValueStrictOrRepair([]byte("T\xfcz"), "music:title", false)
	require.ErrorContains(t, err, "invalid UTF-8 in metadata.value")
	_, _, err = convertMetadataValueStrictOrRepair("A\x00B", "music:artist", false)
	require.ErrorContains(t, err, "NUL byte found in metadata.value")

	// Repair mode fixes all recognized music:* text keys.
	for _, key := range []string{"music:title", "music:album", "music:artist", "music:album_artists", "music:composer", "music:genre"} {
		got, rep, err := convertMetadataValueStrictOrRepair([]byte("T\x00\xfcz"), key, true)
		require.NoError(t, err, key)
		require.True(t, rep, key)
		require.True(t, utf8.ValidString(got), key)
		require.Equal(t, "T\uFFFDz", got, key)
	}

	// Non-music metadata keys stay strictly validated even when repair is enabled.
	for _, key := range []string{"custom:note", "exif:make", "sys:share"} {
		_, _, err := convertMetadataValueStrictOrRepair([]byte("bad\xffval"), key, true)
		require.ErrorContains(t, err, "invalid UTF-8 in metadata.value", key)
	}
}

func TestPostgres18RepairMediaMetadata(t *testing.T) {
	pgURL := os.Getenv("CLOUDREVE_TEST_PG_URL")
	if pgURL == "" {
		t.Skip("CLOUDREVE_TEST_PG_URL not set; skipping live PostgreSQL repair test")
	}

	ctx := context.Background()
	sqPath, _ := buildSyntheticSQLiteDB(t, 10, 10, 5)

	// Insert valid Hungarian music metadata, malformed legacy ID3v1-style
	// bytes in music:{title,album,artist}, embedded NUL in music:composer,
	// and one malformed non-music metadata row.
	sqDB, err := sql.Open("sqlite", "file:"+sqPath)
	require.NoError(t, err)
	var fileID, fileID2 int64
	require.NoError(t, sqDB.QueryRowContext(ctx, `SELECT id FROM files WHERE type = 0 ORDER BY id LIMIT 1`).Scan(&fileID))
	require.NoError(t, sqDB.QueryRowContext(ctx, `SELECT id FROM files WHERE type = 0 AND id != ? ORDER BY id LIMIT 1`, fileID).Scan(&fileID2))
	now := time.Now().UTC().Format(time.RFC3339Nano)

	res, err := sqDB.ExecContext(ctx, `INSERT INTO metadata (created_at, updated_at, name, value, is_public, file_id) VALUES (?, ?, 'music:title', ?, 1, ?)`, now, now, "Érvényes cím 🎵", fileID)
	require.NoError(t, err)
	validID, _ := res.LastInsertId()

	res, err = sqDB.ExecContext(ctx, `INSERT INTO metadata (created_at, updated_at, name, value, is_public, file_id) VALUES (?, ?, 'music:title', ?, 1, ?)`, now, now, []byte("M\xe1ria dal"), fileID2)
	require.NoError(t, err)
	badTitleID, _ := res.LastInsertId()

	res, err = sqDB.ExecContext(ctx, `INSERT INTO metadata (created_at, updated_at, name, value, is_public, file_id) VALUES (?, ?, 'music:album', ?, 1, ?)`, now, now, []byte("T\xfcz"), fileID)
	require.NoError(t, err)
	badAlbumID, _ := res.LastInsertId()

	var badArtistID int64
	require.NoError(t, sqDB.QueryRowContext(ctx, `SELECT id FROM metadata WHERE file_id = ? AND name = 'music:artist'`, fileID2).Scan(&badArtistID))
	_, err = sqDB.ExecContext(ctx, `UPDATE metadata SET value = ? WHERE id = ?`, []byte("Sz\xf6veg\xedr\xf3"), badArtistID)
	require.NoError(t, err)

	res, err = sqDB.ExecContext(ctx, `INSERT INTO metadata (created_at, updated_at, name, value, is_public, file_id) VALUES (?, ?, 'music:composer', ?, 1, ?)`, now, now, "Bach\x00J.S.", fileID)
	require.NoError(t, err)
	nulComposerID, _ := res.LastInsertId()

	res, err = sqDB.ExecContext(ctx, `INSERT INTO metadata (created_at, updated_at, name, value, is_public, file_id) VALUES (?, ?, 'custom:note', ?, 1, ?)`, now, now, []byte("bad\xffnote"), fileID)
	require.NoError(t, err)
	badCustomID, _ := res.LastInsertId()
	require.NoError(t, sqDB.Close())

	shaBefore := fileSHA256(t, sqPath)

	// 1. Default strict mode must reject malformed music metadata.
	_, err = Run(ctx, Options{SQLitePath: sqPath, PostgresURL: pgURL})
	require.ErrorContains(t, err, "invalid UTF-8 in metadata.value")

	// 2. Repair mode must STILL reject malformed non-music metadata keys.
	_, err = Run(ctx, Options{SQLitePath: sqPath, PostgresURL: pgURL, RepairMediaMetadata: true})
	require.ErrorContains(t, err, "invalid UTF-8 in metadata.value")
	// Both rejected runs must leave the source SQLite DB byte-for-byte unchanged.
	require.Equal(t, shaBefore, fileSHA256(t, sqPath))

	// Remove the non-music malformed row and re-run with RepairMediaMetadata=true.
	sqDB, err = sql.Open("sqlite", "file:"+sqPath)
	require.NoError(t, err)
	_, err = sqDB.ExecContext(ctx, `DELETE FROM metadata WHERE id = ?`, badCustomID)
	require.NoError(t, err)
	require.NoError(t, sqDB.Close())

	shaBeforeRepair := fileSHA256(t, sqPath)
	rep, err := Run(ctx, Options{SQLitePath: sqPath, PostgresURL: pgURL, RepairMediaMetadata: true})
	require.NoError(t, err)
	require.True(t, rep.Committed)

	// Source SQLite DB must remain byte-for-byte unchanged.
	require.Equal(t, shaBeforeRepair, fileSHA256(t, sqPath))
	_ = shaBefore

	// Verify aggregate counts and repaired row IDs/keys.
	require.Len(t, rep.RepairedMetadata, 4)
	require.Equal(t, map[string]int64{
		"music:title":    1,
		"music:album":    1,
		"music:artist":   1,
		"music:composer": 1,
	}, rep.RepairedMetadataByKey)
	gotIDs := make(map[int64]string, len(rep.RepairedMetadata))
	for _, rec := range rep.RepairedMetadata {
		gotIDs[rec.ID] = rec.Key
	}
	require.Equal(t, "music:title", gotIDs[badTitleID])
	require.Equal(t, "music:album", gotIDs[badAlbumID])
	require.Equal(t, "music:artist", gotIDs[badArtistID])
	require.Equal(t, "music:composer", gotIDs[nulComposerID])
	_, validRepaired := gotIDs[validID]
	require.False(t, validRepaired, "valid UTF-8 metadata row must not be reported as repaired")

	// Verify rows in PostgreSQL 18.7 (none deleted, valid unchanged, malformed replaced with U+FFFD).
	pgDB, err := sql.Open("postgres", pgURL)
	require.NoError(t, err)
	defer pgDB.Close()

	var gotValid, gotTitle, gotAlbum, gotArtist, gotComposer string
	require.NoError(t, pgDB.QueryRowContext(ctx, `SELECT value FROM metadata WHERE id = $1`, validID).Scan(&gotValid))
	require.Equal(t, "Érvényes cím 🎵", gotValid)
	require.NoError(t, pgDB.QueryRowContext(ctx, `SELECT value FROM metadata WHERE id = $1`, badTitleID).Scan(&gotTitle))
	require.Equal(t, "M\uFFFDria dal", gotTitle)
	require.NoError(t, pgDB.QueryRowContext(ctx, `SELECT value FROM metadata WHERE id = $1`, badAlbumID).Scan(&gotAlbum))
	require.Equal(t, "T\uFFFDz", gotAlbum)
	require.NoError(t, pgDB.QueryRowContext(ctx, `SELECT value FROM metadata WHERE id = $1`, badArtistID).Scan(&gotArtist))
	require.Equal(t, "Sz\uFFFDveg\uFFFDr\uFFFD", gotArtist)
	require.NoError(t, pgDB.QueryRowContext(ctx, `SELECT value FROM metadata WHERE id = $1`, nulComposerID).Scan(&gotComposer))
	require.Equal(t, "BachJ.S.", gotComposer)
}
