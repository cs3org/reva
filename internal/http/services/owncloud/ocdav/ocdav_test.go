// Copyright 2018-2024 CERN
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
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gatewayv1beta1 "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userv1beta1 "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	collaborationv1beta1 "github.com/cs3org/go-cs3apis/cs3/sharing/collaboration/v1beta1"
	linkv1beta1 "github.com/cs3org/go-cs3apis/cs3/sharing/link/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	providerv1beta1 "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	mockgateway "github.com/cs3org/go-cs3apis/mocks/github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	"github.com/cs3org/reva/v3/internal/grpc/services/authprovider"
	"github.com/cs3org/reva/v3/pkg/appctx"
	_ "github.com/cs3org/reva/v3/pkg/auth/manager/ocmexchangedtoken"
	_ "github.com/cs3org/reva/v3/pkg/auth/manager/ocmshares"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	ocmshare "github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/rhttp/router"
	"github.com/cs3org/reva/v3/pkg/storage"
	"github.com/cs3org/reva/v3/pkg/storage/utils/localfs"
	"github.com/cs3org/reva/v3/pkg/token/manager/jwt"
	"github.com/cs3org/reva/v3/pkg/utils/resourceid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

/*
The encodePath method as it is implemented currently is terribly inefficient.
As soon as there are a few special characters which need to be escaped the allocation count rises and the time spent too.
Adding more special characters increases the allocations and the time spent can rise up to a few milliseconds.
Granted this is not a lot on it's own but when a user has tens or hundreds of paths which need to be escaped and contain a few special characters
then this method alone will cost a huge amount of time.
*/
func BenchmarkEncodePath(b *testing.B) {
	for b.Loop() {
		_ = encodePath("/some/path/Folder %^*(#1)")
	}
}

func TestWrapResourceID(t *testing.T) {
	expected := "storageid" + "!" + "opaqueid"
	wrapped := resourceid.OwnCloudResourceIDWrap(&providerv1beta1.ResourceId{StorageId: "storageid", OpaqueId: "opaqueid"})

	if wrapped != expected {
		t.Errorf("wrapped id doesn't have the expected format: got %s expected %s", wrapped, expected)
	}
}

func TestDavFilesPropfindResolvesHomeAndPaths(t *testing.T) {
	endpoint := t.Name()
	service, _ := newLocalFSOCDavService(t, endpoint, "/")

	tests := []struct {
		name      string
		target    string
		depth     string
		wantHrefs []string
	}{
		{
			// The bare dav-files root lists the CS3 namespace root plus the
			// injected "home" alias. In this fixture GetHome resolves to the
			// same root, so "home" appears alongside the root entries.
			name:   "root without trailing slash",
			target: "/remote.php/dav/files/user",
			depth:  "1",
			wantHrefs: []string{
				"/remote.php/dav/files/user/",
				"/remote.php/dav/files/user/Documents/",
				"/remote.php/dav/files/user/MyShares/",
				"/remote.php/dav/files/user/root.txt",
				"/remote.php/dav/files/user/home/",
			},
		},
		{
			name:   "root with trailing slash",
			target: "/remote.php/dav/files/user/",
			depth:  "1",
			wantHrefs: []string{
				"/remote.php/dav/files/user/",
				"/remote.php/dav/files/user/Documents/",
				"/remote.php/dav/files/user/MyShares/",
				"/remote.php/dav/files/user/root.txt",
				"/remote.php/dav/files/user/home/",
			},
		},
		{
			name:   "nested path depth zero",
			target: "/remote.php/dav/files/user/Documents",
			depth:  "0",
			wantHrefs: []string{
				"/remote.php/dav/files/user/Documents/",
			},
		},
		{
			name:   "nested path depth one",
			target: "/remote.php/dav/files/user/Documents",
			depth:  "1",
			wantHrefs: []string{
				"/remote.php/dav/files/user/Documents/",
				"/remote.php/dav/files/user/Documents/report.txt",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := newDavPropfindRequest(tt.target, tt.depth)
			response := httptest.NewRecorder()

			davRouter(t, service).ServeHTTP(response, request)

			if response.Code != http.StatusMultiStatus {
				t.Fatalf("expected status %d, got %d: %s", http.StatusMultiStatus, response.Code, response.Body.String())
			}
			assertHrefs(t, response.Body.Bytes(), tt.wantHrefs)
		})
	}
}

