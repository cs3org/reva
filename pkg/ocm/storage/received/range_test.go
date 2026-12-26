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
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ReneKroon/ttlcache/v2"
	ocmpb "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/storage"
	"github.com/stretchr/testify/require"
	"github.com/studio-b12/gowebdav"
)

func TestReceivedDownloadRange(t *testing.T) {
	for _, tc := range []struct {
		name              string
		status            int
		interval, payload string
		chunked           bool
		want              string
	}{
		{"exact", 206, "bytes 2-5/10", "2345", false, "2345"},
		{"unknown total", 206, "bytes 2-5/*", "2345", true, "2345"},
		{"shifted", 206, "bytes 0-3/10", "0123", false, ""},
		{"wrong end", 206, "bytes 2-6/10", "2345", false, ""},
		{"missing", 206, "", "2345", false, ""},
		{"invalid total", 206, "bytes 2-5/5", "2345", false, ""},
		{"overflow", 206, "bytes 2-5/9223372036854775808", "2345", false, ""},
		{"trailing data", 206, "bytes 2-5/10 extra", "2345", false, ""},
		{"duplicate", 206, "bytes 2-5/10", "2345", false, ""},
		{"multipart", 206, "bytes 2-5/10", "2345", false, ""},
		{"truncated", 206, "bytes 2-5/10", "23", false, ""},
		{"short", 206, "bytes 2-5/10", "23", false, ""},
		{"long", 206, "bytes 2-5/10", "23456", false, ""},
		{"chunked short", 206, "bytes 2-5/10", "23", true, ""},
		{"chunked long", 206, "bytes 2-5/10", "23456", true, ""},
		{"ignored", 200, "", "0123456789", false, ""},
		{"ignored short", 200, "", "0123", false, ""},
		{"overlapping", 416, "bytes */10", "", false, ""},
		{"unsatisfiable", 416, "bytes */0", "", false, ""},
		{"bad size", 416, "bytes */-1", "", false, ""},
		{"duplicate size", 416, "bytes */2", "", false, ""},
		{"denied", 403, "", "", false, ""},
		{"not found", 404, "", "", false, ""},
		{"unavailable", 503, "", "", false, ""},
		{"redirect", 302, "", "", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gets atomic.Int32
			owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/a.txt" || r.Header.Get("Authorization") != "Bearer test" {
					t.Error("unexpected WebDAV request or credentials")
				}
				gets.Add(1)
				if r.Header.Get("Range") != "bytes=2-5" {
					t.Error("wrong Range")
				}
				if tc.interval != "" {
					w.Header().Set("Content-Range", tc.interval)
				}
				switch tc.name {
				case "duplicate", "duplicate size":
					w.Header().Add("Content-Range", tc.interval)
				case "multipart":
					w.Header().Set("Content-Type", "multipart/byteranges; boundary=example")
				case "truncated":
					w.Header().Set("Content-Length", "4")
				}
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(tc.status)
				if tc.chunked {
					w.(http.Flusher).Flush()
				}
				_, _ = io.WriteString(w, tc.payload)
			}))
			defer owner.Close()
			d := rangeDriver(t, owner)
			ref := &provider.Reference{Path: "/received/a.txt"}
			rc, err := d.Download(t.Context(), ref, []storage.Range{{Start: 2, Length: 4}})
			require.EqualValues(t, 1, gets.Load())
			if tc.want == "" && !tc.chunked && tc.name != "truncated" {
				require.Error(t, err)
				require.Nil(t, rc)
				switch {
				case tc.status == http.StatusForbidden:
					require.IsType(t, errtypes.PermissionDenied(""), err)
				case tc.status == http.StatusNotFound:
					require.IsType(t, errtypes.NotFound(""), err)
				case tc.name == "unsatisfiable":
					sized, ok := err.(interface{ UnsatisfiedRangeSize() int64 })
					require.True(t, ok, "got %T: %v", err, err)
					require.Zero(t, sized.UnsatisfiedRangeSize())
					require.NotImplements(t, (*errtypes.IsNotSupported)(nil), err)
				case tc.status >= 300:
					require.True(t, gowebdav.IsErrCode(err, tc.status))
				}
				return
			}
			require.NoError(t, err)
			defer func() { require.NoError(t, rc.Close()) }()
			var body strings.Builder
			n, err := io.CopyN(&body, rc, 4)
			if tc.want == "" {
				require.Error(t, err)
				require.Less(t, n, int64(4))
				if tc.chunked {
					n, again := rc.Read(make([]byte, 1))
					require.Zero(t, n)
					require.ErrorIs(t, again, err)
				}
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, body.String())
			}
		})
	}
}

