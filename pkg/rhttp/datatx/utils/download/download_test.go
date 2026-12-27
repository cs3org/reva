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

package download

import (
	"context"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/storage"
	"github.com/stretchr/testify/require"
)

type downloadFS struct {
	storage.FS
	io.ReadCloser
	data     string
	revision string
	perms    *provider.ResourcePermissions
	err      error
	opened   int
	closed   atomic.Int32
}

func (fs *downloadFS) GetMD(context.Context, *provider.Reference, []string) (*provider.ResourceInfo, error) {
	return &provider.ResourceInfo{Size: uint64(len(fs.data)), MimeType: "text/plain", PermissionSet: fs.perms}, nil
}

func (fs *downloadFS) ListRevisions(context.Context, *provider.Reference) ([]*provider.FileVersion, error) {
	return []*provider.FileVersion{{Key: "v1", Size: uint64(len(fs.revision))}}, nil
}

func (fs *downloadFS) DownloadRevision(context.Context, *provider.Reference, string) (io.ReadCloser, error) {
	fs.opened++
	fs.ReadCloser = io.NopCloser(strings.NewReader(fs.revision))
	return fs, nil
}

func (fs *downloadFS) Download(_ context.Context, _ *provider.Reference, ranges []storage.Range) (io.ReadCloser, error) {
	fs.opened++
	if fs.err != nil {
		return nil, fs.err
	}
	if fs.ReadCloser == nil {
		data := fs.data
		if len(ranges) > 0 {
			data = ""
			for _, r := range ranges {
				data += fs.data[r.Start : r.Start+r.Length]
			}
		}
		fs.ReadCloser = io.NopCloser(strings.NewReader(data))
	}
	return fs, nil
}

func (fs *downloadFS) Close() error {
	fs.closed.Add(1)
	return fs.ReadCloser.Close()
}

func TestUploaderCannotDownload(t *testing.T) {
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		t.Run(method, func(t *testing.T) {
			fs := &downloadFS{data: "doc", perms: permissions.NewUploaderRole().CS3ResourcePermissions()}
			w := httptest.NewRecorder()
			GetOrHeadFile(w, httptest.NewRequest(method, "/doc", nil), fs, "")
			require.Equal(t, http.StatusForbidden, w.Code)
			require.Zero(t, fs.opened)
			require.NotContains(t, w.Result().Header, "Content-Length")
		})
	}
}

func TestRevisionIgnoresRange(t *testing.T) {
	fs := &downloadFS{data: "new", revision: "original", perms: permissions.NewViewerRole().CS3ResourcePermissions()}
	r := httptest.NewRequest(http.MethodGet, "/doc?version_key=v1", nil)
	r.Header.Set("Range", "bytes=5-")
	w := httptest.NewRecorder()
	GetOrHeadFile(w, r, fs, "")
	h := w.Result().Header
	require.Equal(t, http.StatusOK, w.Code)
	require.NotContains(t, h, "Content-Range")
	require.Equal(t, strconv.Itoa(len(fs.revision)), h.Get("Content-Length"))
	require.Equal(t, fs.revision, w.Body.String())
}

type unsizedRefusal struct{}

func (unsizedRefusal) Error() string          { return "range not satisfiable" }
func (unsizedRefusal) IsRangeNotSatisfiable() {}

func TestDownloadErrors(t *testing.T) {
	for _, tt := range []struct {
		err          error
		full, ranged int
	}{
		{errtypes.PermissionDenied("denied"), 403, 403},
		{errtypes.NotFound("missing"), 404, 404},
		{fmt.Errorf("open: %w", errtypes.PermissionDenied("denied")), 403, 403},
		{errtypes.InternalError("failed"), 500, 500},
		{errtypes.NotSupported("ranges"), 500, 416},
		{fmt.Errorf("open: %w", unsizedRefusal{}), 500, 416},
	} {
		for header, want := range map[string]int{"": tt.full, "bytes=1-2": tt.ranged, "bytes=1-2,7-8": tt.ranged} {
			t.Run(tt.err.Error()+"/"+header, func(t *testing.T) {
				fs := &downloadFS{data: "0123456789", err: tt.err}
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodGet, "/doc", nil)
				r.Header.Set("Range", header)
				GetOrHeadFile(w, r, fs, "")
				require.Equal(t, want, w.Code)
				require.NotContains(t, w.Result().Header, "Content-Range")
				require.Equal(t, 1, fs.opened)
			})
		}
	}
}

type unsatisfiedRange int64

func (e unsatisfiedRange) Error() string               { return fmt.Sprintf("no overlap with %d bytes", int64(e)) }
func (e unsatisfiedRange) UnsatisfiedRangeSize() int64 { return int64(e) }