func TestDavFilesMoveResolvesHomeInDestination(t *testing.T) {
	tests := []struct {
		name        string
		destination string
		wantPath    string
	}{
		{
			name:        "rename inside home",
			destination: "https://example.org/remote.php/dav/files/user/home/renamed.txt",
			wantPath:    "/Documents/renamed.txt",
		},
		{
			name:        "move out of home",
			destination: "https://example.org/remote.php/dav/files/user/moved.txt",
			wantPath:    "/moved.txt",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, fs := newLocalFSOCDavService(t, t.Name(), "/Documents")

			request := httptest.NewRequest(MethodMove, "/remote.php/dav/files/user/home/report.txt", nil)
			request.Header.Set(HeaderDestination, tt.destination)
			request = request.WithContext(appctx.ContextSetUser(request.Context(), testDavUser()))
			response := httptest.NewRecorder()

			davRouter(t, service).ServeHTTP(response, request)

			if response.Code != http.StatusCreated {
				t.Fatalf("expected status %d, got %d: %s", http.StatusCreated, response.Code, response.Body.String())
			}
			ctx := appctx.ContextSetUser(context.Background(), testDavUser())
			if _, err := fs.GetMD(ctx, &providerv1beta1.Reference{Path: tt.wantPath}, nil); err != nil {
				t.Fatalf("expected %s to exist after the move: %v", tt.wantPath, err)
			}
			if _, err := fs.GetMD(ctx, &providerv1beta1.Reference{Path: "/Documents/report.txt"}, nil); err == nil {
				t.Fatalf("expected the source to be gone after the move")
			}
		})
	}
}

func TestDavFilesMoveOntoItselfIsForbidden(t *testing.T) {
	tests := []struct {
		name        string
		destination string
	}{
		{
			name:        "through home",
			destination: "https://example.org/remote.php/dav/files/user/home/report.txt",
		},
		{
			name:        "through the full path",
			destination: "https://example.org/remote.php/dav/files/user/Documents/report.txt",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, fs := newLocalFSOCDavService(t, t.Name(), "/Documents")

			request := httptest.NewRequest(MethodMove, "/remote.php/dav/files/user/home/report.txt", nil)
			request.Header.Set(HeaderDestination, tt.destination)
			request = request.WithContext(appctx.ContextSetUser(request.Context(), testDavUser()))
			response := httptest.NewRecorder()

			davRouter(t, service).ServeHTTP(response, request)

			if response.Code != http.StatusForbidden {
				t.Fatalf("expected status %d, got %d: %s", http.StatusForbidden, response.Code, response.Body.String())
			}
			ctx := appctx.ContextSetUser(context.Background(), testDavUser())
			if _, err := fs.GetMD(ctx, &providerv1beta1.Reference{Path: "/Documents/report.txt"}, nil); err != nil {
				t.Fatalf("expected the file to still exist: %v", err)
			}
		})
	}
}

func TestDavFilesMoveAndCopyIntoOrOntoParentIsConflict(t *testing.T) {
	tests := []struct {
		name        string
		method      string
		target      string
		destination string
		source      string
		notCreated  string
	}{
		{
			name:        "move folder into itself",
			method:      MethodMove,
			target:      "/remote.php/dav/files/user/home",
			destination: "https://example.org/remote.php/dav/files/user/home/sub",
			source:      "/Documents/report.txt",
			notCreated:  "/Documents/sub",
		},
		{
			name:        "copy folder into itself",
			method:      MethodCopy,
			target:      "/remote.php/dav/files/user/home",
			destination: "https://example.org/remote.php/dav/files/user/home/sub",
			source:      "/Documents/report.txt",
			notCreated:  "/Documents/sub",
		},
		{
			name:        "copy folder into a child whose name starts with two dots",
			method:      MethodCopy,
			target:      "/remote.php/dav/files/user/home",
			destination: "https://example.org/remote.php/dav/files/user/home/..new",
			source:      "/Documents/report.txt",
			notCreated:  "/Documents/..new",
		},
		{
			name:        "move file onto its parent",
			method:      MethodMove,
			target:      "/remote.php/dav/files/user/home/report.txt",
			destination: "https://example.org/remote.php/dav/files/user/Documents",
			source:      "/Documents/report.txt",
		},
		{
			name:        "copy file onto its parent",
			method:      MethodCopy,
			target:      "/remote.php/dav/files/user/home/report.txt",
			destination: "https://example.org/remote.php/dav/files/user/Documents",
			source:      "/Documents/report.txt",
		},
		{
			name:        "move file in a folder whose name starts with two dots onto a parent",
			method:      MethodMove,
			target:      "/remote.php/dav/files/user/home/..backup/file.txt",
			destination: "https://example.org/remote.php/dav/files/user/Documents",
			source:      "/Documents/..backup/file.txt",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, fs := newLocalFSOCDavService(t, t.Name(), "/Documents")
			ctx := appctx.ContextSetUser(context.Background(), testDavUser())
			if err := fs.CreateDir(ctx, &providerv1beta1.Reference{Path: "/Documents/..backup"}); err != nil {
				t.Fatalf("failed to create fixture folder: %v", err)
			}
			if err := fs.TouchFile(ctx, &providerv1beta1.Reference{Path: "/Documents/..backup/file.txt"}); err != nil {
				t.Fatalf("failed to create fixture file: %v", err)
			}

			request := httptest.NewRequest(tt.method, tt.target, nil)
			request.Header.Set(HeaderDestination, tt.destination)
			request = request.WithContext(appctx.ContextSetUser(request.Context(), testDavUser()))
			response := httptest.NewRecorder()

			davRouter(t, service).ServeHTTP(response, request)

			if response.Code != http.StatusConflict {
				t.Fatalf("expected status %d, got %d: %s", http.StatusConflict, response.Code, response.Body.String())
			}
			if _, err := fs.GetMD(ctx, &providerv1beta1.Reference{Path: tt.source}, nil); err != nil {
				t.Fatalf("expected the source to still exist: %v", err)
			}
			if tt.notCreated != "" {
				if _, err := fs.GetMD(ctx, &providerv1beta1.Reference{Path: tt.notCreated}, nil); err == nil {
					t.Fatalf("expected %s to not be created", tt.notCreated)
				}
			}
		})
	}
}

