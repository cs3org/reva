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
	"os"
	"path"
	"testing"
)

func assertRevisionCount(t *testing.T, versionsDir string, want int) {
	t.Helper()

	entries, err := os.ReadDir(versionsDir)
	if err != nil {
		t.Fatalf("reading versions dir %s: %v", versionsDir, err)
	}
	if len(entries) != want {
		t.Fatalf("got %d revisions in %s, want %d", len(entries), versionsDir, want)
	}
}

func TestArchiveRevision(t *testing.T) {
	conf := &Config{Root: t.TempDir(), DisableHome: true}
	conf.ApplyDefaults()
	fs := &localfs{conf: conf}
	ctx := context.Background()

	if err := os.MkdirAll(conf.DataDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	np := path.Join(conf.DataDirectory, "note.txt")
	if err := os.WriteFile(np, []byte("v1"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := fs.archiveRevision(ctx, np); err != nil {
		t.Fatalf("archiving an existing file failed: %v", err)
	}
	if _, err := os.Stat(np); !os.IsNotExist(err) {
		t.Fatal("the archived file is still in place")
	}
	versionsDir := path.Join(conf.Versions, "note.txt")
	assertRevisionCount(t, versionsDir, 1)

	// The file vanished before it could be archived: another upload replaced it, on
	// this instance or on another one sharing the tree. There is nothing to archive.
	if err := fs.archiveRevision(ctx, np); err != nil {
		t.Fatalf("archiving a file that vanished must not fail: %v", err)
	}
	assertRevisionCount(t, versionsDir, 1)

	// The versions directory can be gone, for example when the tree was cleaned up.
	// The file is still there, so it has to be archived into a recreated directory.
	if err := os.RemoveAll(versionsDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(np, []byte("v2"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fs.archiveRevision(ctx, np); err != nil {
		t.Fatalf("archiving into a recreated versions directory failed: %v", err)
	}
	assertRevisionCount(t, versionsDir, 1)

	// Same again with the file gone as well: nothing to archive, no error.
	if err := os.RemoveAll(versionsDir); err != nil {
		t.Fatal(err)
	}
	if err := fs.archiveRevision(ctx, np); err != nil {
		t.Fatalf("archiving a file that vanished must not fail: %v", err)
	}
}

func TestArchiveRevisionRecreatesAVersionsDirRemovedDuringTheMove(t *testing.T) {
	conf := &Config{Root: t.TempDir(), DisableHome: true}
	conf.ApplyDefaults()
	fs := &localfs{conf: conf}
	ctx := context.Background()

	if err := os.MkdirAll(conf.DataDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	np := path.Join(conf.DataDirectory, "note.txt")
	if err := os.WriteFile(np, []byte("v1"), 0600); err != nil {
		t.Fatal(err)
	}

	versionsDir := path.Join(conf.Versions, "note.txt")
	calls := 0
	original := renameRevision
	defer func() { renameRevision = original }()
	renameRevision = func(oldpath, newpath string) error {
		calls++
		if calls == 1 {
			if err := os.RemoveAll(versionsDir); err != nil {
				return err
			}
		}
		return os.Rename(oldpath, newpath)
	}

	if err := fs.archiveRevision(ctx, np); err != nil {
		t.Fatalf("archiving into a versions directory removed during the move failed: %v", err)
	}
	if calls != 2 {
		t.Fatalf("rename called %d times, want 2", calls)
	}
	assertRevisionCount(t, versionsDir, 1)
}
