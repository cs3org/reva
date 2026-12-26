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
	"encoding/json"
	"fmt"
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
		{"wrong secret", http.StatusUnauthorized, http.StatusUnauthorized, errtypes.PermissionDenied("")},
		{"owner takes only Basic", http.StatusForbidden, http.StatusOK, nil},
		{"refused by an owner without Basic", http.StatusForbidden, http.StatusUnauthorized, errtypes.PermissionDenied("")},
		{"missing", http.StatusNotFound, http.StatusNotFound, errtypes.NotFound("")},
		{"missing after the login", http.StatusUnauthorized, http.StatusNotFound, errtypes.NotFound("")},
		{"owner is down", http.StatusServiceUnavailable, http.StatusServiceUnavailable, gowebdav.NewPathError("", "", http.StatusServiceUnavailable)},
		{"owner is down after the login", http.StatusUnauthorized, http.StatusServiceUnavailable, gowebdav.NewPathError("", "", http.StatusServiceUnavailable)},
		{"owner without Basic is down", http.StatusServiceUnavailable, http.StatusUnauthorized, gowebdav.NewPathError("", "", http.StatusServiceUnavailable)},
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
			if gowebdav.IsErrCode(tc.want, http.StatusServiceUnavailable) && !gowebdav.IsErrCode(err, http.StatusServiceUnavailable) {
				t.Fatalf("got %v, want the owner's 503", err)
			}
		})
	}
}

// gowebdav wraps the 401 of a GET one level deeper than the 401 of a PROPFIND or a PUT.
func TestReceivedDownloadRefreshesRejectedClient(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fresh int
		want  error
	}{
		{"new credentials work", http.StatusOK, nil},
		{"new credentials are rejected", http.StatusUnauthorized, errtypes.PermissionDenied("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gets []string
			owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				switch {
				case r.Method == "PROPFIND":
					writeReceivedWebDAVPropfind(w, true)
				case auth == "Bearer stale":
					gets = append(gets, auth)
					w.WriteHeader(http.StatusUnauthorized)
				case auth == "Bearer secret":
					gets = append(gets, auth)
					w.WriteHeader(tc.fresh)
					_, _ = io.WriteString(w, "data")
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer owner.Close()
			stampGateway(&mockReceivedGateway{shares: []*ocmpb.ReceivedShare{
				testReceivedShare(strings.TrimPrefix(owner.URL, "http://"), "received", false),
			}})
			d := newTestReceivedDriver(t)
			stale := d.newWebDAVClient(owner.URL, map[string]string{"Authorization": "Bearer stale"})
			if err := d.ccache.Set("received", &cachedClient{client: stale, mode: modeBearer}); err != nil {
				t.Fatal(err)
			}
			rc, err := d.Download(context.Background(), &provider.Reference{Path: "/received/a.txt"}, nil)
			if reflect.TypeOf(err) != reflect.TypeOf(tc.want) {
				t.Fatalf("got %T (%v), want %T", err, err, tc.want)
			}
			if want := []string{"Bearer stale", "Bearer secret"}; !reflect.DeepEqual(gets, want) {
				t.Fatalf("GET credentials = %v, want %v", gets, want)
			}
			if tc.want != nil {
				return
			}
			defer rc.Close()
			body, err := io.ReadAll(rc)
			if err != nil || string(body) != "data" {
				t.Fatalf("body = %q, err = %v", body, err)
			}
		})
	}
}

