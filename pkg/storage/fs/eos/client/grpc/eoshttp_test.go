package eosgrpc

import (
	"context"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/storage"
	eosclient "github.com/cs3org/reva/v3/pkg/storage/fs/eos/client"
	"github.com/stretchr/testify/require"
)

type readResponse struct {
	io.Reader
	status        int
	contentRange  string
	contentLength string
	extraHeader   http.Header
	requested     string
	closed        bool
}

func (r *readResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	r.requested = req.Header.Get("Range")
	w := httptest.NewRecorder()
	maps.Copy(w.Header(), r.extraHeader)
	if r.contentRange != "" {
		w.Header().Add("Content-Range", r.contentRange)
	}
	if r.contentLength != "" {
		w.Header().Set("Content-Length", r.contentLength)
	}
	w.WriteHeader(r.status)
	resp := w.Result()
	resp.Body = r
	return resp, nil
}

func (r *readResponse) Close() error {
	r.closed = true
	return nil
}

func TestReadRange(t *testing.T) {
	single := []storage.Range{{Start: 2, Length: 3}}
	multiple := []storage.Range{{Start: 0, Length: 1}, {Start: 4, Length: 2}}
	for _, tt := range []struct {
		name         string
		ranges       []storage.Range
		status       int
		contentRange string
		body         string
		localTemp    bool
		wantErr      bool
	}{
		{"full file", nil, 200, "", "abcdef", false, false},
		{"single range", single, 206, "bytes 2-4/6", "cde", false, false},
		{"unknown size", single, 206, "bytes 2-4/*", "cde", false, false},
		{"ignored range", single, 200, "", "abcdef", false, true},
		{"missing range", single, 206, "", "cde", false, true},
		{"shifted range", single, 206, "bytes 1-3/6", "bcd", false, true},
		{"short range", single, 206, "bytes 2-3/6", "cd", false, true},
		{"reversed range", single, 206, "bytes 4-2/6", "cde", false, true},
		{"unsatisfied range", single, 206, "bytes */6", "cde", false, true},
		{"overflowing size", single, 206, "bytes 2-4/18446744073709551616", "cde", false, true},
		{"invalid size", single, 206, "bytes 2-4/4", "cde", false, true},
		{"short body", single, 206, "bytes 2-4/6", "cd", false, true},
		{"temporary file", single, 206, "bytes 2-4/6", "cde", true, false},
		{"temporary multiple ranges", multiple, 206, "", "aef", true, false},
		{"temporary file error", single, 200, "", "abcdef", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := &readResponse{
				Reader:        strings.NewReader(tt.body),
				status:        tt.status,
				contentRange:  tt.contentRange,
				contentLength: strconv.Itoa(len(tt.body)),
			}
			c := Client{
				opt: &Options{ReadUsesLocalTemp: tt.localTemp, CacheDirectory: t.TempDir()},
				httpcl: &EOSHTTPClient{
					opt: &HTTPOptions{BaseURL: "http://eos.test", OpTimeout: 10},
					cl:  &http.Client{Transport: resp},
				},
			}
			reader, err := c.Read(t.Context(), eosclient.Authorization{}, "/file", tt.ranges)
			switch len(tt.ranges) {
			case 2:
				require.Equal(t, "bytes=0-0,4-5", resp.requested)
			case 1:
				require.Equal(t, "bytes=2-4", resp.requested)
			case 0:
				require.Empty(t, resp.requested)
			}
			require.Equal(t, tt.localTemp || tt.wantErr, resp.closed)
			if tt.wantErr {
				require.Error(t, err)
				require.Nil(t, reader)
			} else {
				require.NoError(t, err)
				require.NotNil(t, reader)
				if tt.localTemp {
					entries, err := os.ReadDir(c.opt.CacheDirectory)
					require.NoError(t, err)
					require.Len(t, entries, 1)
				}
				got, err := io.ReadAll(reader)
				require.NoError(t, reader.Close())
				require.NoError(t, err)
				require.Equal(t, tt.body, string(got))
			}
			require.True(t, resp.closed)
			entries, err := os.ReadDir(c.opt.CacheDirectory)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func TestReadInvalidRange(t *testing.T) {
	resp := &readResponse{status: http.StatusOK}
	c := EOSHTTPClient{
		opt: &HTTPOptions{BaseURL: "http://eos.test", OpTimeout: 10},
		cl:  &http.Client{Transport: resp},
	}
	for _, r := range []storage.Range{{Start: -1, Length: 1}, {Start: 1}, {Length: -1}, {Start: math.MaxInt64, Length: 2}} {
		_, err := c.GETFile(t.Context(), "", eosclient.Authorization{}, "/file", nil, []storage.Range{r})
		require.Error(t, err)
		require.Empty(t, resp.requested)
	}
}

func TestReadInvalidTemporaryRange(t *testing.T) {
	for _, tt := range []struct {
		name   string
		header http.Header
		body   string
	}{
		{"duplicate", http.Header{"Content-Range": {"bytes 2-4/6"}}, "cde"},
		{"multipart", http.Header{"Content-Type": {"Multipart/ByteRanges; boundary=x"}}, "cde"},
		{"second multipart type", http.Header{"Content-Type": {"text/plain", "multipart/byteranges"}}, "cde"},
		{"overlong", nil, "abcdef"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := &readResponse{
				Reader:       strings.NewReader(tt.body),
				status:       http.StatusPartialContent,
				contentRange: "bytes 2-4/6",
				extraHeader:  tt.header,
			}
			c := Client{
				opt: &Options{ReadUsesLocalTemp: true, CacheDirectory: t.TempDir()},
				httpcl: &EOSHTTPClient{
					opt: &HTTPOptions{BaseURL: "http://eos.test", OpTimeout: 10},
					cl:  &http.Client{Transport: resp},
				},
			}
			reader, err := c.Read(t.Context(), eosclient.Authorization{}, "/file", []storage.Range{{Start: 2, Length: 3}})
			require.Error(t, err)
			require.Nil(t, reader)
			require.True(t, resp.closed)
			entries, err := os.ReadDir(c.opt.CacheDirectory)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func TestReadRangeWithoutContentLength(t *testing.T) {
	for _, tt := range []struct {
		name    string
		body    io.Reader
		wantErr error
	}{
		{"short", strings.NewReader("cd"), io.ErrUnexpectedEOF},
		{"exact", iotest.OneByteReader(strings.NewReader("cde")), nil},
		{"final EOF", iotest.DataErrReader(strings.NewReader("cde")), nil},
		{"overlong", strings.NewReader("abcdef"), errtypes.InternalError("overlong byte range response from EOS")},
		{"final error", iotest.DataErrReader(io.MultiReader(strings.NewReader("cde"), iotest.ErrReader(io.ErrClosedPipe))), io.ErrClosedPipe},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := &readResponse{Reader: tt.body, status: http.StatusPartialContent, contentRange: "bytes 2-4/6"}
			c := EOSHTTPClient{
				opt: &HTTPOptions{BaseURL: "http://eos.test", OpTimeout: 10},
				cl:  &http.Client{Transport: resp},
			}
			reader, err := c.GETFile(t.Context(), "", eosclient.Authorization{}, "/file", nil, []storage.Range{{Start: 2, Length: 3}})
			require.NoError(t, err)
			var got strings.Builder
			n, err := io.CopyN(&got, reader, 3)
			require.NoError(t, reader.Close())
			require.True(t, resp.closed)
			require.ErrorIs(t, err, tt.wantErr)
			if tt.wantErr == nil {
				require.Equal(t, "cde", got.String())
			} else {
				require.Less(t, n, int64(3))
			}
		})
	}
}

// Test that, when the PUTFile method is called with disableVersioning
// set to true, the url for the EOS endpoint contains the right query param
func TestDisableVersioningLeadsToCorrectQueryParams(t *testing.T) {

	stream := io.NopCloser(strings.NewReader("Hello world!"))
	length := int64(12)
	app := "my-app"
	urlpath := "/my-file.txt?queryparam=1"
	token := "my-secret-token"

	// Create fake HTTP server that acts as the EOS endpoint
	calls := 0
	mockServerUpload := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				calls++
				queryValues := r.URL.Query()
				if queryValues.Get("eos.versioning") == "" {
					t.Errorf("Query parameter eos.versioning not set")
				}
				if q := queryValues.Get("eos.versioning"); q != strconv.Itoa(0) {
					t.Errorf("Query parameter eos.versioning set to wrong value; got %s, expected 0", q)
				}
			},
		),
	)

	// Create EOS HTTP Client
	// TODO: right now, expects files to be on the FS
	client, err := NewEOSHTTPClient(&HTTPOptions{
		BaseURL: mockServerUpload.URL,
	})
	if err != nil {
		t.Errorf("Failed to construct client: %s", err.Error())
	}

	// Test actual PUTFile call
	client.PUTFile(context.Background(), "remote-user", eosclient.Authorization{
		Token: token}, urlpath, stream, length, app, true)

	// If no connection was made to the EOS endpoint, something is wrong
	if calls == 0 {
		t.Errorf("EOS endpoint was not called. ")
	}
}
