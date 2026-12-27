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
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	ocmpb "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/storage"
	"github.com/stretchr/testify/require"
	"github.com/studio-b12/gowebdav"
)

func TestReceivedDownloadRange(t *testing.T) {
	ref := &provider.Reference{Path: "/received/a.txt"}
	for _, tc := range []struct {
		name     string
		status   int
		interval string
		holdOpen bool
	}{
		{"retry", 206, "bytes 2-5/10", false},
		{"close", 206, "bytes 2-5/10", true},
		{"cancel", 206, "bytes 2-5/10", true},
		{"reject", 206, "", true},
		{"ignored", 200, "", false},
		{"unsized", 416, "", false},
		{"empty file", 416, "bytes */0", true},
		{"overlap", 416, "bytes */10", false},
		{"denied", 403, "", false},
		{"not found", 404, "", false},
		{"unavailable", 503, "", false},
		{"redirect", 302, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gets atomic.Int32
			closed := make(chan struct{})
			owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "PROPFIND" {
					writeReceivedWebDAVPropfind(w, true)
					return
				}
				if r.Method != http.MethodGet || (tc.name != "retry" && (r.URL.Path != "/a.txt" || r.Header.Get("Authorization") != "Bearer test")) {
					t.Error("unexpected WebDAV request or credentials")
				}
				if r.Header.Get("Range") == "" {
					_, _ = io.WriteString(w, "0123456789")
					return
				}
				if r.Header.Get("Range") != "bytes=2-5" {
					t.Error("wrong Range")
				}
				if gets.Add(1) == 1 && tc.name == "retry" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if tc.interval != "" {
					w.Header().Set("Content-Range", tc.interval)
				}
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "2345")
				if tc.holdOpen {
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					close(closed)
				}
			}))
			defer owner.Close()
			defer owner.CloseClientConnections()
			stampGateway(&mockReceivedGateway{shares: []*ocmpb.ReceivedShare{
				testReceivedShare(owner.Listener.Addr().String(), "received", false),
			}})
			d := newTestReceivedDriver(t)
			defer d.ccache.Close()
			defer d.discoveryCache.Close()
			defer d.exchangeMiss.Close()
			c := d.newWebDAVClient(owner.URL, map[string]string{"Authorization": "Bearer test"})
			require.NoError(t, d.ccache.Set("received", &cachedClient{client: c, mode: modeBearer}))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rc, err := d.Download(ctx, ref, []storage.Range{{Start: 2, Length: 4}})
			switch tc.name {
			case "retry":
				require.NoError(t, err)
				require.EqualValues(t, 2, gets.Load())
				body, err := io.ReadAll(rc)
				require.NoError(t, rc.Close())
				require.NoError(t, err)
				require.Equal(t, "2345", string(body))
			case "close":
				require.NoError(t, err)
				require.NoError(t, rc.Close())
			case "cancel":
				require.NoError(t, err)
				defer rc.Close()
				cancel()
			default:
				require.Nil(t, rc)
				require.Error(t, err)
				switch tc.status {
				case 403:
					require.IsType(t, errtypes.PermissionDenied(""), err)
				case 404:
					require.IsType(t, errtypes.NotFound(""), err)
				case 416:
					var sized interface{ UnsatisfiedRangeSize() int64 }
					var refused interface{ IsRangeNotSatisfiable() }
					require.Equal(t, tc.name == "empty file", errors.As(err, &sized))
					require.Equal(t, tc.name == "unsized", errors.As(err, &refused))
					if sized != nil {
						require.Zero(t, sized.UnsatisfiedRangeSize())
					}
				case 302, 503:
					require.True(t, gowebdav.IsErrCode(err, tc.status))
				}
			}
			if tc.name != "retry" {
				require.EqualValues(t, 1, gets.Load())
			}
			if tc.holdOpen {
				select {
				case <-closed:
				case <-time.After(3 * time.Second):
					t.Fatal("the range request is still open")
				}
			}
			if tc.name == "cancel" {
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
