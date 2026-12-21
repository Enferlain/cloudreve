package inventory

import (
	"strconv"
	"time"

	"github.com/cloudreve/Cloudreve/v4/inventory/types"
)

// UpgradeTimestampOptions carries optional source timestamp provenance for
// UpgradePlaceholder without altering legacy callers.
type UpgradeTimestampOptions struct {
	SourceCreatedAt      *time.Time
	LastModifiedIsSource bool
}

func cloneFileProps(src *types.FileProps) *types.FileProps {
	if src == nil {
		return &types.FileProps{}
	}
	dst := &types.FileProps{
		View:                 src.View,
		LastModifiedIsSource: src.LastModifiedIsSource,
	}
	if src.SourceCreatedAt != nil {
		t := src.SourceCreatedAt.UTC()
		dst.SourceCreatedAt = &t
	}
	if len(src.VersionModifiedAt) > 0 {
		dst.VersionModifiedAt = make(map[string]time.Time, len(src.VersionModifiedAt))
		for k, v := range src.VersionModifiedAt {
			dst.VersionModifiedAt[k] = v.UTC()
		}
	}
	if len(src.VersionModifiedIsSource) > 0 {
		dst.VersionModifiedIsSource = make(map[string]bool, len(src.VersionModifiedIsSource))
		for k, v := range src.VersionModifiedIsSource {
			dst.VersionModifiedIsSource[k] = v
		}
	}
	return dst
}

func copyFilePropsForOwner(src *types.FileProps, sameOwner bool) *types.FileProps {
	if src == nil {
		return nil
	}
	dst := cloneFileProps(src)
	if !sameOwner {
		dst.View = nil
	}
	if dst.View == nil && dst.SourceCreatedAt == nil && !dst.LastModifiedIsSource &&
		len(dst.VersionModifiedAt) == 0 && len(dst.VersionModifiedIsSource) == 0 {
		return nil
	}
	return dst
}

func recordFileVersionTimestamp(existing *types.FileProps, entityID int, modifiedAt time.Time, isSource bool, sourceCreatedAt *time.Time) *types.FileProps {
	props := cloneFileProps(existing)
	props.LastModifiedIsSource = isSource
	if sourceCreatedAt != nil {
		t := sourceCreatedAt.UTC()
		props.SourceCreatedAt = &t
	}
	key := strconv.Itoa(entityID)
	if props.VersionModifiedAt == nil {
		props.VersionModifiedAt = make(map[string]time.Time, 1)
	}
	props.VersionModifiedAt[key] = modifiedAt.UTC()
	if isSource {
		if props.VersionModifiedIsSource == nil {
			props.VersionModifiedIsSource = make(map[string]bool, 1)
		}
		props.VersionModifiedIsSource[key] = true
	} else if props.VersionModifiedIsSource != nil {
		delete(props.VersionModifiedIsSource, key)
	}
	return props
}