func rangeDriver(t *testing.T, owner *httptest.Server) *driver {
	t.Helper()
	stampGateway(&mockReceivedGateway{shares: []*ocmpb.ReceivedShare{
		testReceivedShare(owner.Listener.Addr().String(), "received", false),
	}})
	d := &driver{ccache: ttlcache.NewCache(), webdavTransport: owner.Client().Transport}
	t.Cleanup(func() { d.ccache.Close() })
	c := d.newWebDAVClient(owner.URL, map[string]string{"Authorization": "Bearer test"})
	require.NoError(t, d.ccache.Set("received", &cachedClient{client: c, mode: modeBearer}))
	return d
}

func TestReceivedRangeLifetime(t *testing.T) {
	for _, action := range []string{"reject", "unsatisfiable", "close", "cancel"} {
		t.Run(action, func(t *testing.T) {
			closed := make(chan struct{})
			owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") == "" {
					if r.Header.Get("Authorization") != "Bearer test" {
						t.Error("lost cached credentials")
					}
					_, _ = io.WriteString(w, "0123456789")
					return
				}
				status := http.StatusPartialContent
				if action == "unsatisfiable" {
					w.Header().Set("Content-Range", "bytes */2")
					status = http.StatusRequestedRangeNotSatisfiable
				} else if action != "reject" {
					w.Header().Set("Content-Range", "bytes 2-5/10")
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "2345")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				close(closed)
			}))
			defer owner.Close()
			defer owner.CloseClientConnections()
			d := rangeDriver(t, owner)
			ref := &provider.Reference{Path: "/received/a.txt"}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rc, err := d.Download(ctx, ref, []storage.Range{{Start: 2, Length: 4}})
			switch action {
			case "reject", "unsatisfiable":
				require.Error(t, err)
				require.Nil(t, rc)
			case "close":
				require.NoError(t, err)
				require.NoError(t, rc.Close())
			case "cancel":
				require.NoError(t, err)
				defer rc.Close()
				cancel()
			}
			select {
			case <-closed:
			case <-time.After(3 * time.Second):
				t.Fatal("the range request is still open")
			}
			if action == "cancel" {
				n, err := io.CopyN(io.Discard, rc, 4)
				require.Error(t, err)
				require.Less(t, n, int64(4))
			}
			full, err := d.Download(t.Context(), ref, nil)
			require.NoError(t, err)
			defer full.Close()
			body, err := io.ReadAll(full)
			require.NoError(t, err)
			require.Equal(t, "0123456789", string(body))
		})
	}
}

func TestReceivedInvalidRange(t *testing.T) {
	for _, ranges := range [][]storage.Range{
		{{Start: -1, Length: 1}}, {{Length: 0}}, {{Length: -1}},
		{{Start: math.MaxInt64, Length: 2}},
	} {
		_, err := (&driver{}).Download(t.Context(), &provider.Reference{Path: "/received/a.txt"}, ranges)
		require.IsType(t, errtypes.BadRequest(""), err)
	}
	_, err := (&driver{}).Download(t.Context(), nil, []storage.Range{{Length: 1}, {Start: 2, Length: 1}})
	require.IsType(t, errtypes.NotSupported(""), err)
}