func TestDownloadUnsatisfiedRange(t *testing.T) {
	for _, tt := range []struct {
		name, header string
		err          error
		status       int
		contentRange string
	}{
		{"native", "bytes=5-6", unsatisfiedRange(3), 416, "bytes */3"},
		{"wrapped", "bytes=5-6", fmt.Errorf("open: %w", unsatisfiedRange(3)), 416, "bytes */3"},
		{"multiple ranges", "bytes=5-6,8-9", unsatisfiedRange(3), 416, "bytes */3"},
		{"empty", "bytes=5-6", unsatisfiedRange(0), 416, "bytes */0"},
		{"negative size", "bytes=5-6", unsatisfiedRange(-1), 500, ""},
		{"overlap", "bytes=8-9,5-6", unsatisfiedRange(6), 500, ""},
		{"suffix after shrink", "bytes=-2", unsatisfiedRange(3), 500, ""},
		{"no range", "", unsatisfiedRange(3), 500, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fs := &downloadFS{data: "0123456789", err: tt.err}
			r := httptest.NewRequest(http.MethodGet, "/doc", nil)
			r.Header.Set("Range", tt.header)
			w := httptest.NewRecorder()
			GetOrHeadFile(w, r, fs, "")
			require.Equal(t, tt.status, w.Code)
			require.Equal(t, tt.contentRange, w.Result().Header.Get("Content-Range"))
			require.Equal(t, 1, fs.opened)
		})
	}
}

func TestDownloadRanges(t *testing.T) {
	const data = "0123456789"
	for _, tt := range []struct {
		method, data, header string
		status               int
		contentRange, body   string
	}{
		{"GET", data, "", 200, "", data},
		{"HEAD", data, "bytes=1-2,7-8", 200, "", ""},
		{"HEAD", data, "bytes=10-", 200, "", ""},
		{"GET", "", "bytes=-1", 200, "", ""},
		{"GET", "", "bytes=0-", 200, "", ""},
		{"GET", data, "bytes=-0", 416, "bytes */10", ""},
		{"GET", data, "bytes=10-", 416, "bytes */10", ""},
		{"GET", data, "bytes=7-18", 206, "bytes 7-9/10", "789"},
		{"GET", data, "bytes=-0,1-2,10-", 206, "bytes 1-2/10", "12"},
		{"GET", data, "bytes=-2", 206, "bytes 8-9/10", "89"},
	} {
		t.Run(tt.method+"/"+tt.header, func(t *testing.T) {
			fs := &downloadFS{data: tt.data}
			r := httptest.NewRequest(tt.method, "/doc", nil)
			r.Header.Set("Range", tt.header)
			w := httptest.NewRecorder()
			GetOrHeadFile(w, r, fs, "")
			h := w.Result().Header
			require.Equal(t, tt.status, w.Code)
			require.Equal(t, tt.contentRange, h.Get("Content-Range"))
			require.Equal(t, tt.body, w.Body.String())
			if tt.method == http.MethodHead || tt.status == 416 {
				require.Zero(t, fs.opened)
			}
			if tt.status != 416 {
				length := len(tt.body)
				if tt.method == http.MethodHead {
					length = len(tt.data)
				}
				require.Equal(t, strconv.Itoa(length), h.Get("Content-Length"))
			}
		})
	}
}

func TestMultipartDownload(t *testing.T) {
	fs := &downloadFS{data: "0123456789"}
	r := httptest.NewRequest(http.MethodGet, "/doc", nil)
	r.Header.Set("Range", "bytes=1-2,7-8")
	w := httptest.NewRecorder()
	GetOrHeadFile(w, r, fs, "")

	require.Equal(t, http.StatusPartialContent, w.Code)
	h := w.Result().Header
	require.NotContains(t, h, "Content-Range")
	require.Equal(t, strconv.Itoa(w.Body.Len()), h.Get("Content-Length"))
	typ, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	require.NoError(t, err)
	require.Equal(t, "multipart/byteranges", typ)
	reader := multipart.NewReader(w.Body, params["boundary"])
	for _, want := range []struct{ header, data string }{{"bytes 1-2/10", "12"}, {"bytes 7-8/10", "78"}} {
		part, err := reader.NextPart()
		require.NoError(t, err)
		require.Equal(t, want.header, part.Header.Get("Content-Range"))
		body, err := io.ReadAll(part)
		require.NoError(t, err)
		require.Equal(t, want.data, string(body))
	}
	_, err = reader.NextPart()
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, 1, fs.opened)
	require.EqualValues(t, 1, fs.closed.Load())
}

func TestMultipartShortRead(t *testing.T) {
	fs := &downloadFS{data: "0123456789", ReadCloser: io.NopCloser(strings.NewReader("1"))}
	r := httptest.NewRequest(http.MethodGet, "/doc", nil)
	r.Header.Set("Range", "bytes=1-2,7-8")
	w := httptest.NewRecorder()
	GetOrHeadFile(w, r, fs, "")
	require.EqualValues(t, 1, fs.closed.Load())
	require.NotContains(t, w.Body.String(), "bytes 7-8/10")
}

func TestMultipartCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pw.Close()
		fs := &downloadFS{data: "0123456789", ReadCloser: pr}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/doc", nil)
		r.Header.Set("Range", "bytes=1-2,7-8")
		go GetOrHeadFile(httptest.NewRecorder(), r, fs, "")
		synctest.Wait()
		require.Equal(t, 1, fs.opened)
		require.Zero(t, fs.closed.Load())
		cancel()
		synctest.Wait()
		require.EqualValues(t, 1, fs.closed.Load())
	})
}
