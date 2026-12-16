// Copyright 2018-2025 CERN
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

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	tusd "github.com/tus/tusd/pkg/handler"

	"github.com/cs3org/reva/v3/pkg/appctx"
)

func newTestFS(t *testing.T) (*localfs, context.Context) {
	t.Helper()
	fs, err := NewLocalFS(&Config{Root: t.TempDir(), UserLayout: "{{.Username}}"})
	if err != nil {
		t.Fatal(err)
	}
	lfs := fs.(*localfs)
	ctx := appctx.ContextSetUser(context.Background(), &userpb.User{
		Id:          &userpb.UserId{OpaqueId: "user-123", Idp: "https://idp.example.test", Type: userpb.UserType_USER_TYPE_PRIMARY},
		Username:    "einstein",
		DisplayName: "Albert Einstein",
	})

	home, err := lfs.GetHome(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(path.Join(lfs.conf.DataDirectory, home), 0700); err != nil {
		t.Fatal(err)
	}
	return lfs, ctx
}

func readMetadataCtx(t *testing.T, fs *localfs, ctx context.Context, resource string) map[string]string {
	t.Helper()
	rows, err := fs.getMetadata(ctx, resource)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	md := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		md[k] = v
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return md
}

// A write records the acting user so DAV can answer who last edited a resource.
func TestCreateDirRecordsLastModifiedBy(t *testing.T) {
	fs, ctx := newTestFS(t)

	if err := fs.CreateDir(ctx, &provider.Reference{Path: "/folder"}); err != nil {
		t.Fatalf("CreateDir: %v", err)
	}

	md := readMetadataCtx(t, fs, ctx, fs.wrap(ctx, "/folder"))
	if got := md[mdKeyLastModifiedBy]; got != "einstein" {
		t.Errorf("%s = %q, want %q", mdKeyLastModifiedBy, got, "einstein")
	}
	if got := md[mdKeyLastModifiedBy+"-display-name"]; got != "Albert Einstein" {
		t.Errorf("%s-display-name = %q, want %q", mdKeyLastModifiedBy, got, "Albert Einstein")
	}

	// the storage root is stamped as well: it is never written to directly, yet
	// the Graph drive root reports its last editor
	root := readMetadataCtx(t, fs, ctx, fs.wrap(ctx, "/"))
	if got := root[mdKeyLastModifiedBy]; got != "einstein" {
		t.Errorf("root %s = %q, want %q", mdKeyLastModifiedBy, got, "einstein")
	}
}

// A write without a user in the context (an internal job, say) must succeed and
// record no author.
func TestCreateDirWithoutUserRecordsNoAuthor(t *testing.T) {
	fs, err := NewLocalFS(&Config{Root: t.TempDir(), DisableHome: true})
	if err != nil {
		t.Fatal(err)
	}
	lfs := fs.(*localfs)
	ctx := context.Background()

	if err := fs.CreateDir(ctx, &provider.Reference{Path: "/anon"}); err != nil {
		t.Fatalf("CreateDir without user: %v", err)
	}

	if md := readMetadataCtx(t, lfs, ctx, lfs.wrap(ctx, "/anon")); len(md) != 0 {
		t.Errorf("metadata recorded for an anonymous write: %v", md)
	}
}

// A writer without a display name must not inherit the previous writer's, or
// Graph would pair the new user with the old name.
func TestWriteClearsPreviousDisplayName(t *testing.T) {
	fs, ctx := newTestFS(t)

	if err := fs.TouchFile(ctx, &provider.Reference{Path: "/note.txt"}); err != nil {
		t.Fatalf("TouchFile: %v", err)
	}

	nameless := &userpb.User{
		Id:       &userpb.UserId{OpaqueId: "user-123", Idp: "https://idp.example.test", Type: userpb.UserType_USER_TYPE_PRIMARY},
		Username: "einstein",
	}
	ctx = appctx.ContextSetUser(ctx, nameless)
	if err := fs.Move(ctx, &provider.Reference{Path: "/note.txt"}, &provider.Reference{Path: "/moved.txt"}); err != nil {
		t.Fatalf("Move: %v", err)
	}

	md := readMetadataCtx(t, fs, ctx, fs.wrap(ctx, "/moved.txt"))
	if got := md[mdKeyLastModifiedBy]; got != "einstein" {
		t.Errorf("%s = %q, want %q", mdKeyLastModifiedBy, got, "einstein")
	}
	if got := md[mdKeyLastModifiedBy+"-id"]; got != "user-123" {
		t.Errorf("%s-id = %q, want %q", mdKeyLastModifiedBy, got, "user-123")
	}
	if dn, ok := md[mdKeyLastModifiedBy+"-display-name"]; ok {
		t.Errorf("stale display name kept after a write without one: %q", dn)
	}
}

// An upload resumed by GetUpload must still know the display name of the user
// who started it, so the editor recorded when it finishes is complete.
func TestUploadRestoresDisplayName(t *testing.T) {
	fs, err := NewLocalFS(&Config{Root: t.TempDir(), Uploads: t.TempDir(), UserLayout: "{{.Username}}"})
	if err != nil {
		t.Fatal(err)
	}
	lfs := fs.(*localfs)
	ctx := appctx.ContextSetUser(context.Background(), &userpb.User{
		Id:          &userpb.UserId{OpaqueId: "user-123", Idp: "https://idp.example.test", Type: userpb.UserType_USER_TYPE_PRIMARY},
		Username:    "einstein",
		DisplayName: "Albert Einstein",
	})
	home, err := lfs.GetHome(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(path.Join(lfs.conf.DataDirectory, home), 0700); err != nil {
		t.Fatal(err)
	}

	up, err := lfs.NewUpload(ctx, tusd.FileInfo{MetaData: map[string]string{"filename": "note.txt", "dir": "/"}})
	if err != nil {
		t.Fatalf("NewUpload: %v", err)
	}
	info, err := up.GetInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}

	resumed, err := lfs.GetUpload(ctx, info.ID)
	if err != nil {
		t.Fatalf("GetUpload: %v", err)
	}
	usr, ok := appctx.ContextGetUser(resumed.(*fileUpload).ctx)
	if !ok || usr == nil {
		t.Fatal("resumed upload carries no user")
	}
	if usr.DisplayName != "Albert Einstein" {
		t.Errorf("resumed upload display name = %q, want %q", usr.DisplayName, "Albert Einstein")
	}
}
