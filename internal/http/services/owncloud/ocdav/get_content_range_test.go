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

package ocdav

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	mockgateway "github.com/cs3org/go-cs3apis/mocks/github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	"github.com/cs3org/reva/v3/pkg/httpclient"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestGetContentRange(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	gw.On("Stat", mock.Anything, mock.Anything).Return(&provider.StatResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		Info:   &provider.ResourceInfo{Id: &provider.ResourceId{}, Mtime: &types.Timestamp{}, Size: 5},
	}, nil)
	gw.On("InitiateFileDownload", mock.Anything, mock.Anything).Return(&gateway.InitiateFileDownloadResponse{
		Status:    &rpc.Status{Code: rpc.Code_CODE_OK},
		Protocols: []*gateway.FileDownloadProtocol{{Protocol: "simple", DownloadEndpoint: "file:///file.txt"}},
	}, nil)
	stampGateway(gw)
	rt := http.NewFileTransportFS(fstest.MapFS{"file.txt": {Data: []byte("hello")}})
	s := &svc{client: httpclient.New(httpclient.RoundTripper(rt))}

	for _, tt := range []struct {
		name, reqRange, body string
		status               int
		contentRange         []string
	}{
		{"unsatisfiable", "bytes=9-", "", http.StatusRequestedRangeNotSatisfiable, []string{"bytes */5"}},
		// The file transport sends no Content-Range for a malformed range.
		{"missing header", "invalid", "", http.StatusRequestedRangeNotSatisfiable, nil},
		{"partial content", "bytes=1-3", "ell", http.StatusPartialContent, []string{"bytes 1-3/5"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/file.txt", nil)
			r.Header.Set(HeaderRange, tt.reqRange)
			w := httptest.NewRecorder()
			s.handleGet(r.Context(), w, r, &provider.Reference{Path: r.URL.Path}, "simple", zerolog.Nop())
			require.Equal(t, tt.status, w.Code)
			require.Equal(t, tt.contentRange, w.Result().Header.Values(HeaderContentRange))
			require.Equal(t, tt.body, w.Body.String())
		})
	}
}
