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
	"time"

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
	ctx           context.Context
	closed        bool
}

func (r *readResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	r.ctx = req.Context()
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

func (r *readResponse) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func (r *readResponse) Close() error {
	if r.closed {
		panic("EOS response closed twice")
	}
	r.closed = true
	return nil
}

func (r *readResponse) client(t *testing.T, localTemp bool) *Client {
	dir := t.TempDir()
	t.Cleanup(func() {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Empty(t, entries)
	})
	return &Client{
		opt: &Options{ReadUsesLocalTemp: localTemp, CacheDirectory: dir},
		httpcl: &EOSHTTPClient{
			opt: &HTTPOptions{BaseURL: "http://eos.test", OpTimeout: 10},
			cl:  &http.Client{Transport: r},
		},
	}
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
		{"overflowing size", single, 206, "bytes 2-4/9223372036854775808", "cde", false, true},
		{"invalid size", single, 206, "bytes 2-4/4", "cde", false, true},
		{"short body", single, 206, "bytes 2-4/6", "cd", false, true},
		{"temporary file", single, 206, "bytes 2-4/6", "cde", true, false},
		{"multiple ranges", multiple, 200, "", "abcdef", false, true},
		{"temporary multiple ranges", multiple, 206, "", "--x...", true, true},
		{"temporary file error", single, 200, "", "abcdef", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := &readResponse{
				Reader:        strings.NewReader(tt.body),
				status:        tt.status,
				contentRange:  tt.contentRange,
				contentLength: strconv.Itoa(len(tt.body)),
			}
			c := resp.client(t, tt.localTemp)
			reader, err := c.Read(t.Context(), eosclient.Authorization{}, "/file", tt.ranges)
			if tt.wantErr && reader != nil {
				reader.Close()
			}
			switch len(tt.ranges) {
			case 2:
				var unsupported errtypes.IsNotSupported
				require.ErrorAs(t, err, &unsupported)
				require.Nil(t, reader)
				require.Nil(t, resp.ctx)
				return
			case 1:
				require.Equal(t, "bytes=2-4", resp.requested)
			case 0:
				require.Empty(t, resp.requested)
			}
			if tt.wantErr {
				require.Error(t, err)
				require.Nil(t, reader)
			} else {
				require.NoError(t, err)
				require.NotNil(t, reader)
				if tt.localTemp {
					require.True(t, resp.closed)
					entries, err := os.ReadDir(c.opt.CacheDirectory)
					require.NoError(t, err)
					require.Len(t, entries, 1)
				} else {
					require.False(t, resp.closed)
				}
				got, err := io.ReadAll(reader)
				require.NoError(t, reader.Close())
				require.NoError(t, err)
				require.Equal(t, tt.body, string(got))
			}
			require.True(t, resp.closed)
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
	_, err := c.GETFile(t.Context(), "", eosclient.Authorization{}, "/file", nil, []storage.Range{{Length: 1}, {Start: 2, Length: 1}})
	var unsupported errtypes.IsNotSupported
	require.ErrorAs(t, err, &unsupported)
	require.Nil(t, resp.ctx)
}

func TestReadRangeError(t *testing.T) {
	var denied errtypes.IsPermissionDenied
	var missing errtypes.IsNotFound
	var sized interface{ UnsatisfiedRangeSize() int64 }
	var refused interface{ IsRangeNotSatisfiable() }
	var upstream errtypes.InternalError
	for _, tt := range []struct {
		name   string
		status int
		header []string
		want   any
		size   int64
	}{
		{"forbidden", 403, nil, &denied, 0},
		{"missing", 404, nil, &missing, 0},
		{"absent", 416, nil, &refused, 0},
		{"empty file", 416, []string{"bytes */0"}, &sized, 0},
		{"at end", 416, []string{"bytes */2"}, &sized, 2},
		{"overlap", 416, []string{"bytes */3"}, &upstream, 0},
		{"empty header", 416, []string{""}, &upstream, 0},
		{"malformed", 416, []string{"bytes */+1"}, &upstream, 0},
		{"duplicate", 416, []string{"bytes */1", "bytes */1"}, &upstream, 0},
		{"overflow", 416, []string{"bytes */9223372036854775808"}, &upstream, 0},
	} {
		for _, localTemp := range []bool{false, true} {
			t.Run(tt.name+"/temp="+strconv.FormatBool(localTemp), func(t *testing.T) {
				resp := &readResponse{Reader: strings.NewReader(""), status: tt.status}
				if tt.header != nil {
					resp.extraHeader = http.Header{"Content-Range": tt.header}
				}
				c := resp.client(t, localTemp)
				reader, err := c.Read(t.Context(), eosclient.Authorization{}, "/file", []storage.Range{{Start: 2, Length: 3}})
				require.Nil(t, reader)
				require.True(t, resp.closed)
				require.ErrorAs(t, err, tt.want)
				if tt.want == &sized {
					require.Equal(t, tt.size, sized.UnsatisfiedRangeSize())
				} else {
					require.NotErrorAs(t, err, &sized)
				}
			})
		}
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
		{"short", nil, "cd"},
		{"overlong", nil, "abcdef"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := &readResponse{
				Reader:       strings.NewReader(tt.body),
				status:       http.StatusPartialContent,
				contentRange: "bytes 2-4/6",
				extraHeader:  tt.header,
			}
			c := resp.client(t, true)
			reader, err := c.Read(t.Context(), eosclient.Authorization{}, "/file", []storage.Range{{Start: 2, Length: 3}})
			require.Error(t, err)
			require.Nil(t, reader)
			require.True(t, resp.closed)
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
			c := resp.client(t, false)
			reader, err := c.Read(t.Context(), eosclient.Authorization{}, "/file", []storage.Range{{Start: 2, Length: 3}})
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

type deadlineTransport struct{ calls int }

func (d *deadlineTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	d.calls++
	if d.calls > 1 {
		return nil, io.ErrUnexpectedEOF
	}
	return nil, req.Context().Err()
}

func TestReadRangeDeadlineBeforeHeaders(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()
	transport := &deadlineTransport{}
	c := (&readResponse{}).client(t, true)
	c.httpcl.cl.Transport = transport

	reader, err := c.Read(ctx, eosclient.Authorization{}, "/file", []storage.Range{{Length: 1}})
	require.Equal(t, 1, transport.calls)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, reader)
}

func TestReadRangeCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	resp := &readResponse{Reader: strings.NewReader("cde"), status: 206, contentRange: "bytes 2-4/6"}
	c := resp.client(t, false)
	reader, err := c.Read(ctx, eosclient.Authorization{}, "/file", []storage.Range{{Start: 2, Length: 3}})
	require.NoError(t, err)
	var first [1]byte
	_, err = io.ReadFull(reader, first[:])
	require.NoError(t, err)
	cancel()
	_, err = io.ReadAll(reader)
	require.NoError(t, reader.Close())
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, resp.closed)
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
