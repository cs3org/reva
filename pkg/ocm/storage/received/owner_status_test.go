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

package ocm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/ReneKroon/ttlcache/v2"
	ocmpb "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/studio-b12/gowebdav"
)

// The owner's 403 reaches the caller as permission denied, any other failure stays as it was.
func TestReceivedOwnerStatus(t *testing.T) {
	ctx := context.Background()
	ref := func(name string) *provider.Reference { return &provider.Reference{Path: "/received/" + name} }
	upload := func(d *driver, name string) error {
		return d.Upload(ctx, ref(name), io.NopCloser(strings.NewReader("data")), nil)
	}
	remove := func(d *driver) error { return d.Delete(ctx, ref("a.txt")) }

	for _, tc := range []struct {
		name, method string
		status       int
		op           func(*driver) error
	}{
		{"upload", "PUT", http.StatusForbidden, func(d *driver) error { return upload(d, "a.txt") }},
		{"upload into a new folder", "MKCOL", http.StatusForbidden, func(d *driver) error { return upload(d, "dir/a.txt") }},
		{"delete", "DELETE", http.StatusForbidden, remove},
		{"touch", "PUT", http.StatusForbidden, func(d *driver) error { return d.TouchFile(ctx, ref("a.txt")) }},
		{"mkdir", "MKCOL", http.StatusForbidden, func(d *driver) error { return d.CreateDir(ctx, ref("dir")) }},
		{"move", "MOVE", http.StatusForbidden, func(d *driver) error { return d.Move(ctx, ref("a.txt"), ref("b.txt")) }},
		{"stat", "PROPFIND", http.StatusForbidden, func(d *driver) error { _, err := d.GetMD(ctx, ref("a.txt"), nil); return err }},
		{"list", "PROPFIND", http.StatusForbidden, func(d *driver) error { _, err := d.ListFolder(ctx, ref("dir"), nil); return err }},
		{"download", "GET", http.StatusForbidden, func(d *driver) error { _, err := d.Download(ctx, ref("a.txt"), nil); return err }},
		{"upload while the owner is down", "PUT", http.StatusServiceUnavailable, func(d *driver) error { return upload(d, "a.txt") }},
		{"delete while the owner is down", "DELETE", http.StatusServiceUnavailable, remove},
		{"redirected upload", "PUT", http.StatusFound, func(d *driver) error { return upload(d, "a.txt") }},
		{"redirected touch", "PUT", http.StatusFound, func(d *driver) error { return d.TouchFile(ctx, ref("a.txt")) }},
		{"redirected delete", "DELETE", http.StatusFound, remove},
		{"redirected delete with the same method", "DELETE", http.StatusTemporaryRedirect, remove},
		{"redirected mkdir", "MKCOL", http.StatusFound, func(d *driver) error { return d.CreateDir(ctx, ref("dir")) }},
		{"redirected move", "MOVE", http.StatusFound, func(d *driver) error { return d.Move(ctx, ref("a.txt"), ref("b.txt")) }},
		{"redirected stat", "PROPFIND", http.StatusFound, func(d *driver) error { _, err := d.GetMD(ctx, ref("a.txt"), nil); return err }},
		{"redirected list", "PROPFIND", http.StatusFound, func(d *driver) error { _, err := d.ListFolder(ctx, ref("dir"), nil); return err }},
		{"redirected download", "GET", http.StatusFound, func(d *driver) error { _, err := d.Download(ctx, ref("a.txt"), nil); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/elsewhere" {
					t.Errorf("redirect followed with %s", r.Method)
					return
				}
				if r.Method != tc.method {
					t.Errorf("owner got %s, want %s", r.Method, tc.method)
				}
				w.Header().Set("Location", "/elsewhere") // only a redirect status uses it
				w.WriteHeader(tc.status)
			}))
			defer owner.Close()
			stampGateway(&mockReceivedGateway{shares: []*ocmpb.ReceivedShare{
				testReceivedShare(strings.TrimPrefix(owner.URL, "http://"), "received", false),
			}})
			d := &driver{ccache: ttlcache.NewCache()}
			defer d.ccache.Close()
			client := &cachedClient{client: d.newWebDAVClient(owner.URL, nil), mode: modeLegacy}
			if err := d.ccache.Set("received", client); err != nil {
				t.Fatal(err)
			}

			err := tc.op(d)
			_, denied := err.(errtypes.PermissionDenied)
			if tc.status == http.StatusForbidden && !denied {
				t.Fatalf("got %T (%v), want permission denied", err, err)
			}
			if tc.status != http.StatusForbidden && !gowebdav.IsErrCode(err, tc.status) {
				t.Fatalf("got %T (%v), want the owner's %d", err, err, tc.status)
			}
		})
	}
}

// The first request on a share tries the shared secret as Bearer, then as Basic.
func TestReceivedOwnerStatusOnFirstRequest(t *testing.T) {
	for _, tc := range []struct {
		name          string
		bearer, basic int
		want          error
	}{
		{"refused", http.StatusForbidden, http.StatusForbidden, errtypes.PermissionDenied("")},
		{"refused after the login", http.StatusUnauthorized, http.StatusForbidden, errtypes.PermissionDenied("")},
		{"wrong secret", http.StatusUnauthorized, http.StatusUnauthorized, errtypes.InvalidCredentials("")},
		{"owner takes only Basic", http.StatusForbidden, http.StatusOK, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				status := tc.basic
				if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
					status = tc.bearer
				}
				if status == http.StatusOK {
					writeReceivedWebDAVPropfind(w, true)
					return
				}
				w.WriteHeader(status)
			}))
			defer owner.Close()
			stampGateway(&mockReceivedGateway{shares: []*ocmpb.ReceivedShare{
				testReceivedShare(strings.TrimPrefix(owner.URL, "http://"), "received", false),
			}})
			_, err := newTestReceivedDriver(t).ListFolder(context.Background(), &provider.Reference{Path: "/received"}, nil)
			if reflect.TypeOf(err) != reflect.TypeOf(tc.want) {
				t.Fatalf("got %T (%v), want %T", err, err, tc.want)
			}
		})
	}
}
