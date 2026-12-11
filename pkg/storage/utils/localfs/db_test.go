// Copyright 2018-2026 CERN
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
	"path"
	"testing"
)

func TestCopyMDReplacesTheMetadataOfTheTarget(t *testing.T) {
	conf := &Config{Root: t.TempDir(), UserLayout: "{{.Username}}"}
	conf.ApplyDefaults()

	db, err := initializeDB(conf.Root, "localfs.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	fs := &localfs{conf: conf, db: db}
	ctx := context.Background()
	src := path.Join(conf.DataDirectory, "einstein", "src.txt")
	dst := path.Join(conf.DataDirectory, "einstein", "dst.txt")

	if err := fs.addToMetadataDB(ctx, src, "key", "from-source"); err != nil {
		t.Fatal(err)
	}
	if err := fs.addToMetadataDB(ctx, dst, "key", "from-target"); err != nil {
		t.Fatal(err)
	}

	if err := fs.copyMD(src, dst); err != nil {
		t.Fatalf("copyMD: %v", err)
	}

	if got := metadataValue(t, fs, dst, "key"); got != "from-source" {
		t.Errorf("metadata of the target = %q, want %q", got, "from-source")
	}
	if got := metadataValue(t, fs, src, "key"); got != "" {
		t.Errorf("metadata of the source = %q, want it to be gone", got)
	}
}

func metadataValue(t *testing.T, fs *localfs, resource, key string) string {
	t.Helper()

	rows, err := fs.getMetadata(context.Background(), resource)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		if k == key {
			return v
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ""
}

func TestCopyMDKeepsTheRowsOfASamePathMove(t *testing.T) {
	conf := &Config{Root: t.TempDir(), UserLayout: "{{.Username}}"}
	conf.ApplyDefaults()

	db, err := initializeDB(conf.Root, "localfs.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	fs := &localfs{conf: conf, db: db}
	ctx := context.Background()
	resource := path.Join(conf.DataDirectory, "einstein", "same.txt")

	if err := fs.addToMetadataDB(ctx, resource, "key", "value"); err != nil {
		t.Fatal(err)
	}
	if err := fs.addToReferencesDB(ctx, resource, "target"); err != nil {
		t.Fatal(err)
	}

	if err := fs.copyMD(resource, resource); err != nil {
		t.Fatalf("copyMD: %v", err)
	}

	if got := metadataValue(t, fs, resource, "key"); got != "value" {
		t.Errorf("metadata after a same-path move = %q, want %q", got, "value")
	}
	target, err := fs.getReferenceEntry(ctx, resource)
	if err != nil {
		t.Fatalf("reference entry after a same-path move: %v", err)
	}
	if target != "target" {
		t.Errorf("reference after a same-path move = %q, want %q", target, "target")
	}
}
