package localfs

import (
	"context"
	"testing"

	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
)

func TestPurgeRecycledDirectory(t *testing.T) {
	fs := newTestFSOn(t, "id", "sqlite")
	ctx := context.Background()

	writeDataFile(t, fs, "dir/note.txt", "one")
	archiveRevision(t, fs, "dir/note.txt")
	writeDataFile(t, fs, "dir/note.txt", "two")

	if err := fs.Delete(ctx, &provider.Reference{Path: "/dir"}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	items, err := fs.ListRecycle(ctx, "", "", "", nil, nil)
	if err != nil {
		t.Fatalf("ListRecycle: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("want 1 recycle item, got %d", len(items))
	}
	if err := fs.PurgeRecycleItem(ctx, "", items[0].Key, ""); err != nil {
		t.Fatalf("PurgeRecycleItem: %v", err)
	}
	items, err = fs.ListRecycle(ctx, "", "", "", nil, nil)
	if err != nil {
		t.Fatalf("ListRecycle after purge: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("want 0 recycle items, got %d", len(items))
	}
}

func TestPurgeKeepsLiveReplacementVersions(t *testing.T) {
	fs := newTestFSOn(t, "id", "sqlite")
	ctx := context.Background()

	writeDataFile(t, fs, "note.txt", "one")
	archiveRevision(t, fs, "note.txt")
	writeDataFile(t, fs, "note.txt", "two")

	if err := fs.Delete(ctx, &provider.Reference{Path: "/note.txt"}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	items, err := fs.ListRecycle(ctx, "", "", "", nil, nil)
	if err != nil || len(items) != 1 {
		t.Fatalf("ListRecycle: items=%d err=%v", len(items), err)
	}

	writeDataFile(t, fs, "note.txt", "new")
	archiveRevision(t, fs, "note.txt")
	writeDataFile(t, fs, "note.txt", "three")
	before := listRevisions(t, fs, "/note.txt")
	if len(before) == 0 {
		t.Fatal("want revisions on the replacement")
	}

	if err := fs.PurgeRecycleItem(ctx, "", items[0].Key, ""); err != nil {
		t.Fatalf("PurgeRecycleItem: %v", err)
	}
	after := listRevisions(t, fs, "/note.txt")
	if len(after) != len(before) {
		t.Fatalf("want %d revisions after the purge, got %d", len(before), len(after))
	}
}

func TestRestoreOccupiedPathKeepsVersionMapping(t *testing.T) {
	fs := newTestFSOn(t, "id", "sqlite")
	ctx := context.Background()

	writeDataFile(t, fs, "a.txt", "one")
	archiveRevision(t, fs, "a.txt")
	writeDataFile(t, fs, "a.txt", "two")
	internal := fs.wrap(ctx, "/a.txt")
	id, ok, err := fs.getVersionID(ctx, internal)
	if err != nil || !ok {
		t.Fatalf("getVersionID: id=%q ok=%v err=%v", id, ok, err)
	}

	if err := fs.Delete(ctx, &provider.Reference{Path: "/a.txt"}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	items, err := fs.ListRecycle(ctx, "", "", "", nil, nil)
	if err != nil || len(items) != 1 {
		t.Fatalf("ListRecycle: items=%d err=%v", len(items), err)
	}

	writeDataFile(t, fs, "b.txt", "occupied")
	if err := fs.RestoreRecycleItem(ctx, "", items[0].Key, "", &provider.Reference{Path: "/b.txt"}); err == nil {
		t.Fatal("want the restore to fail on an occupied destination")
	}

	got, ok, err := fs.getVersionID(ctx, internal)
	if err != nil || !ok || got != id {
		t.Fatalf("mapping moved on a failed restore: got=%q ok=%v err=%v, want %q", got, ok, err, id)
	}
}
