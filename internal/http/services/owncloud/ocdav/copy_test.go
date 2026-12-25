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
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	mockgateway "github.com/cs3org/go-cs3apis/mocks/github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	"github.com/cs3org/reva/v3/pkg/httpclient"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/mock"
	"google.golang.org/grpc"
)

func TestCopyFailsWhenUploadFails(t *testing.T) {
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello"))
	}))
	defer download.Close()
	upload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer upload.Close()

	gw := mockgateway.NewMockGatewayAPIClient(t)
	gw.On("InitiateFileDownload", mock.Anything, mock.Anything).Return(&gateway.InitiateFileDownloadResponse{
		Status:    &rpc.Status{Code: rpc.Code_CODE_OK},
		Protocols: []*gateway.FileDownloadProtocol{{Protocol: "simple", DownloadEndpoint: download.URL}},
	}, nil)
	gw.On("InitiateFileUpload", mock.Anything, mock.Anything).Return(&gateway.InitiateFileUploadResponse{
		Status:    &rpc.Status{Code: rpc.Code_CODE_OK},
		Protocols: []*gateway.FileUploadProtocol{{Protocol: "simple", UploadEndpoint: upload.URL}},
	}, nil)
	s := svc{c: &Config{}, client: httpclient.New()}

	cp := &copy{
		sourceInfo:  &provider.ResourceInfo{Type: provider.ResourceType_RESOURCE_TYPE_FILE, Path: "/src.txt"},
		destination: &provider.Reference{Path: "/dst.txt"},
		depth:       "0",
	}
	r := httptest.NewRequest("COPY", "/dst.txt", nil)
	if err := s.executePathCopy(context.Background(), gw, httptest.NewRecorder(), r, cp); err == nil {
		t.Fatal("expected an error when the upload fails")
	}
}

// A subfolder that cannot be created is reported, and the folders next to it are still copied.
func TestFolderCopyReportsAFolderItCannotCreate(t *testing.T) {
	var created []string
	gw := mockgateway.NewMockGatewayAPIClient(t)
	gw.EXPECT().CreateContainer(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *provider.CreateContainerRequest, _ ...grpc.CallOption) (*provider.CreateContainerResponse, error) {
			if req.GetRef().GetPath() == "/dst/a" {
				return &provider.CreateContainerResponse{Status: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}}, nil
			}
			created = append(created, req.GetRef().GetPath())
			return &provider.CreateContainerResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
		})
	gw.EXPECT().ListContainer(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *provider.ListContainerRequest, _ ...grpc.CallOption) (*provider.ListContainerResponse, error) {
			res := &provider.ListContainerResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}
			if req.GetRef().GetPath() == "/src" {
				res.Infos = []*provider.ResourceInfo{
					{Type: provider.ResourceType_RESOURCE_TYPE_CONTAINER, Path: "/src/a"},
					{Type: provider.ResourceType_RESOURCE_TYPE_CONTAINER, Path: "/src/b"},
				}
			}
			return res, nil
		})
	cp := &copy{
		sourceInfo:  &provider.ResourceInfo{Type: provider.ResourceType_RESOURCE_TYPE_CONTAINER, Path: "/src"},
		destination: &provider.Reference{Path: "/dst"},
		depth:       "infinity",
	}
	w := httptest.NewRecorder()

	err := (&svc{c: &Config{}}).executePathCopy(context.Background(), gw, w, httptest.NewRequest(MethodCopy, "/src", nil), cp)

	if err != nil || w.Code != http.StatusNotFound {
		t.Fatalf("error %v and status %d, want no error and %d", err, w.Code, http.StatusNotFound)
	}
	if len(created) != 2 || created[1] != "/dst/b" {
		t.Fatalf("created %v, want /dst and /dst/b", created)
	}
}

func TestMoveAndCopyReportFailedStat(t *testing.T) {
	tests := []struct {
		name     string
		method   string
		statuses map[string]rpc.Code
	}{
		{
			name:     "move with forbidden destination",
			method:   MethodMove,
			statuses: map[string]rpc.Code{"/src.txt": rpc.Code_CODE_OK, "/dir/dst.txt": rpc.Code_CODE_PERMISSION_DENIED},
		},
		{
			name:     "copy with forbidden destination",
			method:   MethodCopy,
			statuses: map[string]rpc.Code{"/src.txt": rpc.Code_CODE_OK, "/dir/dst.txt": rpc.Code_CODE_PERMISSION_DENIED},
		},
		{
			name:     "copy with forbidden destination parent",
			method:   MethodCopy,
			statuses: map[string]rpc.Code{"/src.txt": rpc.Code_CODE_OK, "/dir/dst.txt": rpc.Code_CODE_NOT_FOUND, "/dir": rpc.Code_CODE_PERMISSION_DENIED},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := mockgateway.NewMockGatewayAPIClient(t)
			gw.EXPECT().Stat(mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, req *provider.StatRequest, _ ...grpc.CallOption) (*provider.StatResponse, error) {
					return &provider.StatResponse{
						Status: &rpc.Status{Code: tt.statuses[req.GetRef().GetPath()]},
						Info:   &provider.ResourceInfo{Path: req.GetRef().GetPath()},
					}, nil
				})
			stampGateway(gw)

			s := &svc{c: &Config{}}
			src := &provider.Reference{Path: "/src.txt"}
			dst := &provider.Reference{Path: "/dir/dst.txt"}
			parent := func() (*provider.Reference, *rpc.Status, error) {
				return &provider.Reference{Path: "/dir"}, &rpc.Status{Code: rpc.Code_CODE_OK}, nil
			}
			r := httptest.NewRequest(tt.method, "/src.txt", nil)
			w := httptest.NewRecorder()
			log := zerolog.Nop()

			if tt.method == MethodMove {
				s.handleMove(r.Context(), w, r, src, dst, parent, log)
			} else {
				s.prepareCopy(r.Context(), w, r, src, dst, parent, &log)
			}

			if w.Code != http.StatusForbidden {
				t.Fatalf("expected status %d, got %d", http.StatusForbidden, w.Code)
			}
		})
	}
}

func TestCopyOntoItselfIsForbidden(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	gw.EXPECT().Stat(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *provider.StatRequest, _ ...grpc.CallOption) (*provider.StatResponse, error) {
			return &provider.StatResponse{
				Status: &rpc.Status{Code: rpc.Code_CODE_OK},
				Info: &provider.ResourceInfo{
					Id:   &provider.ResourceId{StorageId: "storage", OpaqueId: "file"},
					Path: req.GetRef().GetPath(),
				},
			}, nil
		})
	stampGateway(gw)

	s := &svc{c: &Config{}}
	parent := func() (*provider.Reference, *rpc.Status, error) {
		return &provider.Reference{Path: "/eos/user/u/user"}, &rpc.Status{Code: rpc.Code_CODE_OK}, nil
	}
	r := httptest.NewRequest(MethodCopy, "/eos/user/u/user/a.txt", nil)
	w := httptest.NewRecorder()
	log := zerolog.Nop()

	cp := s.prepareCopy(r.Context(), w, r, &provider.Reference{Path: "/eos/user/u/user/a.txt"}, &provider.Reference{Path: "/eos/user/u/user/b.txt"}, parent, &log)

	if cp != nil || w.Code != http.StatusForbidden {
		t.Fatalf("expected status %d and no copy, got %d", http.StatusForbidden, w.Code)
	}
}