func TestProppatchOCMHrefKeepsDavPrefix(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	gw.EXPECT().Stat(mock.Anything, mock.Anything).Return(&providerv1beta1.StatResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		Info:   &providerv1beta1.ResourceInfo{Type: providerv1beta1.ResourceType_RESOURCE_TYPE_FILE, Path: "/ocm/share-123/file.txt"},
	}, nil)
	gw.EXPECT().SetArbitraryMetadata(mock.Anything, mock.Anything).Return(&providerv1beta1.SetArbitraryMetadataResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
	}, nil)
	stampGateway(gw)

	body := bytes.NewBufferString(`<d:propertyupdate xmlns:d="DAV:" xmlns:x="urn:x"><d:set><d:prop><x:foo>1</x:foo></d:prop></d:set></d:propertyupdate>`)
	request := httptest.NewRequest(MethodProppatch, "/share-123/file.txt", body)
	ctx := context.WithValue(request.Context(), ctxOCM, true)
	ctx = context.WithValue(ctx, ctxKeyBaseURI, "/remote.php/dav/ocm")
	ctx = context.WithValue(ctx, ctxKeyIncomingURL, "/share-123/file.txt")
	request = request.WithContext(appctx.ContextSetUser(ctx, testDavUser()))
	response := httptest.NewRecorder()

	(&svc{c: &Config{}}).handlePathProppatch(response, request, "/ocm")

	assertHrefs(t, response.Body.Bytes(), []string{"/remote.php/dav/ocm/share-123/file.txt"})
}

func TestDavFilesProppatchHrefIsRequestURL(t *testing.T) {
	tests := []struct {
		name     string
		target   string
		wantHref string
	}{
		{
			name:     "file in home",
			target:   "/remote.php/dav/files/user/home/report.txt",
			wantHref: "/remote.php/dav/files/user/home/report.txt",
		},
		{
			name:     "folder outside home",
			target:   "/remote.php/dav/files/user/Documents",
			wantHref: "/remote.php/dav/files/user/Documents/",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, _ := newLocalFSOCDavService(t, t.Name(), "/Documents")

			body := bytes.NewBufferString(`<d:propertyupdate xmlns:d="DAV:" xmlns:x="urn:x"><d:set><d:prop><x:foo>1</x:foo></d:prop></d:set></d:propertyupdate>`)
			request := httptest.NewRequest(MethodProppatch, tt.target, body)
			request = request.WithContext(appctx.ContextSetUser(request.Context(), testDavUser()))
			response := httptest.NewRecorder()

			davRouter(t, service).ServeHTTP(response, request)

			assertHrefs(t, response.Body.Bytes(), []string{tt.wantHref})
		})
	}
}

func TestDavTrashbinRestoreResolvesHomeInDestination(t *testing.T) {
	service, fs := newLocalFSOCDavService(t, t.Name(), "/Documents")

	ctx := appctx.ContextSetUser(context.Background(), testDavUser())
	if err := fs.Delete(ctx, &providerv1beta1.Reference{Path: "/Documents/report.txt"}); err != nil {
		t.Fatalf("failed to delete fixture file: %v", err)
	}
	items, err := fs.ListRecycle(ctx, "/Documents", "", "", nil, nil)
	if err != nil || len(items) != 1 {
		t.Fatalf("expected one item in the trash bin, got %d: %v", len(items), err)
	}

	request := httptest.NewRequest(MethodMove, "/remote.php/dav/trash-bin/user/"+items[0].Key, nil)
	request.Header.Set(HeaderDestination, "https://example.org/remote.php/dav/files/user/home/restored.txt")
	request = request.WithContext(appctx.ContextSetUser(request.Context(), testDavUser()))
	response := httptest.NewRecorder()

	davRouter(t, service).ServeHTTP(response, request)

	if response.Code != http.StatusCreated {
		t.Fatalf("expected status %d, got %d: %s", http.StatusCreated, response.Code, response.Body.String())
	}
	if _, err := fs.GetMD(ctx, &providerv1beta1.Reference{Path: "/Documents/restored.txt"}, nil); err != nil {
		t.Fatalf("expected /Documents/restored.txt to exist after the restore: %v", err)
	}
}

