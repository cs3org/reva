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
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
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

type duplicateContentRange struct{}

func (duplicateContentRange) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusRequestedRangeNotSatisfiable,
		Header:     http.Header{HeaderContentRange: {"bytes */10", "bytes */10"}},
		Body:       http.NoBody,
	}, nil
}

func TestGetRanges(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	gw.On("Stat", mock.Anything, mock.Anything).Return(&provider.StatResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		Info:   &provider.ResourceInfo{Id: &provider.ResourceId{}, Mtime: &types.Timestamp{}, MimeType: "text/plain", Size: 10},
	}, nil)
	gw.On("InitiateFileDownload", mock.Anything, mock.Anything).Return(&gateway.InitiateFileDownloadResponse{
		Status:    &rpc.Status{Code: rpc.Code_CODE_OK},
		Protocols: []*gateway.FileDownloadProtocol{{Protocol: "simple", DownloadEndpoint: "file:///doc.txt"}},
	}, nil)
	stampGateway(gw)
	rt := http.NewFileTransportFS(fstest.MapFS{"doc.txt": {Data: []byte("0123456789")}})

	for _, tt := range []struct {
		name, header string
		transport    http.RoundTripper
		status       int
		contentRange []string
		body         string
		multipart    bool
	}{
		{"single", "bytes=1-2", rt, 206, []string{"bytes 1-2/10"}, "12", false},
		{"multipart", "bytes=1-2,7-8", rt, 206, nil, "", true},
		{"sized", "bytes=10-", rt, 416, []string{"bytes */10"}, "", false},
		{"unsized", "invalid", rt, 416, nil, "", false},
		{"duplicate", "bytes=10-", duplicateContentRange{}, 502, nil, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := svc{client: httpclient.New(httpclient.RoundTripper(tt.transport))}
			r := httptest.NewRequest(http.MethodGet, "/doc.txt", nil)
			r.Header.Set(HeaderRange, tt.header)
			w := httptest.NewRecorder()
			s.handleGet(r.Context(), w, r, &provider.Reference{Path: r.URL.Path}, "simple", zerolog.Nop())
			h := w.Result().Header
			require.Equal(t, tt.status, w.Code)
			require.Equal(t, tt.contentRange, h.Values(HeaderContentRange))
			if !tt.multipart {
				require.Equal(t, tt.body, w.Body.String())
				return
			}
			typ, params, err := mime.ParseMediaType(h.Get(HeaderContentType))
			require.NoError(t, err)
			require.Equal(t, "multipart/byteranges", typ)
			require.NotEmpty(t, params["boundary"])
			require.True(t, strings.HasPrefix(w.Body.String(), "--"+params["boundary"]+"\r\n"))
		})
	}
}
