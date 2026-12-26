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
"io"
"os"
"path"
"testing"

userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
"github.com/cs3org/reva/v3/pkg/appctx"
"github.com/cs3org/reva/v3/pkg/storage"
)

func TestDownloadRanges(t *testing.T) {
config := &Config{Root: t.TempDir(), UserLayout: "{{.Username}}"}
fs, err := NewLocalFS(config)
if err != nil {
t.Fatal(err)
}

ctx := appctx.ContextSetUser(context.Background(), &userpb.User{
Id:       &userpb.UserId{OpaqueId: "einstein", Idp: "https://idp.example.test", Type: userpb.UserType_USER_TYPE_PRIMARY},
Username: "einstein",
})

const content = "0123456789abcdefghij" // 20 bytes, index == byte value
filePath := path.Join(config.DataDirectory, "einstein", "media.mp4")
if err := os.MkdirAll(path.Dir(filePath), 0700); err != nil {
t.Fatal(err)
}
if err := os.WriteFile(filePath, []byte(content), 0600); err != nil {
t.Fatal(err)
}

read := func(t *testing.T, ranges []storage.Range) string {
t.Helper()
rc, err := fs.Download(ctx, &provider.Reference{Path: "/media.mp4"}, ranges)
if err != nil {
t.Fatalf("Download(%v): %v", ranges, err)
}
defer rc.Close()
got, err := io.ReadAll(rc)
if err != nil {
t.Fatalf("ReadAll(%v): %v", ranges, err)
}
return string(got)
}

if got := read(t, nil); got != content {
t.Fatalf("no range: got %q, want %q", got, content)
}
if got := read(t, []storage.Range{{Start: 0, Length: 5}}); got != "01234" {
t.Fatalf("prefix range: got %q, want %q", got, "01234")
}
if got := read(t, []storage.Range{{Start: 15, Length: 5}}); got != "fghij" {
t.Fatalf("suffix range: got %q, want %q", got, "fghij")
}
if got := read(t, []storage.Range{{Start: 2, Length: 3}, {Start: 10, Length: 2}}); got != "234ab" {
t.Fatalf("multiple ranges: got %q, want %q", got, "234ab")
}
}
