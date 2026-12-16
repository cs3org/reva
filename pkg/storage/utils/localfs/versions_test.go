// Copyright 2018-2024 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// In applying this license, CERN does not waive the privileges and immunities
// granted to it by virtue of its status as an Intergovernmental Organization
// or submit itself to any jurisdiction.

package localfs

import (
	"context"
	"io"
	"os"
	"path"
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"

	"github.com/cs3org/reva/v3/pkg/appctx"
)

func newVersionsFS(t *testing.T, layout string) *localfs {
	t.Helper()
	return newTestFSOn(t, layout, "sqlite")
}

// newTestFSOn builds a tree on the given store engine, so the versions flow can
// run against sqlite, postgres and mysql. The shared engines skip when their
// test server is not configured.
func newTestFSOn(t *testing.T, layout, engine string) *localfs {
	t.Helper()
	conf := &Config{
		Root:           t.TempDir(),
		DisableHome:    true,
		VersionsLayout: layout,
	}
	switch engine {
	case "postgres":
		conf = postgresConfig(t)
	case "mysql":
		conf = mysqlConfig(t)
	}
	conf.VersionsLayout = layout
	f, err := NewLocalFS(conf)
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	fs := f.(*localfs)
	t.Cleanup(func() { _ = fs.Shutdown(context.Background()) })
	return fs
}

func writeDataFile(t *testing.T, fs *localfs, p, content string) {
	t.Helper()
	full := path.Join(fs.conf.DataDirectory, p)
	if err := os.MkdirAll(path.Dir(full), 0755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", path.Dir(full), err)
	}
	if err := os.WriteFile(full, []byte(content), 0600); err != nil {
		t.Fatalf("WriteFile(%q): %v", full, err)
	}
}

func archiveRevision(t *testing.T, fs *localfs, p string) {
	t.Helper()
	if err := fs.archiveRevision(context.Background(), path.Join(fs.conf.DataDirectory, p), "upload", ""); err != nil {
		t.Fatalf("archiveRevision(%q): %v", p, err)
	}
	// Keep the next revision key different from this one.
	time.Sleep(2 * time.Millisecond)
}

func listRevisions(t *testing.T, fs *localfs, p string) []*provider.FileVersion {
	t.Helper()
	revisions, err := fs.ListRevisions(context.Background(), &provider.Reference{Path: p})
	if err != nil {
		t.Fatalf("ListRevisions(%q): %v", p, err)
	}
	return revisions
}

func TestVersionsSurviveOverwrites(t *testing.T) {
	fs := newVersionsFS(t, "id")

	// Each write recreates the file, so every revision has a different inode.
	for i, content := range []string{"one", "two", "three"} {
		writeDataFile(t, fs, "note.txt", content)
		if i < 2 {
			archiveRevision(t, fs, "note.txt")
		}
	}

	if got := len(listRevisions(t, fs, "/note.txt")); got != 2 {
		t.Fatalf("want 2 revisions after two overwrites, got %d", got)
	}
}

