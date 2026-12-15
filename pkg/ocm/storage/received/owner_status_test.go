package ocm

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/ReneKroon/ttlcache/v2"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocmpb "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/internal/grpc/services/storageprovider"
	"github.com/cs3org/reva/v3/internal/http/services/owncloud/ocdav"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/rhttp/datatx/manager/simple"
	"github.com/cs3org/reva/v3/pkg/rhttp/router"
	"github.com/cs3org/reva/v3/pkg/storage"
	"github.com/cs3org/reva/v3/pkg/storage/fs/registry"
	"github.com/studio-b12/gowebdav"
	"google.golang.org/grpc"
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

// mountGateway sends deletes to a real storage provider and uploads to a real data handler.
type mountGateway struct {
	mockReceivedGateway
	storage provider.ProviderAPIServer
	upload  string
}

func (g *mountGateway) Stat(context.Context, *provider.StatRequest, ...grpc.CallOption) (*provider.StatResponse, error) {
	return &provider.StatResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		Info: &provider.ResourceInfo{
			Id:    &provider.ResourceId{StorageId: "ocm", OpaqueId: "note"},
			Type:  provider.ResourceType_RESOURCE_TYPE_FILE,
			Mtime: &types.Timestamp{},
		},
	}, nil
}

func (g *mountGateway) Delete(ctx context.Context, req *provider.DeleteRequest, _ ...grpc.CallOption) (*provider.DeleteResponse, error) {
	return g.storage.Delete(ctx, req)
}

func (g *mountGateway) InitiateFileUpload(context.Context, *provider.InitiateFileUploadRequest, ...grpc.CallOption) (*gateway.InitiateFileUploadResponse, error) {
	return &gateway.InitiateFileUploadResponse{
		Status:    &rpc.Status{Code: rpc.Code_CODE_OK},
		Protocols: []*gateway.FileUploadProtocol{{Protocol: "simple", UploadEndpoint: g.upload}},
	}, nil
}

func TestMountOwnerStatus(t *testing.T) {
	const id = "received"
	for _, tc := range []struct {
		name, method string
		owner, want  int
	}{
		{"PUT denied", http.MethodPut, http.StatusForbidden, http.StatusForbidden},
		{"PUT succeeded", http.MethodPut, http.StatusNoContent, http.StatusNoContent},
		{"PUT failed", http.MethodPut, http.StatusServiceUnavailable, http.StatusInternalServerError},
		{"DELETE denied", http.MethodDelete, http.StatusForbidden, http.StatusForbidden},
		{"DELETE succeeded", http.MethodDelete, http.StatusNoContent, http.StatusNoContent},
		{"DELETE failed", http.MethodDelete, http.StatusServiceUnavailable, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var requests []string
			cache := ttlcache.NewCache()
			t.Cleanup(func() { _ = cache.Close() })
			d := &driver{ccache: cache}
			d.webdavTransport = ownerDAVTransport(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					defer r.Body.Close()
				}
				requests = append(requests, r.Method+" "+r.URL.Path)
				w := httptest.NewRecorder()
				w.WriteHeader(tc.owner)
				return w.Result(), nil
			})
			client := d.newWebDAVClient("https://owner.example.test/share", nil)
			if err := cache.Set(id, &cachedClient{client: client, mode: modeLegacy}); err != nil {
				t.Fatal(err)
			}

			registry.Register("ocm-owner-status", func(context.Context, map[string]any) (storage.FS, error) {
				return d, nil
			})
			t.Cleanup(func() { delete(registry.NewFuncs, "ocm-owner-status") })
			mount, err := storageprovider.New(ctx, map[string]any{"driver": "ocm-owner-status", "mount_path": "/ocm"})
			if err != nil {
				t.Fatal(err)
			}
			tx, err := simple.New(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			data, err := tx.Handler(d)
			if err != nil {
				t.Fatal(err)
			}
			upload := httptest.NewServer(data)
			t.Cleanup(upload.Close)
			stampGateway(&mountGateway{
				mockReceivedGateway: mockReceivedGateway{
					shares: []*ocmpb.ReceivedShare{testReceivedShare("owner.example.test", id, false)},
				},
				storage: mount.(provider.ProviderAPIServer),
				upload:  upload.URL + "/" + id + "/note.txt",
			})

			dav, err := ocdav.New(ctx, map[string]any{"webdav_namespace": "/"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = dav.Close() })
			rt := router.New()
			dav.Routes(rt)
			const body = "replacement"
			r := httptest.NewRequest(tc.method, "/remote.php/webdav/ocm/"+id+"/note.txt", strings.NewReader(body))
			r.Header.Set(ocdav.HeaderContentLength, strconv.Itoa(len(body)))
			w := httptest.NewRecorder()
			rt.ServeHTTP(w, r)

			if w.Code != tc.want {
				t.Errorf("owner check: %s answered %d, want %d", tc.method, w.Code, tc.want)
			}
			if len(requests) != 1 || !strings.HasPrefix(requests[0], tc.method+" ") || !strings.HasSuffix(requests[0], "/note.txt") {
				t.Errorf("owner check: owner requests = %v, want one %s of the file", requests, tc.method)
			}
		})
	}
}