// davRouter returns the service's declared routes, which is how a request
// reaches it in a running server.
func davRouter(t *testing.T, s *svc) http.Handler {
	t.Helper()
	r := router.New()
	s.Routes(r.Service("ocdav"))
	return r
}

func newDavPropfindRequest(target, depth string) *http.Request {
	body := bytes.NewBufferString(`<d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns"><d:prop><oc:fileid /></d:prop></d:propfind>`)
	request := httptest.NewRequest(MethodPropfind, target, body)
	request.Header.Set(HeaderDepth, depth)
	ctx := context.WithValue(request.Context(), ctxKeyBaseURI, "/remote.php/dav")
	ctx = appctx.ContextSetUser(ctx, &userv1beta1.User{
		Id:       &userv1beta1.UserId{OpaqueId: "user", Idp: "test"},
		Username: "user",
	})
	return request.WithContext(ctx)
}

func newLocalFSOCDavService(t *testing.T, endpoint, home string) (*svc, storage.FS) {
	t.Helper()

	ctx := appctx.ContextSetUser(context.Background(), testDavUser())
	fs, err := localfs.NewLocalFS(&localfs.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("failed to create localfs: %v", err)
	}
	t.Cleanup(func() {
		if err := fs.Shutdown(context.Background()); err != nil {
			t.Fatalf("failed to shut down localfs: %v", err)
		}
	})

	if err := fs.CreateHome(ctx); err != nil {
		t.Fatalf("failed to create localfs home: %v", err)
	}
	if err := fs.CreateDir(ctx, &providerv1beta1.Reference{Path: "/Documents"}); err != nil {
		t.Fatalf("failed to create fixture folder: %v", err)
	}
	if err := fs.TouchFile(ctx, &providerv1beta1.Reference{Path: "/Documents/report.txt"}); err != nil {
		t.Fatalf("failed to create fixture nested file: %v", err)
	}
	if err := fs.TouchFile(ctx, &providerv1beta1.Reference{Path: "/root.txt"}); err != nil {
		t.Fatalf("failed to create fixture root file: %v", err)
	}

	gatewayClient := newLocalFSGatewayClient(t, fs, home)
	stampGateway(gatewayClient)

	handler := &DavHandler{}
	if err := handler.init(&Config{
		GatewaySvc: endpoint,
	}); err != nil {
		t.Fatalf("failed to init DAV handler: %v", err)
	}
	return &svc{
		c:          &Config{GatewaySvc: endpoint},
		davHandler: handler,
	}, fs
}

func testDavUser() *userv1beta1.User {
	return &userv1beta1.User{
		Id:       &userv1beta1.UserId{OpaqueId: "user", Idp: "test"},
		Username: "user",
	}
}

func newLocalFSGatewayClient(t *testing.T, fs storage.FS, home string) *mockgateway.MockGatewayAPIClient {
	t.Helper()

	gatewayClient := mockgateway.NewMockGatewayAPIClient(t)
	gatewayClient.EXPECT().GetHome(mock.Anything, mock.Anything).RunAndReturn(
		func(context.Context, *providerv1beta1.GetHomeRequest, ...grpc.CallOption) (*providerv1beta1.GetHomeResponse, error) {
			return &providerv1beta1.GetHomeResponse{
				Status: &rpc.Status{Code: rpc.Code_CODE_OK},
				Path:   home,
			}, nil
		}).Maybe()
	gatewayClient.EXPECT().Stat(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, req *providerv1beta1.StatRequest, _ ...grpc.CallOption) (*providerv1beta1.StatResponse, error) {
			info, err := fs.GetMD(ctx, req.GetRef(), req.ArbitraryMetadataKeys)
			if err != nil {
				return &providerv1beta1.StatResponse{Status: statusFromLocalFSError(err)}, nil
			}
			return &providerv1beta1.StatResponse{
				Status: &rpc.Status{Code: rpc.Code_CODE_OK},
				Info:   info,
			}, nil
		})
	gatewayClient.EXPECT().ListContainer(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, req *providerv1beta1.ListContainerRequest, _ ...grpc.CallOption) (*providerv1beta1.ListContainerResponse, error) {
			infos, err := fs.ListFolder(ctx, req.GetRef(), req.ArbitraryMetadataKeys)
			if err != nil {
				return &providerv1beta1.ListContainerResponse{Status: statusFromLocalFSError(err)}, nil
			}
			return &providerv1beta1.ListContainerResponse{
				Status: &rpc.Status{Code: rpc.Code_CODE_OK},
				Infos:  infos,
			}, nil
		}).Maybe()
	gatewayClient.EXPECT().Move(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, req *providerv1beta1.MoveRequest, _ ...grpc.CallOption) (*providerv1beta1.MoveResponse, error) {
			if err := fs.Move(ctx, req.GetSource(), req.GetDestination()); err != nil {
				return &providerv1beta1.MoveResponse{Status: statusFromLocalFSError(err)}, nil
			}
			return &providerv1beta1.MoveResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
		}).Maybe()
	gatewayClient.EXPECT().SetArbitraryMetadata(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, req *providerv1beta1.SetArbitraryMetadataRequest, _ ...grpc.CallOption) (*providerv1beta1.SetArbitraryMetadataResponse, error) {
			if err := fs.SetArbitraryMetadata(ctx, req.GetRef(), req.GetArbitraryMetadata()); err != nil {
				return &providerv1beta1.SetArbitraryMetadataResponse{Status: statusFromLocalFSError(err)}, nil
			}
			return &providerv1beta1.SetArbitraryMetadataResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
		}).Maybe()
	gatewayClient.EXPECT().RestoreRecycleItem(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, req *providerv1beta1.RestoreRecycleItemRequest, _ ...grpc.CallOption) (*providerv1beta1.RestoreRecycleItemResponse, error) {
			key, itemPath := router.ShiftPath(req.GetKey())
			if err := fs.RestoreRecycleItem(ctx, req.GetRef().GetPath(), key, itemPath, req.GetRestoreRef()); err != nil {
				return &providerv1beta1.RestoreRecycleItemResponse{Status: statusFromLocalFSError(err)}, nil
			}
			return &providerv1beta1.RestoreRecycleItemResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
		}).Maybe()
	mockEmptyShareLookups(gatewayClient)
	return gatewayClient
}

