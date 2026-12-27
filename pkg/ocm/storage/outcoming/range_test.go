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

package outcoming

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	mockgateway "github.com/cs3org/go-cs3apis/mocks/github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/datagateway"
	"github.com/cs3org/reva/v3/pkg/appctx"
	authscope "github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/storage"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestOutcomingDownloadRange(t *testing.T) {
	partial := []storage.Range{{Start: 2, Length: 4}}
	for _, tc := range []struct {
		name                    string
		ranges                  []storage.Range
		status                  int
		interval, payload, want string
	}{
		{"full", nil, 200, "", "0123456789", "0123456789"},
		{"full redirect", nil, 307, "", "", "0123456789"},
		{"exact", partial, 206, "bytes 2-5/10", "2345", "2345"},
		{"wrong file size", partial, 206, "bytes 2-5/11", "2345", ""},
		{"ignored", partial, 200, "", "0123456789", ""},
		{"denied", partial, 403, "", "", ""},
		{"missing", partial, 404, "", "", ""},
		{"unsatisfiable", partial, 416, "bytes */2", "", ""},
		{"overlapping", partial, 416, "bytes */10", "", ""},
		{"no size", partial, 416, "", "", ""},
		{"redirect", partial, 307, "", "", ""},
		{"cancel", partial, 206, "bytes 2-5/10", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gets atomic.Int32
			closed := make(chan struct{})
			holdOpen := tc.name == "cancel" || tc.name == "ignored"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.ranges == nil && r.URL.Path == "/elsewhere" {
					_, _ = io.WriteString(w, "0123456789")
					return
				}
				if gets.Add(1) != 1 {
					t.Error("unexpected second transfer request")
					return
				}
				if r.Method != http.MethodGet || r.Header.Get(datagateway.TokenTransportHeader) != "transfer" || r.Header.Get(appctx.TokenHeader) != "owner-token" {
					t.Error("unexpected transfer request or credentials")
				}
				wantRange := ""
				if tc.ranges != nil {
					wantRange = "bytes=2-5"
				}
				if r.Header.Get("Range") != wantRange {
					t.Error("wrong Range")
				}
				if tc.interval != "" {
					w.Header().Set("Content-Range", tc.interval)
				}
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.payload)
				if holdOpen {
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					close(closed)
				}
			}))
			defer server.Close()
			defer server.CloseClientConnections()
			d, _ := pathEnv(t, provider.ResourceType_RESOURCE_TYPE_FILE)
			gw, err := pathTestResolver.Gateway(t.Context())
			require.NoError(t, err)
			gw.(*mockgateway.MockGatewayAPIClient).EXPECT().InitiateFileDownload(mock.Anything, mock.Anything).Return(
				&gateway.InitiateFileDownloadResponse{
					Status:    &rpc.Status{Code: rpc.Code_CODE_OK},
					Protocols: []*gateway.FileDownloadProtocol{{Protocol: "simple", DownloadEndpoint: server.URL, Token: "transfer"}},
				}, nil).Once()
			ctx, cancel := context.WithCancel(scopedContext(t, authscope.AddOCMShareScope, pathTestShare("one")))
			defer cancel()
			rc, err := d.Download(ctx, &provider.Reference{Path: "/ocm/one"}, tc.ranges)
			require.EqualValues(t, 1, gets.Load())
			switch {
			case tc.name == "cancel":
				require.NoError(t, err)
				defer rc.Close()
				cancel()
			case tc.want == "":
				require.Error(t, err)
				require.Nil(t, rc)
				switch tc.status {
				case http.StatusForbidden:
					require.IsType(t, errtypes.PermissionDenied(""), err)
				case http.StatusNotFound:
					require.IsType(t, errtypes.NotFound(""), err)
				case http.StatusRequestedRangeNotSatisfiable:
					require.ErrorContains(t, err, "416")
					var sized interface{ UnsatisfiedRangeSize() int64 }
					var refused interface{ IsRangeNotSatisfiable() }
					require.Equal(t, tc.name == "unsatisfiable", errors.As(err, &sized))
					require.Equal(t, tc.name == "no size", errors.As(err, &refused))
					if sized != nil {
						require.EqualValues(t, 2, sized.UnsatisfiedRangeSize())
					}
					require.NotImplements(t, (*errtypes.IsNotSupported)(nil), err)
				}
			default:
				require.NoError(t, err)
				defer rc.Close()
				body, err := io.ReadAll(rc)
				require.NoError(t, err)
				require.Equal(t, tc.want, string(body))
			}
			if holdOpen {
				select {
				case <-closed:
				case <-time.After(3 * time.Second):
					t.Fatal("the transfer request is still open")
				}
			}
		})
	}
}
