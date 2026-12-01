package backup

import (
	"context"
	"path"
	"strings"
	"time"
)

func ApplyRetention(ctx context.Context, uploader Uploader, prefix string, retentionDays int, now time.Time) error {
	if retentionDays <= 0 {
		return nil
	}

	objects, err := uploader.List(ctx, prefix)
	if err != nil {
		return err
	}

	cutoff := now.AddDate(0, 0, -retentionDays)
	listed := map[string]bool{}
	for _, object := range objects {
		listed[object.Key] = true
	}
	toDelete := map[string]struct{}{}
	for _, object := range objects {
		dumpKey := object.Key
		if sidecar, ok := DumpKeyFromSidecar(object.Key); ok {
			dumpKey = sidecar
		} else if IsSidecarKey(object.Key) {
			continue
		}
		// Only retention-manage dump objects (and their sidecars). Other
		// objects under the prefix are left alone.
		if !isDumpKey(dumpKey) {
			continue
		}
		timestamp, ok := timestampFromKey(dumpKey)
		if !ok || !timestamp.Before(cutoff) {
			continue
		}
		toDelete[dumpKey] = struct{}{}
		toDelete[SidecarKey(dumpKey)] = struct{}{}
		for _, key := range []string{TablesKey(dumpKey), SidecarKey(TablesKey(dumpKey))} {
			if listed[key] {
				toDelete[key] = struct{}{}
			}
		}
	}

	for key := range toDelete {
		if err := uploader.Delete(ctx, key); err != nil {
			return err
		}
	}

	return nil
}

func isDumpKey(key string) bool {
	return strings.HasSuffix(key, ".dump")
}

func timestampFromKey(key string) (time.Time, bool) {
	base := strings.TrimSuffix(path.Base(key), ".dump")
	parts := strings.Split(base, "-")
	if len(parts) < 2 {
		return time.Time{}, false
	}

	stamp := parts[len(parts)-1]
	parsed, err := time.Parse("20060102T150405Z", stamp)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}