func TestReceivedUploadFinal401IsPermissionDenied(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%v", strict), func(t *testing.T) {
			puts := 0
			var owner *httptest.Server
			owner = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/.well-known/ocm":
					w.Header().Set("Content-Type", "application/json")
					offer := map[string]any{"enabled": true, "apiVersion": "1.2.0", "endPoint": owner.URL + "/ocm"}
					if strict {
						offer["tokenEndPoint"] = owner.URL + "/ocm/token"
					}
					_ = json.NewEncoder(w).Encode(offer)
				case r.URL.Path == "/ocm/token":
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"access_token":"token","token_type":"Bearer","expires_in":3600}`)
				case r.Method == http.MethodPut:
					puts++
					w.WriteHeader(http.StatusUnauthorized)
				default:
					writeReceivedWebDAVPropfind(w, true)
				}
			}))
			defer owner.Close()
			stampGateway(&mockReceivedGateway{shares: []*ocmpb.ReceivedShare{scriptedShare(owner, strict)}})

			err := newTestReceivedDriver(t).Upload(context.Background(), &provider.Reference{Path: "/share-abc/a.txt"}, io.NopCloser(strings.NewReader("data")), nil)
			if _, ok := err.(errtypes.PermissionDenied); !ok {
				t.Fatalf("got %T (%v), want permission denied", err, err)
			}
			if puts != 2 {
				t.Fatalf("owner got %d uploads, want 2", puts)
			}
		})
	}
}

// A share that must exchange its token has no fallback, so the caller sees the answer of the token endpoint.
func TestReceivedStrictExchangeRefusal(t *testing.T) {
	ref := &provider.Reference{Path: "/share-abc/a.txt"}
	ops := map[string]func(*driver) error{
		"stat": func(d *driver) error { _, err := d.GetMD(context.Background(), ref, nil); return err },
		"download": func(d *driver) error {
			_, err := d.Download(context.Background(), ref, nil)
			return err
		},
		"upload": func(d *driver) error {
			return d.Upload(context.Background(), ref, io.NopCloser(strings.NewReader("data")), nil)
		},
	}
	for _, tc := range []struct {
		name, body string
		status     int
		denied     bool
		cause      string
	}{
		{"unauthorized", "", http.StatusUnauthorized, true, "rejected by the sender"},
		{"forbidden", "", http.StatusForbidden, true, "rejected by the sender"},
		{"invalid grant", `{"error":"invalid_grant"}`, http.StatusBadRequest, true, "invalid_grant"},
		{"bad request", `{"error":"invalid_request"}`, http.StatusBadRequest, false, "HTTP 400"},
		{"outage", "", http.StatusServiceUnavailable, false, "HTTP 503"},
	} {
		for op, run := range ops {
			t.Run(tc.name+"/"+op, func(t *testing.T) {
				var owner *httptest.Server
				owner = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/.well-known/ocm":
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{
							"enabled": true, "apiVersion": "1.2.0", "endPoint": owner.URL + "/ocm",
							"tokenEndPoint": owner.URL + "/ocm/token",
						})
					case "/ocm/token":
						w.WriteHeader(tc.status)
						_, _ = io.WriteString(w, tc.body)
					default:
						t.Errorf("owner got %s %s without an access token", r.Method, r.URL.Path)
					}
				}))
				defer owner.Close()
				stampGateway(&mockReceivedGateway{shares: []*ocmpb.ReceivedShare{scriptedShare(owner, true)}})

				err := run(newTestReceivedDriver(t))
				if err == nil {
					t.Fatal("expected the token exchange to fail")
				}
				if _, denied := err.(errtypes.PermissionDenied); denied != tc.denied {
					t.Fatalf("got %T (%v), want permission denied = %v", err, err, tc.denied)
				}
				if _, ok := err.(errtypes.IsInvalidCredentials); ok {
					t.Fatalf("got %T (%v), which asks the local user to log in again", err, err)
				}
				if !strings.Contains(err.Error(), tc.cause) || strings.Contains(err.Error(), ocmShareSecret) {
					t.Fatalf("error = %q, want cause %q and no secret", err, tc.cause)
				}
			})
		}
	}
}

func TestReceivedExchangeFailureKeepsCauseInLog(t *testing.T) {
	script := &scriptedSender{tokenStatus: http.StatusServiceUnavailable}
	srv := startScriptedSender(t, script)
	stampGateway(&mockReceivedGateway{shares: []*ocmpb.ReceivedShare{scriptedShare(srv, false)}})
	ctx, logs := loggedContext(t)

	if _, _, _, err := newTestReceivedDriver(t).webdavClient(ctx, &provider.Reference{Path: "/share-abc"}); err != nil {
		t.Fatalf("webdavClient: %v", err)
	}
	if !strings.Contains(logs.String(), "token exchange returned HTTP 503") {
		t.Fatalf("logs miss the exchange failure cause: %s", logs)
	}
	assertLogMode(t, logs, modeBearer)
}
