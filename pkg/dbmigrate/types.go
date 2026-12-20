package dbmigrate

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"entgo.io/ent/dialect/sql/schema"
	"entgo.io/ent/schema/field"
	"github.com/gofrs/uuid"
)

var sqliteTimeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999 -0700 MST",
	"2006-01-02 15:04:05.999999999+00:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05-07:00",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
}

// convertSQLiteValue converts a raw value scanned from SQLite into a strict
// PostgreSQL-compatible value matching the Ent schema column definition.
// It fails loudly on NUL bytes, invalid UTF-8, invalid JSON, malformed UUIDs,
// or unparseable timestamps instead of silently corrupting data.
func convertSQLiteValue(table string, col *schema.Column, raw any) (any, error) {
	if raw == nil {
		return nil, nil
	}

	switch col.Type {
	case field.TypeBool:
		return convertBool(raw)
	case field.TypeInt, field.TypeInt64:
		return convertInt64(raw)
	case field.TypeTime:
		return convertTime(raw)
	case field.TypeBytes:
		return convertBytes(raw)
	case field.TypeJSON:
		return convertJSON(raw)
	case field.TypeUUID:
		return convertUUID(raw)
	case field.TypeString, field.TypeEnum:
		return convertString(raw, table, col.Name)
	default:
		return nil, fmt.Errorf("unsupported column type %s for %s.%s", col.Type, table, col.Name)
	}
}

func convertBool(raw any) (bool, error) {
	switch v := raw.(type) {
	case bool:
		return v, nil
	case int64:
		switch v {
		case 0:
			return false, nil
		case 1:
			return true, nil
		default:
			return false, fmt.Errorf("invalid integer boolean value %d", v)
		}
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "t":
			return true, nil
		case "0", "false", "f":
			return false, nil
		default:
			return false, fmt.Errorf("invalid string boolean value %q", v)
		}
	case []byte:
		return convertBool(string(v))
	default:
		return false, fmt.Errorf("unexpected boolean source type %T", raw)
	}
}

func convertInt64(raw any) (int64, error) {
	switch v := raw.(type) {
	case int64:
		return v, nil
	case int:
		return int64(v), nil
	case float64:
		if math.Trunc(v) != v || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, fmt.Errorf("non-integral float value %v", v)
		}
		return int64(v), nil
	case string:
		return strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	case []byte:
		return strconv.ParseInt(strings.TrimSpace(string(v)), 10, 64)
	default:
		return 0, fmt.Errorf("unexpected integer source type %T", raw)
	}
}

func convertTime(raw any) (time.Time, error) {
	switch v := raw.(type) {
	case time.Time:
		// Round to PostgreSQL timestamptz microsecond precision BEFORE load so
		// source and target receive the exact same timestamp (avoiding glibc
		// rint half-to-even vs Go Round half-away-from-zero discrepancies).
		return v.UTC().Round(time.Microsecond), nil
	case string:
		t, err := parseSQLiteTime(v)
		if err != nil {
			return time.Time{}, err
		}
		return t.Round(time.Microsecond), nil
	case []byte:
		t, err := parseSQLiteTime(string(v))
		if err != nil {
			return time.Time{}, err
		}
		return t.Round(time.Microsecond), nil
	default:
		return time.Time{}, fmt.Errorf("unexpected time source type %T", raw)
	}
}

func parseSQLiteTime(s string) (time.Time, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return time.Time{}, fmt.Errorf("empty timestamp string")
	}
	for _, layout := range sqliteTimeLayouts {
		if t, err := time.Parse(layout, trimmed); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized timestamp format %q", s)
}

func convertBytes(raw any) ([]byte, error) {
	switch v := raw.(type) {
	case []byte:
		cp := make([]byte, len(v))
		copy(cp, v)
		return cp, nil
	case string:
		return []byte(v), nil
	default:
		return nil, fmt.Errorf("unexpected bytes source type %T", raw)
	}
}

