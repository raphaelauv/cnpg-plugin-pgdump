package backup

import (
	"context"
	"testing"
	"time"
)

type fakeUploader struct {
	objects []Object
	deleted []string
}

func (u *fakeUploader) Upload(context.Context, string, string) (int64, error) { return 0, nil }
func (u *fakeUploader) Download(context.Context, string, string) (int64, error) {
	return 0, nil
}
func (u *fakeUploader) List(context.Context, string) ([]Object, error) { return u.objects, nil }
func (u *fakeUploader) Delete(_ context.Context, key string) error {
	u.deleted = append(u.deleted, key)
	return nil
}

func TestApplyRetentionDeletesBackupsOlderThanRetentionDays(t *testing.T) {
	uploader := &fakeUploader{objects: []Object{
		{Key: "logical/ns/cluster/app/backup-20260101T000000Z.dump"},
		{Key: "logical/ns/cluster/app/backup-20260620T000000Z.dump"},
		{Key: "logical/ns/cluster/app/not-a-backup.dump"},
	}}
	now := time.Date(2026, 6, 26, 0, 0, 0, 0, time.UTC)

	if err := ApplyRetention(context.Background(), uploader, "logical/ns/cluster/app", 30, now); err != nil {
		t.Fatal(err)
	}

	if len(uploader.deleted) != 2 {
		t.Fatalf("deleted %d objects (%v), want 2 (dump + sidecar)", len(uploader.deleted), uploader.deleted)
	}
	want := map[string]bool{
		"logical/ns/cluster/app/backup-20260101T000000Z.dump":        true,
		"logical/ns/cluster/app/backup-20260101T000000Z.dump.sha256": true,
	}
	for _, key := range uploader.deleted {
		if !want[key] {
			t.Fatalf("unexpected deleted %q", key)
		}
	}
}

func TestApplyRetentionDeletesOrphanSidecars(t *testing.T) {
	uploader := &fakeUploader{objects: []Object{
		{Key: "logical/ns/cluster/app/backup-20260101T000000Z.dump.sha256"},
		{Key: "logical/ns/cluster/app/backup-20260620T000000Z.dump.sha256"},
	}}
	now := time.Date(2026, 6, 26, 0, 0, 0, 0, time.UTC)

	if err := ApplyRetention(context.Background(), uploader, "logical/ns/cluster/app", 30, now); err != nil {
		t.Fatal(err)
	}

	want := map[string]bool{
		"logical/ns/cluster/app/backup-20260101T000000Z.dump":        true,
		"logical/ns/cluster/app/backup-20260101T000000Z.dump.sha256": true,
	}
	if len(uploader.deleted) != len(want) {
		t.Fatalf("deleted %v, want %v", uploader.deleted, want)
	}
	for _, key := range uploader.deleted {
		if !want[key] {
			t.Fatalf("unexpected deleted %q", key)
		}
	}
}

func TestApplyRetentionDeletesTablesFiles(t *testing.T) {
	old := "logical/ns/cluster/app/backup-20200101T000000Z.dump"
	uploader := &fakeUploader{objects: []Object{
		{Key: old}, {Key: SidecarKey(old)}, {Key: TablesKey(old)}, {Key: SidecarKey(TablesKey(old))},
	}}
	if err := ApplyRetention(context.Background(), uploader, "logical/", 30, time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(uploader.deleted) != 4 {
		t.Fatalf("deleted %v", uploader.deleted)
	}
}
