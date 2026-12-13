package ocm

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ReneKroon/ttlcache/v2"
	ocmpb "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/studio-b12/gowebdav"
)

type ownerDAVTransport func(*http.Request) (*http.Response, error)

func (f ownerDAVTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestReceivedOwnerStatus(t *testing.T) {
	transportErr := errors.New("transport failed (403)")
	for _, tc := range []struct {
		name, method, path string
		status             int
	}{
		{"PUT denied", "PUT", "shared-doc.txt", http.StatusForbidden},
		{"overwrite", "PUT", "shared-doc.txt", http.StatusNoContent},
		{"PUT failed", "PUT", "shared-doc.txt", http.StatusServiceUnavailable},
		{"PUT transport failure", "PUT", "shared-doc.txt", 0},
		{"parent denied", "MKCOL", "dir/child.txt", http.StatusForbidden},
		{"DELETE denied", "DELETE", "note.txt", http.StatusForbidden},
		{"DELETE succeeded", "DELETE", "note.txt", http.StatusNoContent},
		{"DELETE failed", "DELETE", "note.txt", http.StatusInternalServerError},
		{"DELETE transport failure", "DELETE", "note.txt", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "received"
			share := testReceivedShare("owner.example.test", id, tc.method == "PUT")
			stampGateway(&mockReceivedGateway{shares: []*ocmpb.ReceivedShare{share}})
			cache := ttlcache.NewCache()
			t.Cleanup(func() { _ = cache.Close() })
			d := &driver{ccache: cache}
			calls := 0
			d.webdavTransport = ownerDAVTransport(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					defer r.Body.Close()
				}
				calls++
				if r.Method != tc.method {
					t.Fatalf("method = %s, want %s", r.Method, tc.method)
				}
				if tc.status == 0 {
					return nil, transportErr
				}
				w := httptest.NewRecorder()
				w.WriteHeader(tc.status)
				return w.Result(), nil
			})
			c := d.newWebDAVClient("https://owner.example.test/share", nil)
			if err := cache.Set(id, &cachedClient{client: c, mode: modeLegacy}); err != nil {
				t.Fatal(err)
			}
			ref := &provider.Reference{Path: "/" + id + "/" + tc.path}
			var err error
			if tc.method == "DELETE" {
				err = d.Delete(context.Background(), ref)
			} else {
				err = d.Upload(context.Background(), ref, io.NopCloser(strings.NewReader("replacement")), nil)
			}
			if calls != 1 {
				t.Fatalf("owner requests = %d, want 1", calls)
			}
			switch {
			case tc.status == http.StatusForbidden && tc.method != "MKCOL":
				if _, ok := err.(errtypes.PermissionDenied); !ok {
					t.Fatalf("denied %s returned %T (%v), want errtypes.PermissionDenied", tc.method, err, err)
				}
			case tc.status == http.StatusNoContent:
				if err != nil {
					t.Fatal(err)
				}
			case tc.status == 0:
				if _, denied := err.(errtypes.PermissionDenied); err == nil || denied {
					t.Fatalf("unexpected transport result: %T %v", err, err)
				}
				if tc.method == "PUT" && !errors.Is(err, transportErr) {
					t.Fatalf("transport error lost: %v", err)
				}
			default:
				pe, ok := err.(*fs.PathError)
				if !ok || !gowebdav.IsErrCode(pe, tc.status) {
					t.Fatalf("unexpected %s error: %T %v", tc.method, err, err)
				}
			}
		})
	}
}