func statusFromLocalFSError(err error) *rpc.Status {
	switch err.(type) {
	case errtypes.IsNotFound:
		return &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND, Message: err.Error()}
	case errtypes.PermissionDenied:
		return &rpc.Status{Code: rpc.Code_CODE_PERMISSION_DENIED, Message: err.Error()}
	default:
		return &rpc.Status{Code: rpc.Code_CODE_INTERNAL, Message: err.Error()}
	}
}

func assertHrefs(t *testing.T, body []byte, want []string) {
	t.Helper()

	var multistatus struct {
		Responses []struct {
			Href string `xml:"DAV: href"`
		} `xml:"DAV: response"`
	}
	if err := xml.Unmarshal(body, &multistatus); err != nil {
		t.Fatalf("failed to parse PROPFIND response: %v\n%s", err, body)
	}

	got := make([]string, 0, len(multistatus.Responses))
	for _, response := range multistatus.Responses {
		got = append(got, response.Href)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("unexpected hrefs\nwant: %v\n got: %v\nbody: %s", want, got, body)
	}
}

func mockEmptyShareLookups(gatewayClient *mockgateway.MockGatewayAPIClient) {
	gatewayClient.On("ListPublicShares", mock.Anything, mock.Anything).Return(&linkv1beta1.ListPublicSharesResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
	}, nil).Maybe()
	gatewayClient.On("ListShares", mock.Anything, mock.Anything).Return(&collaborationv1beta1.ListSharesResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
	}, nil).Maybe()
}

func TestPublicFilesSignatureAuthTakesPrecedenceOverBasicAuth(t *testing.T) {
	token := "public-token"
	signature := "signed-value"
	expiration := "2026-06-29T18:48:01+02:00"
	request := httptest.NewRequest(http.MethodGet, "https://example.org/remote.php/dav/public-files/public-token/file.txt?oc-signature=signed-value&expiration=2026-06-29T18%3A48%3A01%2B02%3A00", nil)
	request.SetBasicAuth(token, "wrong-password")

	gatewayClient := mockgateway.NewMockGatewayAPIClient(t)
	gatewayClient.On("Authenticate", mock.Anything, mock.MatchedBy(func(req *gatewayv1beta1.AuthenticateRequest) bool {
		return req.Type == "publicshares" &&
			req.ClientId == token &&
			req.ClientSecret == "signature|"+signature+"|"+expiration
	})).Return(&gatewayv1beta1.AuthenticateResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
	}, nil).Once()

	res, hasBasicAuthHeader, unauthorized, err := authenticatePublicFilesRequest(context.Background(), request, gatewayClient, token)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if unauthorized {
		t.Fatal("expected signed GET request to be authorized for authentication")
	}
	if !hasBasicAuthHeader {
		t.Fatal("expected request to report the present Basic auth header")
	}
	if res.GetStatus().GetCode() != rpc.Code_CODE_OK {
		t.Fatalf("expected OK status, got %v", res.GetStatus().GetCode())
	}
}

func TestPublicFilesBasicAuthIsUsedWithoutSignature(t *testing.T) {
	token := "public-token"
	password := "public-password"
	request := httptest.NewRequest(http.MethodGet, "https://example.org/remote.php/dav/public-files/public-token/file.txt", nil)
	request.SetBasicAuth(token, password)

	gatewayClient := mockgateway.NewMockGatewayAPIClient(t)
	gatewayClient.On("Authenticate", mock.Anything, mock.MatchedBy(func(req *gatewayv1beta1.AuthenticateRequest) bool {
		return req.Type == "publicshares" &&
			req.ClientId == token &&
			req.ClientSecret == "password|"+password
	})).Return(&gatewayv1beta1.AuthenticateResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
	}, nil).Once()

	_, hasBasicAuthHeader, unauthorized, err := authenticatePublicFilesRequest(context.Background(), request, gatewayClient, token)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if unauthorized {
		t.Fatal("expected Basic auth request to be authorized for authentication")
	}
	if !hasBasicAuthHeader {
		t.Fatal("expected request to report the present Basic auth header")
	}
}

