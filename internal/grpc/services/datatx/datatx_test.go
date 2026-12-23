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

package datatx

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	datatxpb "github.com/cs3org/go-cs3apis/cs3/tx/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	_ "github.com/cs3org/reva/v3/pkg/datatx/manager/rclone"
	_ "github.com/cs3org/reva/v3/pkg/datatx/manager/rclone/repository/json"
	_ "github.com/cs3org/reva/v3/pkg/datatx/repository/json"
	"github.com/rs/zerolog"
)

// Covers the log lines of this service and of the rclone driver.
func TestCreateTransferDoesNotLogTheTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"refused","status":500}`, http.StatusInternalServerError)
	}))
	defer srv.Close()
	dir := t.TempDir()
	var logs bytes.Buffer
	logger := zerolog.New(&logs)
	ctx := appctx.ContextSetUser(appctx.WithLogger(t.Context(), &logger), &userpb.User{Id: &userpb.UserId{OpaqueId: "marie"}})
	svc, err := New(ctx, map[string]any{
		"txdriver": "rclone",
		"txdrivers": map[string]map[string]any{"rclone": {
			"endpoint":       srv.URL,
			"storagedriver":  "json",
			"storagedrivers": map[string]map[string]any{"json": {"file": filepath.Join(dir, "jobs.json")}},
		}},
		"storagedriver":  "json",
		"storagedrivers": map[string]map[string]any{"json": {"file": filepath.Join(dir, "transfers.json")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = svc.(*service).CreateTransfer(ctx, &datatxpb.CreateTransferRequest{
		SrcTargetUri:  "https://src-secret@src.example.org/dav?name=/a",
		DestTargetUri: "https://dst-secret@dst.example.org/dav?name=/b",
		ShareId:       &ocm.ShareId{OpaqueId: "share-1"},
	})
	for _, want := range []string{"https://src.example.org/dav", "https://dst.example.org/dav", "share-1"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("%s is missing in the logs", want)
		}
	}
	if strings.Contains(logs.String(), "-secret") {
		t.Errorf("logs %s", logs.String())
	}
}