func TestVersionsFollowTheFile(t *testing.T) {
	fs := newVersionsFS(t, "id")

	writeDataFile(t, fs, "note.txt", "one")
	archiveRevision(t, fs, "note.txt")
	writeDataFile(t, fs, "note.txt", "two")
	archiveRevision(t, fs, "note.txt")
	writeDataFile(t, fs, "note.txt", "three")

	before := listRevisions(t, fs, "/note.txt")
	if len(before) != 2 {
		t.Fatalf("want 2 revisions before the move, got %d", len(before))
	}

	if err := os.MkdirAll(path.Join(fs.conf.DataDirectory, "dir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := fs.Move(context.Background(),
		&provider.Reference{Path: "/note.txt"},
		&provider.Reference{Path: "/dir/note.txt"}); err != nil {
		t.Fatalf("Move: %v", err)
	}

	after := listRevisions(t, fs, "/dir/note.txt")
	if len(after) != len(before) {
		t.Fatalf("want %d revisions after the move, got %d", len(before), len(after))
	}
	for i := range before {
		if before[i].Key != after[i].Key {
			t.Fatalf("revision %d: want key %q, got %q", i, before[i].Key, after[i].Key)
		}
	}
}

func TestPurgeRemovesVersions(t *testing.T) {
	fs := newVersionsFS(t, "id")

	writeDataFile(t, fs, "note.txt", "one")
	archiveRevision(t, fs, "note.txt")
	writeDataFile(t, fs, "note.txt", "two")

	id, ok, err := fs.getVersionID(context.Background(), path.Join(fs.conf.DataDirectory, "note.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("no version id for note.txt")
	}
	versionsDir := fs.versionsDirForID(context.Background(), id)

	if err := fs.Delete(context.Background(), &provider.Reference{Path: "/note.txt"}); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	items, err := fs.ListRecycle(context.Background(), "", "", "", nil, nil)
	if err != nil {
		t.Fatalf("ListRecycle: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("want 1 recycle item, got %d", len(items))
	}

	if err := fs.PurgeRecycleItem(context.Background(), "", items[0].Key, ""); err != nil {
		t.Fatalf("PurgeRecycleItem: %v", err)
	}
	if _, err := os.Stat(versionsDir); !os.IsNotExist(err) {
		t.Fatalf("versions dir %q still exists: %v", versionsDir, err)
	}
}

func TestLegacyPathVersionsAreStillListed(t *testing.T) {
	fs := newVersionsFS(t, "id")

	writeDataFile(t, fs, "note.txt", "two")

	legacyDir := fs.wrapVersions(context.Background(), "/note.txt")
	if err := os.MkdirAll(legacyDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path.Join(legacyDir, "v1000"), []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}

	revisions := listRevisions(t, fs, "/note.txt")
	if len(revisions) != 1 || revisions[0].Key != "1000" {
		t.Fatalf("want the legacy revision 1000, got %+v", revisions)
	}

	rc, err := fs.DownloadRevision(context.Background(), &provider.Reference{Path: "/note.txt"}, "1000")
	if err != nil {
		t.Fatalf("DownloadRevision: %v", err)
	}
	defer rc.Close()
	buf, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf) != "one" {
		t.Fatalf("want the legacy content, got %q", string(buf))
	}
}

func TestRestoreRevisionFromLegacyPath(t *testing.T) {
	fs := newVersionsFS(t, "id")

	writeDataFile(t, fs, "note.txt", "two")

	legacyDir := fs.wrapVersions(context.Background(), "/note.txt")
	if err := os.MkdirAll(legacyDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path.Join(legacyDir, "v1000"), []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := fs.RestoreRevision(context.Background(), &provider.Reference{Path: "/note.txt"}, "1000"); err != nil {
		t.Fatalf("RestoreRevision: %v", err)
	}

	restored, err := os.ReadFile(path.Join(fs.conf.DataDirectory, "note.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(restored) != "one" {
		t.Fatalf("want the restored content, got %q", string(restored))
	}

	// The content that was current before the restore is now a revision.
	revisions := listRevisions(t, fs, "/note.txt")
	if len(revisions) != 1 {
		t.Fatalf("want 1 revision after the restore, got %d", len(revisions))
	}
}

func TestVersionsLayoutIsValidated(t *testing.T) {
	if _, err := NewLocalFS(&Config{Root: t.TempDir(), VersionsLayout: "bogus"}); err == nil {
		t.Fatal("want an error for an unknown versions_layout")
	}
}

// TestVersionsByIDOnSharedStore runs the versions-by-id flow on the shared
// stores, which the sqlite tests cannot cover: overwrite, move, purge.
func TestVersionsByIDOnSharedStore(t *testing.T) {
	for _, engine := range []string{"postgres", "mysql"} {
		t.Run(engine, func(t *testing.T) {
			fs := newTestFSOn(t, "id", engine)

			writeDataFile(t, fs, "note.txt", "one")
			archiveRevision(t, fs, "note.txt")
			writeDataFile(t, fs, "note.txt", "two")
			archiveRevision(t, fs, "note.txt")
			writeDataFile(t, fs, "note.txt", "three")

			before := listRevisions(t, fs, "/note.txt")
			if len(before) != 2 {
				t.Fatalf("want 2 revisions before the move, got %d", len(before))
			}

			if err := os.MkdirAll(path.Join(fs.conf.DataDirectory, "dir"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := fs.Move(context.Background(),
				&provider.Reference{Path: "/note.txt"},
				&provider.Reference{Path: "/dir/note.txt"}); err != nil {
				t.Fatalf("Move: %v", err)
			}

			after := listRevisions(t, fs, "/dir/note.txt")
			if len(after) != len(before) {
				t.Fatalf("want %d revisions after the move, got %d", len(before), len(after))
			}
			for i := range before {
				if before[i].Key != after[i].Key {
					t.Fatalf("revision %d: want key %q, got %q", i, before[i].Key, after[i].Key)
				}
			}

			id, ok, err := fs.getVersionID(context.Background(), path.Join(fs.conf.DataDirectory, "dir/note.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				t.Fatal("no version id after the move")
			}

			if err := fs.Delete(context.Background(), &provider.Reference{Path: "/dir/note.txt"}); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			items, err := fs.ListRecycle(context.Background(), "", "", "", nil, nil)
			if err != nil {
				t.Fatalf("ListRecycle: %v", err)
			}
			if len(items) != 1 {
				t.Fatalf("want 1 recycle item, got %d", len(items))
			}
			if err := fs.PurgeRecycleItem(context.Background(), "", items[0].Key, ""); err != nil {
				t.Fatalf("PurgeRecycleItem: %v", err)
			}
			if _, err := os.Stat(fs.versionsDirForID(context.Background(), id)); !os.IsNotExist(err) {
				t.Fatalf("versions dir for id %q still exists: %v", id, err)
			}
		})
	}
}

func TestListRevisionsReportsLastEditor(t *testing.T) {
	fs := newVersionsFS(t, "id")
	writeDataFile(t, fs, "note.txt", "one")

	einstein := &userpb.User{
		Id:          &userpb.UserId{OpaqueId: "einstein", Idp: "localhost", Type: userpb.UserType_USER_TYPE_PRIMARY},
		Username:    "einstein",
		DisplayName: "Albert Einstein",
	}
	marie := &userpb.User{
		Id:          &userpb.UserId{OpaqueId: "marie", Idp: "localhost", Type: userpb.UserType_USER_TYPE_PRIMARY},
		Username:    "marie",
		DisplayName: "Marie Curie",
	}
	// einstein wrote the content that is about to become a revision.
	fs.recordLastModifiedBy(appctx.ContextSetUser(context.Background(), einstein), path.Join(fs.conf.DataDirectory, "note.txt"))

	// marie overwrites it, archiving einstein's content.
	marieCtx := appctx.ContextSetUser(context.Background(), marie)
	if err := fs.archiveRevision(marieCtx, path.Join(fs.conf.DataDirectory, "note.txt"), "upload", ""); err != nil {
		t.Fatalf("archiveRevision: %v", err)
	}
	writeDataFile(t, fs, "note.txt", "two")

	revisions := listRevisions(t, fs, "note.txt")
	if len(revisions) != 1 {
		t.Fatalf("len(revisions) = %d, want 1", len(revisions))
	}
	md := revisions[0].GetOpaque().GetMap()
	if got := string(md["last-modified-by"].GetValue()); got != "einstein" {
		t.Fatalf("last-modified-by = %q, want einstein (the writer of the archived content)", got)
	}
	if got := string(md["last-modified-by-display-name"].GetValue()); got != "Albert Einstein" {
		t.Fatalf("last-modified-by-display-name = %q, want Albert Einstein", got)
	}
	if got := string(md["via"].GetValue()); got != "upload" {
		t.Fatalf("via = %q, want upload", got)
	}
}