func TestPublicFilesSignatureAuthRejectsNonGet(t *testing.T) {
	request := httptest.NewRequest(http.MethodDelete, "https://example.org/remote.php/dav/public-files/public-token/file.txt?oc-signature=signed-value&expiration=2026-06-29T18%3A48%3A01%2B02%3A00", nil)

	gatewayClient := mockgateway.NewMockGatewayAPIClient(t)
	res, _, unauthorized, err := authenticatePublicFilesRequest(context.Background(), request, gatewayClient, "public-token")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !unauthorized {
		t.Fatal("expected signed non-GET request to be unauthorized")
	}
	if res != nil {
		t.Fatalf("expected no authentication response, got %v", res)
	}
}

func TestExtractDestination(t *testing.T) {
	expected := "/dst"
	request := httptest.NewRequest(http.MethodGet, "https://example.org/remote.php/dav/src", nil)
	request.Header.Set(HeaderDestination, "https://example.org/remote.php/dav/dst")

	ctx := context.WithValue(context.Background(), ctxKeyBaseURI, "/remote.php/dav")
	destination, err := extractDestination(request.WithContext(ctx), "")
	if err != nil {
		t.Errorf("Expected err to be nil got %s", err)
	}

	if destination != expected {
		t.Errorf("Extracted destination is not expected, got %s want %s", destination, expected)
	}
}

func TestExtractDestinationWithoutHeader(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "https://example.org/remote.php/dav/src", nil)

	_, err := extractDestination(request, "")
	if err == nil {
		t.Errorf("Expected err to be nil got %s", err)
	}

	if !errors.Is(err, errInvalidValue) {
		t.Errorf("Expected error invalid value, got %s", err)
	}
}

func TestExtractDestinationWithInvalidDestination(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "https://example.org/remote.php/dav/src", nil)
	request.Header.Set(HeaderDestination, "://example.org/remote.php/dav/dst")
	_, err := extractDestination(request, "")
	if err == nil {
		t.Errorf("Expected err to be nil got %s", err)
	}

	if !errors.Is(err, errInvalidValue) {
		t.Errorf("Expected error invalid value, got %s", err)
	}
}

func TestNameNotEmptyRule(t *testing.T) {
	tests := map[string]bool{
		"":      false,
		" ":     false,
		"\n":    false,
		"name":  true,
		"empty": true,
	}

	rule := nameNotEmpty{}
	for name, expected := range tests {
		actual := rule.Test(name)
		if actual != expected {
			t.Errorf("For name %s the rule returned %t expected %t", name, actual, expected)
		}
	}
}

func TestNameDoesNotContainRule(t *testing.T) {
	tests := []struct {
		excludedChars string
		tests         map[string]bool
	}{
		{
			"a",
			map[string]bool{
				"foo": true,
				"bar": false,
			},
		},
		{
			"ab",
			map[string]bool{
				"foo": true,
				"bar": false,
				"car": false,
				"bor": false,
			},
		},
	}

	for _, tt := range tests {
		rule := nameDoesNotContain{chars: tt.excludedChars}
		for name, expected := range tt.tests {
			actual := rule.Test(name)
			if actual != expected {
				t.Errorf("For name %s the rule returned %t expected %t", name, actual, expected)
			}
		}
	}
}

func TestIsJWT(t *testing.T) {
	tests := []struct {
		name  string
		token string
		want  bool
	}{
		{
			name:  "valid three-segment base64url JWT",
			token: "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1In0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c",
			want:  true,
		},
		{
			name:  "UUID legacy secret",
			token: "a3f8c2d1-4b67-11ee-be56-0242ac120002",
			want:  false,
		},
		{
			name:  "two dots but invalid base64url segment",
			token: "abc.!invalid!.xyz",
			want:  false,
		},
		{
			name:  "only two segments",
			token: "abc.def",
			want:  false,
		},
		{
			name:  "empty middle segment",
			token: "abc..def",
			want:  false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isJWT(tt.token)
			if got != tt.want {
				t.Errorf("isJWT(%q) = %v, want %v", tt.token, got, tt.want)
			}
		})
	}
}

func TestOCMInternalPathLegacyUsesToken(t *testing.T) {
	got, updateIncomingURL := ocmInternalPath("ocmshares", "legacy-token", "share-123", "sub/file.txt")
	if got != "/legacy-token/sub/file.txt" {
		t.Fatalf("ocmInternalPath() = %q, want %q", got, "/legacy-token/sub/file.txt")
	}
	if updateIncomingURL {
		t.Fatal("legacy path should not request ctxKeyIncomingURL update")
	}
}

