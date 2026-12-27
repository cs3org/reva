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

package byterange

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/storage"
	"github.com/stretchr/testify/require"
)

type countedBody struct {
	io.ReadCloser
	closes int
}

func (b *countedBody) Close() error {
	b.closes++
	return b.ReadCloser.Close()
}

func TestCheckResponse(t *testing.T) {
	r := storage.Range{Start: 2, Length: 4}
	for _, tc := range []struct {
		name    string
		status  int
		fields  []string
		body    string
		chunked bool
		want    string
	}{
		{"exact", 206, []string{"bytes 2-5/10"}, "2345", false, "2345"},
		{"unknown total", 206, []string{"bytes 2-5/*"}, "2345", true, "2345"},
		{"shifted", 206, []string{"bytes 0-3/10"}, "0123", false, ""},
		{"wrong end", 206, []string{"bytes 2-6/10"}, "2345", false, ""},
		{"missing", 206, nil, "2345", false, ""},
		{"invalid total", 206, []string{"bytes 2-5/5"}, "2345", false, ""},
		{"overflow", 206, []string{"bytes 2-5/9223372036854775808"}, "2345", false, ""},
		{"trailing data", 206, []string{"bytes 2-5/10 extra"}, "2345", false, ""},
		{"duplicate", 206, []string{"bytes 2-5/10", "bytes 2-5/10"}, "2345", false, ""},
		{"multipart", 206, []string{"bytes 2-5/10"}, "2345", false, ""},
		{"truncated", 206, []string{"bytes 2-5/10"}, "23", false, "read error"},
		{"short", 206, []string{"bytes 2-5/10"}, "23", false, ""},
		{"long", 206, []string{"bytes 2-5/10"}, "23456", false, ""},
		{"chunked short", 206, []string{"bytes 2-5/10"}, "23", true, "read error"},
		{"chunked long", 206, []string{"bytes 2-5/10"}, "23456", true, "read error"},
		{"ignored", 200, nil, "0123456789", false, ""},
		{"ignored short", 200, nil, "0123", false, ""},
		{"unsized", 416, nil, "", false, "unsized"},
		{"zero", 416, []string{"bytes */0"}, "", false, "sized"},
		{"empty", 416, []string{""}, "", false, ""},
		{"overlap", 416, []string{"bytes */3"}, "", false, ""},
		{"negative", 416, []string{"bytes */-1"}, "", false, ""},
		{"malformed", 416, []string{"bytes */2 extra"}, "", false, ""},
		{"overflow size", 416, []string{"bytes */9223372036854775808"}, "", false, ""},
		{"duplicate size", 416, []string{"bytes */2", "bytes */2"}, "", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header()["Content-Range"] = tc.fields
				switch tc.name {
				case "multipart":
					w.Header().Set("Content-Type", "multipart/byteranges; boundary=example")
				case "truncated":
					w.Header().Set("Content-Length", "4")
				}
				w.WriteHeader(tc.status)
				if tc.chunked {
					w.(http.Flusher).Flush()
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			res, err := server.Client().Get(server.URL)
			require.NoError(t, err)
			body := &countedBody{ReadCloser: res.Body}
			res.Body = body
			err = CheckResponse(res, r, nil)
			switch tc.want {
			case "", "sized", "unsized":
				require.Error(t, err)
				require.Equal(t, 1, body.closes)
				var sized interface{ UnsatisfiedRangeSize() int64 }
				require.Equal(t, tc.want == "sized", errors.As(err, &sized))
				var refused interface{ IsRangeNotSatisfiable() }
				require.Equal(t, tc.want == "unsized", errors.As(err, &refused))
				var unsupported errtypes.IsNotSupported
				require.NotErrorAs(t, err, &unsupported)
				return
			}
			require.NoError(t, err)
			require.Zero(t, body.closes)
			defer func() {
				require.NoError(t, res.Body.Close())
				require.Equal(t, 1, body.closes)
			}()
			var dst strings.Builder
			n, err := io.CopyN(&dst, res.Body, r.Length)
			if tc.want == "read error" {
				require.Error(t, err)
				require.Less(t, n, r.Length)
				if tc.chunked {
					n, again := res.Body.Read(make([]byte, 1))
					require.Zero(t, n)
					require.ErrorIs(t, again, err)
				}
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, dst.String())
			}
		})
	}
}
