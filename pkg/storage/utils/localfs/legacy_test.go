package localfs

import (
	"context"
	"testing"
)

func newLocalFS(t *testing.T, conf *Config) *localfs {
	t.Helper()
	f, err := NewLocalFS(conf)
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	fs := f.(*localfs)
	t.Cleanup(func() { _ = fs.Shutdown(context.Background()) })
	return fs
}

func TestAdoptsLegacyVersions(t *testing.T) {
	root := t.TempDir()
	pathFS := newLocalFS(t, &Config{Root: root, DisableHome: true, VersionsLayout: "path"})
	writeDataFile(t, pathFS, "a.txt", "one")
	archiveRevision(t, pathFS, "a.txt")
	writeDataFile(t, pathFS, "a.txt", "two")

	idFS := newLocalFS(t, &Config{Root: root, DisableHome: true, VersionsLayout: "id"})
	before := listRevisions(t, idFS, "/a.txt")
	if len(before) != 1 {
		t.Fatalf("want the legacy revision before adoption, got %d", len(before))
	}

	writeDataFile(t, idFS, "a.txt", "three")
	archiveRevision(t, idFS, "a.txt")
	writeDataFile(t, idFS, "a.txt", "four")
	after := listRevisions(t, idFS, "/a.txt")
	if len(after) != 2 {
		t.Fatalf("want the legacy and the new revision after adoption, got %d", len(after))
	}
}