func TestOCMInternalPathExchangedTokenUsesShareID(t *testing.T) {
	got, updateIncomingURL := ocmInternalPath("ocmexchangedtoken", "jwt-token", "share-123", "sub/file.txt")
	if got != "/share-123/sub/file.txt" {
		t.Fatalf("ocmInternalPath() = %q, want %q", got, "/share-123/sub/file.txt")
	}
	if !updateIncomingURL {
		t.Fatal("exchanged-token path should request ctxKeyIncomingURL update")
	}
}

type ocmAuthGateway struct {
	gatewayv1beta1.GatewayAPIClient
	status *rpc.Status
	err    error
}

func (g *ocmAuthGateway) Authenticate(context.Context, *gatewayv1beta1.AuthenticateRequest, ...grpc.CallOption) (*gatewayv1beta1.AuthenticateResponse, error) {
	return &gatewayv1beta1.AuthenticateResponse{Status: g.status}, g.err
}

func TestOCMWebappShare(t *testing.T) {
	cfg := map[string]any{"secret": "dav-test-key"}
	signer, err := jwt.New(cfg)
	require.NoError(t, err)
	user := &userv1beta1.User{Id: &userv1beta1.UserId{
		OpaqueId: "guest", Idp: "remote.example", Type: userv1beta1.UserType_USER_TYPE_FEDERATED,
	}}
	share := &ocm.Share{
		Id:         &ocm.ShareId{OpaqueId: "share-one"},
		ResourceId: &providerv1beta1.ResourceId{StorageId: "stor", OpaqueId: "res"},
		Creator:    &userv1beta1.UserId{OpaqueId: "owner", Idp: "local.example"},
		Grantee: &providerv1beta1.Grantee{
			Type: providerv1beta1.GranteeType_GRANTEE_TYPE_USER, Id: &providerv1beta1.Grantee_UserId{UserId: user.Id},
		},
		AccessMethods: []*ocm.AccessMethod{ocmshare.NewWebappAccessMethod(permissions.NewEditorRole().CS3ResourcePermissions(), nil)},
	}
	scopes, err := scope.AddCodeFlowOCMShareScope(ocmshare.ForMethod(share, ocmshare.WebDAV), authpb.Role_ROLE_INVALID, nil)
	require.NoError(t, err)
	bearer, err := signer.MintToken(t.Context(), user, scopes)
	require.NoError(t, err)
	handler := davRouter(t, &svc{c: &Config{}})
	for authType, token := range map[string]string{"ocmexchangedtoken": bearer, "ocmshares": "legacy"} {
		t.Run(authType, func(t *testing.T) {
			srv, err := authprovider.New(t.Context(), map[string]any{
				"auth_manager": authType,
				"auth_managers": map[string]map[string]any{"ocmexchangedtoken": {
					"token_managers": map[string]map[string]any{"jwt": cfg},
				}},
			})
			require.NoError(t, err)
			gw := mockgateway.NewMockGatewayAPIClient(t)
			stampGateway(gw)
			ok := &rpc.Status{Code: rpc.Code_CODE_OK}
			if authType == "ocmexchangedtoken" {
				gw.EXPECT().GetOCMShare(mock.Anything, mock.Anything).Return(&ocm.GetOCMShareResponse{Status: ok, Share: share}, nil).Times(3)
			} else {
				gw.EXPECT().GetOCMShareByToken(mock.Anything, mock.Anything).Return(&ocm.GetOCMShareByTokenResponse{Status: ok, Share: share}, nil).Times(3)
			}
			gw.EXPECT().Authenticate(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, req *gatewayv1beta1.AuthenticateRequest, _ ...grpc.CallOption) (*gatewayv1beta1.AuthenticateResponse, error) {
				require.Equal(t, authType, req.Type)
				require.Equal(t, "share-one", req.ClientId)
				res, err := srv.(authpb.ProviderAPIServer).Authenticate(ctx, &authpb.AuthenticateRequest{ClientId: req.ClientId, ClientSecret: req.ClientSecret})
				require.NoError(t, err)
				require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, res.GetStatus().GetCode())
				return &gatewayv1beta1.AuthenticateResponse{Status: res.Status}, nil
			}).Times(3)
			for _, method := range []string{MethodPropfind, http.MethodGet, http.MethodPut} {
				r := httptest.NewRequest(method, "/dav/ocm/share-one/file", nil)
				r.Header.Set("Authorization", "Bearer "+token)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, r)
				require.Equal(t, http.StatusUnauthorized, rec.Code, "method %s", method)
			}
		})
	}
}