func convertJSON(raw any) (string, error) {
	var b []byte
	switch v := raw.(type) {
	case []byte:
		b = v
	case string:
		b = []byte(v)
	default:
		return "", fmt.Errorf("unexpected JSON source type %T", raw)
	}
	if !utf8.Valid(b) {
		return "", fmt.Errorf("invalid UTF-8 in JSON value")
	}
	for _, c := range b {
		if c == 0 {
			return "", fmt.Errorf("JSON value contains NUL byte unsupported by PostgreSQL")
		}
	}
	if !json.Valid(b) {
		return "", fmt.Errorf("invalid JSON syntax")
	}
	return string(b), nil
}

func convertUUID(raw any) (string, error) {
	switch v := raw.(type) {
	case []byte:
		if len(v) == 16 {
			u, err := uuid.FromBytes(v)
			if err != nil {
				return "", err
			}
			return u.String(), nil
		}
		u, err := uuid.FromString(strings.TrimSpace(string(v)))
		if err != nil {
			return "", fmt.Errorf("invalid UUID bytes/string: %w", err)
		}
		return u.String(), nil
	case string:
		u, err := uuid.FromString(strings.TrimSpace(v))
		if err != nil {
			return "", fmt.Errorf("invalid UUID string %q: %w", v, err)
		}
		return u.String(), nil
	default:
		return "", fmt.Errorf("unexpected UUID source type %T", raw)
	}
}

// repairableMediaMetadataKeys restricts --repair-media-metadata strictly to
// recognized free-text music metadata keys extracted by pkg/mediameta/music.go
// (via dhowden/tag). Filenames, paths, credentials, settings, permissions, and
// all other metadata keys remain under strict UTF-8 / NUL validation.
var repairableMediaMetadataKeys = map[string]bool{
	"music:title":         true,
	"music:album":         true,
	"music:artist":        true,
	"music:album_artists": true,
	"music:composer":      true,
	"music:genre":         true,
}

func isRepairableMediaMetadataKey(key string) bool {
	return repairableMediaMetadataKeys[key]
}

// sanitizeMediaMetaText mirrors mediameta.SanitizeText without pulling
// pkg/filemanager or dhowden/tag into pkg/dbmigrate. Valid UTF-8 strings
// without embedded NUL bytes are returned unchanged.
func sanitizeMediaMetaText(s string) string {
	if utf8.ValidString(s) && !strings.ContainsRune(s, 0) {
		return s
	}
	cleaned := strings.ReplaceAll(s, "\x00", "")
	if utf8.ValidString(cleaned) {
		return cleaned
	}
	return strings.ToValidUTF8(cleaned, "\uFFFD")
}

// convertMetadataValueStrictOrRepair validates metadata.value strictly by
// default, and only when repair is explicitly enabled and metaKey is in
// repairableMediaMetadataKeys replaces invalid UTF-8 with U+FFFD and strips
// embedded NUL bytes. It returns (sanitized, wasRepaired, err).
func convertMetadataValueStrictOrRepair(raw any, metaKey string, repair bool) (string, bool, error) {
	if raw == nil {
		return "", false, nil
	}
	var s string
	switch v := raw.(type) {
	case string:
		s = v
	case []byte:
		s = string(v)
	case int64:
		s = strconv.FormatInt(v, 10)
	case float64:
		s = strconv.FormatFloat(v, 'g', -1, 64)
	default:
		return "", false, fmt.Errorf("unexpected string source type %T", raw)
	}
	if utf8.ValidString(s) && !strings.ContainsRune(s, 0) {
		return s, false, nil
	}
	if !repair || !isRepairableMediaMetadataKey(metaKey) {
		if !utf8.ValidString(s) {
			return "", false, fmt.Errorf("invalid UTF-8 in metadata.value")
		}
		return "", false, fmt.Errorf("NUL byte found in metadata.value (unsupported by PostgreSQL text)")
	}
	return sanitizeMediaMetaText(s), true, nil
}

func convertString(raw any, table, col string) (string, error) {
	var s string
	switch v := raw.(type) {
	case string:
		s = v
	case []byte:
		s = string(v)
	case int64:
		s = strconv.FormatInt(v, 10)
	case float64:
		s = strconv.FormatFloat(v, 'g', -1, 64)
	default:
		return "", fmt.Errorf("unexpected string source type %T", raw)
	}
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("invalid UTF-8 in %s.%s", table, col)
	}
	if strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("NUL byte found in %s.%s (unsupported by PostgreSQL text)", table, col)
	}
	return s, nil
}
