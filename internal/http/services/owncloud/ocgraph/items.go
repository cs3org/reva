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

// This package implements the APIs defined in https://owncloud.dev/apis/http/graph/

package ocgraph

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"strings"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	rpcv1beta1 "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/spaces"
	"github.com/pkg/errors"
)

// storageSpaceByID looks a single storage space up by its (encoded) id. Backend
// failures are reported as an RPC status so the caller can map them to HTTP
// instead of turning every one of them into a bad request.
func (s *svc) storageSpaceByID(ctx context.Context, gw gateway.GatewayAPIClient, spaceID string) (*provider.StorageSpace, *rpcv1beta1.Status) {
	listRes, err := gw.ListStorageSpaces(ctx, &provider.ListStorageSpacesRequest{
		Filters: []*provider.ListStorageSpacesRequest_Filter{
			{
				Type: provider.ListStorageSpacesRequest_Filter_TYPE_ID,
				Term: &provider.ListStorageSpacesRequest_Filter_Id{
					Id: &provider.StorageSpaceId{OpaqueId: spaceID},
				},
			},
		},
	})
	if err != nil {
		return nil, &rpcv1beta1.Status{Code: rpcv1beta1.Code_CODE_UNAVAILABLE, Message: err.Error()}
	}
	if code := listRes.GetStatus().GetCode(); code != rpcv1beta1.Code_CODE_OK {
		status := listRes.GetStatus()
		if status == nil {
			status = &rpcv1beta1.Status{Code: rpcv1beta1.Code_CODE_INTERNAL, Message: "storage space lookup returned no status"}
		}
		return nil, status
	}
	spaces := listRes.GetStorageSpaces()
	if len(spaces) != 1 {
		return nil, &rpcv1beta1.Status{Code: rpcv1beta1.Code_CODE_NOT_FOUND, Message: "space not found: " + spaceID}
	}
	return spaces[0], nil
}

// referenceForItemID turns a Graph item id into a CS3 reference. Item ids
// returned by this service are encoded resource ids (<storage>$<space>!<item>),
// so those are used directly. Any other id is a path relative to the space root,
// which keeps the endpoint usable with plain paths too. err is reserved for
// invalid client input; backend failures come back as a status.
func (s *svc) referenceForItemID(ctx context.Context, gw gateway.GatewayAPIClient, spaceID, itemID string) (*provider.Reference, *rpcv1beta1.Status, error) {
	if rid, ok := spaces.ParseResourceID(itemID); ok {
		return &provider.Reference{ResourceId: rid}, nil, nil
	}
	space, status := s.storageSpaceByID(ctx, gw, spaceID)
	if status != nil {
		return nil, status, nil
	}
	root := space.GetRootInfo().GetPath()
	if root == "" {
		return nil, &rpcv1beta1.Status{Code: rpcv1beta1.Code_CODE_INTERNAL, Message: "space has no root path"}, nil
	}
	// cleaning a rooted path drops any ".." segment, so a plain item id cannot
	// climb out of the drive it was requested under
	cleaned := path.Clean("/" + itemID)
	if cleaned == "/" {
		return nil, nil, errors.New("empty item id")
	}
	p := path.Join(root, cleaned)
	if p != root && !strings.HasPrefix(p, root+"/") {
		return nil, nil, errors.New("item id escapes the space root")
	}
	return &provider.Reference{Path: p}, nil, nil
}

// httpStatusForStatus maps a CS3 status code to the HTTP status it stands for.
// GrpcCodeToHTTPStatus cannot be used here: it reads a CS3 code as if it were a
// gRPC code, and the two enums do not share their values (CODE_OK is 1, gRPC OK
// is 0), so gateway statuses would come out shifted.
func httpStatusForStatus(code rpcv1beta1.Code) int {
	switch code {
	case rpcv1beta1.Code_CODE_NOT_FOUND:
		return http.StatusNotFound
	case rpcv1beta1.Code_CODE_PERMISSION_DENIED:
		return http.StatusForbidden
	case rpcv1beta1.Code_CODE_UNAUTHENTICATED:
		return http.StatusUnauthorized
	case rpcv1beta1.Code_CODE_INVALID_ARGUMENT:
		return http.StatusBadRequest
	case rpcv1beta1.Code_CODE_ALREADY_EXISTS, rpcv1beta1.Code_CODE_ABORTED:
		return http.StatusConflict
	case rpcv1beta1.Code_CODE_RESOURCE_EXHAUSTED:
		return http.StatusTooManyRequests
	case rpcv1beta1.Code_CODE_DEADLINE_EXCEEDED:
		return http.StatusGatewayTimeout
	case rpcv1beta1.Code_CODE_UNAVAILABLE:
		return http.StatusServiceUnavailable
	case rpcv1beta1.Code_CODE_UNIMPLEMENTED:
		return http.StatusNotImplemented
	default:
		return http.StatusInternalServerError
	}
}

// getDriveItem answers GET /v1beta1/drives/{space-id}/items/{resource-id}. It is
// the read counterpart of the existing PATCH/invite routes and lets a client
// fetch one item's metadata, including the last editor
// (lastModifiedBy / oc:last-modified-by), without a full PROPFIND.
func (s *svc) getDriveItem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	gw, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		handleError(ctx, err, w)
		return
	}

	spaceID := r.PathValue("spaceID")
	// the router already unescapes path values, so the id is used as it arrives
	resourceID := r.PathValue("resourceID")
	if resourceID == "" {
		handleBadRequest(ctx, errors.New("missing resource id"), w)
		return
	}

	ref, status, err := s.referenceForItemID(ctx, gw, spaceID, resourceID)
	if err != nil {
		handleBadRequest(ctx, err, w)
		return
	}
	if status != nil {
		handleCustomError(ctx, errors.New(status.GetMessage()), httpStatusForStatus(status.GetCode()), w)
		return
	}

	stat, err := gw.Stat(ctx, &provider.StatRequest{
		Ref:                   ref,
		ArbitraryMetadataKeys: lastModifiedByMetadataKeys,
	})
	if err != nil {
		log.Error().Err(err).Msg("error statting drive item")
		handleError(ctx, err, w)
		return
	}
	if stat.GetStatus().GetCode() != rpcv1beta1.Code_CODE_OK {
		switch stat.GetStatus().GetCode() {
		case rpcv1beta1.Code_CODE_NOT_FOUND:
			handleCustomError(ctx, fmt.Errorf("item not found: %s", resourceID), http.StatusNotFound, w)
		case rpcv1beta1.Code_CODE_PERMISSION_DENIED:
			handleCustomError(ctx, fmt.Errorf("permission denied: %s", resourceID), http.StatusForbidden, w)
		default:
			handleRpcStatus(ctx, stat.GetStatus(), fmt.Sprintf("ocgraph: failed to stat item %s", resourceID), w)
		}
		return
	}

	item := s.ResourceInfoToDriveItem(stat.GetInfo(), "")
	item.LastModifiedBy = lastModifiedByFromMetadata(stat.GetInfo().GetArbitraryMetadata())

	if err := json.NewEncoder(w).Encode(item); err != nil {
		log.Error().Err(err).Msg("error marshalling drive item as json")
	}
}