func TestOCMBearerAuthentication(t *testing.T) {
	for name, tc := range map[string]struct {
		header string
		code   rpc.Code
		err    error
		want   int
	}{
		"refused":         {"Bearer aaa.bbb.secret", rpc.Code_CODE_PERMISSION_DENIED, nil, http.StatusUnauthorized},
		"unauthenticated": {"Bearer aaa.bbb.secret", rpc.Code_CODE_UNAUTHENTICATED, nil, http.StatusUnauthorized},
		"not found":       {"Bearer aaa.bbb.secret", rpc.Code_CODE_NOT_FOUND, nil, http.StatusUnauthorized},
		"server fault":    {"Bearer aaa.bbb.secret", rpc.Code_CODE_INTERNAL, nil, http.StatusInternalServerError},
		"direct bearer":   {"Bearer direct-secret", rpc.Code_CODE_PERMISSION_DENIED, nil, http.StatusUnauthorized},
		"basic":           {"Basic", rpc.Code_CODE_UNAUTHENTICATED, nil, http.StatusUnauthorized},
		"transport":       {"Bearer direct-secret", 0, errors.New("checking direct-secret failed"), http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			status := &rpc.Status{Code: tc.code, Message: "refused aaa.bbb.secret", Trace: "trace-one"}
			stampGateway(&ocmAuthGateway{status: status, err: tc.err})
			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			r := httptest.NewRequest(http.MethodGet, "/dav/ocm/share-one/file", nil)
			r = r.WithContext(appctx.WithLogger(r.Context(), &logger))
			mode, share := "bearer", "share-one"
			if tc.header == "Basic" {
				r.SetBasicAuth("basic-secret", "unused")
				mode, share = "legacy", ""
			} else {
				r.Header.Set("Authorization", tc.header)
			}
			w := httptest.NewRecorder()

			if _, _, ok := (&svc{}).ocm("/dav/ocm")(w, r); ok || w.Code != tc.want {
				t.Errorf("status check: got %d (continued %t), want %d", w.Code, ok, tc.want)
			}
			line := logs.String()
			if strings.Contains(line, "secret") || strings.Contains(line, r.Header.Get("Authorization")) {
				t.Fatal("refusal log contains a credential")
			}
			if !strings.Contains(line, `"mode":"`+mode+`"`) {
				t.Error("missing authentication mode")
			}
			if tc.err != nil {
				if !strings.Contains(line, `"error":"checking *** failed"`) {
					t.Error("missing transport error")
				}
				return
			}
			if !strings.Contains(line, `"token":"***"`) || !strings.Contains(line, `"ocmshare":"`+share+`"`) ||
				!strings.Contains(line, `"remote":"`+r.RemoteAddr+`"`) {
				t.Error("missing masked token, share or remote address")
			}
			if tc.code == rpc.Code_CODE_INTERNAL && (!strings.Contains(line, `"status":`) ||
				!strings.Contains(line, "refused ***") || !strings.Contains(line, "trace-one") || status.Message != "refused aaa.bbb.secret") {
				t.Error("missing status details or modified gateway response")
			}
		})
	}
}

func TestOCMUnauthenticatedHeaders(t *testing.T) {
	stampGateway(&ocmAuthGateway{})
	for _, scheme := range []string{"missing", "unsupported"} {
		t.Run(scheme, func(t *testing.T) {
			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			r := httptest.NewRequestWithContext(appctx.WithLogger(t.Context(), &logger), http.MethodGet, "/dav/ocm/share-one/file", nil)
			r.Header = http.Header{
				"Signature": {"signature-one"}, "Signature-Input": {"input-one"},
				"Content-Digest": {"digest-one"}, "X-Other": {"one", "two"},
			}
			want := r.Header.Clone()
			r.Header["Destination"] = []string{"https://push-secret@dest.example:8443/path%20one?keep=1", "https://dest.example/a@b"}
			want["Destination"] = []string{"https://***@dest.example:8443/path%20one?keep=1", "https://dest.example/a@b"}
			r.Header["sOuRcE"] = []string{"https://user-secret:p%40ss-secret@src.example/file", "//next-secret@peer.example/file"}
			want["sOuRcE"] = []string{"https://***@src.example/file", "//***@peer.example/file"}
			for _, key := range []string{
				"Authorization", "Proxy-Authorization", "Cookie", "x-access-token",
				"X-Auth-Token", "OCM-Token", "Public-Token", "X-Reva-Transfer", HeaderTransferAuth,
			} {
				if key == "Authorization" && scheme == "missing" {
					continue
				}
				r.Header[key] = []string{"Digest first-secret", "second-secret"}
				want[key] = []string{"***", "***"}
			}
			before := r.Header.Clone()
			w := httptest.NewRecorder()
			if _, _, ok := (&svc{}).ocm("/dav/ocm")(w, r); ok || w.Code != http.StatusUnauthorized {
				t.Fatalf("got status %d (continued %t), want 401", w.Code, ok)
			}
			if strings.Contains(logs.String(), "secret") {
				t.Fatal("refusal log contains a credential header value")
			}
			var entry struct {
				URL     string
				Headers http.Header
			}
			if err := json.Unmarshal(logs.Bytes(), &entry); err != nil {
				t.Fatal(err)
			}
			if entry.URL != r.URL.Path || !reflect.DeepEqual(entry.Headers, want) || !reflect.DeepEqual(r.Header, before) {
				t.Error("incorrect path, masked headers or original request headers")
			}
		})
	}
}
