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

// This package implements the APIs defined in https://owncloud.dev/apis/http/graph/spaces/

package ocgraph

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	grouppb "github.com/cs3org/go-cs3apis/cs3/identity/group/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	collaboration "github.com/cs3org/go-cs3apis/cs3/sharing/collaboration/v1beta1"
	link "github.com/cs3org/go-cs3apis/cs3/sharing/link/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	libregraph "github.com/owncloud/libre-graph-api-go"

	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/sharehierarchy"
	"github.com/cs3org/reva/v3/pkg/spaces"
	"github.com/cs3org/reva/v3/pkg/utils"
	"github.com/cs3org/reva/v3/pkg/utils/list"
)

func (s *svc) getSharedWithMe(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	gw, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		handleError(ctx, err, w)
		return
	}

	_, ok := appctx.ContextGetUser(ctx)
	if !ok {
		handleCustomError(ctx, errors.New("No valid authorization found"), http.StatusUnauthorized, w)
		return
	}

	recvSharesResp, err := gw.ListExistingReceivedShares(ctx, &collaboration.ListReceivedSharesRequest{})
	if err != nil || recvSharesResp == nil {
		log.Error().Err(err).Msg("error getting received shares")
		handleError(ctx, err, w)
		return
	}

	if recvSharesResp.Status == nil || recvSharesResp.Status.Code != rpc.Code_CODE_OK {
		handleRpcStatus(ctx, recvSharesResp.Status, "ocgraph: failed to perform ListExistingReceivedShares ", w)
		return
	}

	labelsByID := resourceLabels(ctx, gw, list.Map(recvSharesResp.ShareInfos, func(share *gateway.ReceivedShareResourceInfo) *provider.ResourceId {
		return share.ResourceInfo.GetId()
	}))
	shares := make([]any, 0)
	for _, share := range recvSharesResp.ShareInfos {
		role := CS3ResourcePermissionsToUnifiedRole(ctx, share.ResourceInfo.PermissionSet)
		if role != nil && *role.Id == permissions.UnifiedRoleDenyAccessID {
			continue
		}
		drive, err := s.cs3ReceivedShareToDriveItem(ctx, share)
		if err != nil {
			log.Error().Err(err).Any("share", share).Msg("error parsing received share, ignoring")
		} else {
			shares = append(shares, &LabeledDriveItem{
				DriveItem: *drive,
				Labels:    labelsByID[share.ResourceInfo.GetId()],
			})
		}
	}

	if s.c.OCMEnabled {
		// include ocm shares in the response
		ocmShareResp, err := gw.ListReceivedOCMShares(ctx, &ocm.ListReceivedOCMSharesRequest{
			Filters: []*ocm.ListReceivedOCMSharesRequest_Filter{
				{
					Type: ocm.ListReceivedOCMSharesRequest_Filter_TYPE_SHARE_TYPE,
					Term: &ocm.ListReceivedOCMSharesRequest_Filter_SharedResourceType{
						SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE,
					},
				},
				{
					Type: ocm.ListReceivedOCMSharesRequest_Filter_TYPE_SHARE_TYPE,
					Term: &ocm.ListReceivedOCMSharesRequest_Filter_SharedResourceType{
						SharedResourceType: ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER,
					},
				},
			},
		})
		if err != nil {
			log.Error().Err(err).Msg("ListReceivedOCMShares returned error - user will not be able to see their OCM shares")
		} else if ocmShareResp != nil {
			if ocmShareResp.Status == nil || ocmShareResp.Status.Code != rpc.Code_CODE_OK {
				log.Error().Any("status", ocmShareResp.Status).Msg("ListReceivedOCMShares unsuccessful - user will not be able to see their OCM shares")
			}

			for _, share := range ocmShareResp.Shares {
				// TODO(lopresti): we should retrieve the remote user and pass it to OCMReceivedShareToDriveItem
				// remoteUser, err := gw.GetAcceptedUser(ctx, &ocm.GetAcceptedUserRequest{...})
				drive, err := s.OCMReceivedShareToDriveItem(ctx, share)
				if err != nil {
					log.Error().Err(err).Str("shareId", share.GetId().GetOpaqueId()).Msg("error parsing received share, ignoring")
				} else {
					shares = append(shares, newReceivedShareDriveItem(drive, receivedShareWebappMetadata(share)))
				}
			}
		}
	}

	_, incomplete := recvSharesResp.GetOpaque().GetMap()[spaces.OpaqueIncomplete]
	if err := encodeSharedWithMe(w, shares, incomplete); err != nil {
		log.Error().Err(err).Msg("error marshalling shares as json")
		handleError(ctx, err, w)
		return
	}
}

func (s *svc) createLocalShare(ctx context.Context, gw gateway.GatewayAPIClient, ri *provider.ResourceId, path string, owner *userpb.UserId, resourceType provider.ResourceType, recipientType string, recipientID string, exp *types.Timestamp, requestedPerms *provider.ResourcePermissions, force bool) (*collaboration.CreateShareResponse, error) {
	grantee, err := s.toGrantee(ctx, recipientType, recipientID)
	if err != nil {
		return nil, err
	}

	var opaque *types.Opaque
	if force {
		opaque = &types.Opaque{
			Map: map[string]*types.OpaqueEntry{
				"force": {Decoder: "plain", Value: []byte("true")},
			},
		}
	}

	createShareRequest := &collaboration.CreateShareRequest{
		Opaque: opaque,
		ResourceInfo: &provider.ResourceInfo{
			Id:    ri,
			Path:  path,
			Owner: owner,
			Type:  resourceType,
		},
		Grant: &collaboration.ShareGrant{
			Grantee:    grantee,
			Expiration: exp,
			Permissions: &collaboration.SharePermissions{
				Permissions: requestedPerms,
			},
		},
	}

	resp, err := gw.CreateShare(ctx, createShareRequest)
	if err != nil {
		return nil, err
	}
	if resp.Status.Code != rpc.Code_CODE_OK {
		if resp.Status.Code == rpc.Code_CODE_ABORTED {
			if conflictErr := sharehierarchy.UnmarshalHierarchyConflictError(resp.Status.Message); conflictErr != nil {
				return nil, conflictErr
			}
		}
		return nil, errors.New("failed to create share: " + resp.Status.Message)
	}

	return resp, nil
}

func (s *svc) createOCMShare(ctx context.Context, gw gateway.GatewayAPIClient, resourceId *provider.ResourceId, recipientID *userpb.UserId, role string) (*ocm.CreateOCMShareResponse, error) {
	recipientProviderInfo, err := gw.GetInfoByDomain(ctx, &ocmprovider.GetInfoByDomainRequest{
		Domain: recipientID.Idp,
	})
	if err != nil || recipientProviderInfo.Status.Code != rpc.Code_CODE_OK {
		return nil, errors.New("error sending a grpc GetInfoByDomain request" + recipientProviderInfo.Status.Message)
	}

	perm := UnifiedRoleToOCMPermissions(role)
	resp, err := gw.CreateOCMShare(ctx, &ocm.CreateOCMShareRequest{
		ResourceId: resourceId,
		Grantee: &provider.Grantee{
			Type: provider.GranteeType_GRANTEE_TYPE_USER,
			Id: &provider.Grantee_UserId{
				UserId: recipientID,
			},
		},
		RecipientMeshProvider: recipientProviderInfo.ProviderInfo,
		AccessMethods: []*ocm.AccessMethod{
			share.NewWebDavAccessMethod(perm, []ocm.AccessType{ocm.AccessType_ACCESS_TYPE_REMOTE}, []string{}),
			share.NewWebappAccessMethod(perm, share.DefaultWebappRequirements),
		},
	})
	if err != nil {
		return nil, err
	}

	if resp.Status.Code != rpc.Code_CODE_OK {
		return nil, errors.New("failed to create remote share: " + resp.Status.Message)
	}
	return resp, nil
}

func (s *svc) share(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)
	// First we get the gateway client
	gw, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting gateway client")
		handleError(ctx, err, w)
		return
	}

	// We extract the inode and storage ID from the request
	resourceID := r.PathValue("resourceID")
	resourceID, _ = url.QueryUnescape(resourceID)
	storageID, _, itemID, ok := spaces.DecodeToResourceID(resourceID)
	if !ok {
		log.Error().Str("resource-id", resourceID).Msg("resource id cannot be decoded")
		handleBadRequest(ctx, errors.New("error decoding resource id"), w)
		return
	}
	var resourceId *provider.ResourceId = &provider.ResourceId{
		StorageId: storageID,
		OpaqueId:  itemID,
	}

	// We use this to fetch the path and the owner
	statRes, err := gw.Stat(ctx, &provider.StatRequest{
		Ref: &provider.Reference{
			ResourceId: resourceId,
		},
	})
	if err != nil {
		handleError(ctx, err, w)
		return
	}
	if statRes.Status.Code != rpc.Code_CODE_OK {
		handleRpcStatus(ctx, statRes.Status, fmt.Sprintf("ocgraph: failed to stat resource '%s' passed to share", resourceID), w)
		return
	}
	path := statRes.Info.Path
	owner := statRes.Info.Owner

	// Now we decode the request body
	invite := &libregraph.DriveItemInvite{}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err = dec.Decode(invite); err != nil {
		log.Error().Err(err).Interface("Body", r.Body).Msg("failed unmarshalling request body")
		handleBadRequest(ctx, err, w)
		return
	}

	// From this, we first extract the requested role, which we translate into permissions
	roles := invite.Roles
	if len(roles) != 1 {
		handleBadRequest(ctx, errors.New("exactly one role is expected"), w)
		return
	}
	role, ok := UnifiedRoleIDToDefinition(roles[0])
	if !ok {
		handleBadRequest(ctx, errors.New("invalid role"), w)
		return
	}
	requestedPerms := PermissionsToCS3ResourcePermissions(role.RolePermissions)

	// Then we also set an expiry, if needed
	var exp *types.Timestamp
	if invite.ExpirationDateTime != nil {
		if invite.ExpirationDateTime.Before(time.Now()) {
			handleBadRequest(ctx, errors.New("shares cannot expire in the past"), w)
			return
		}
		exp = &types.Timestamp{
			Seconds: uint64(invite.ExpirationDateTime.Unix()),
		}
	}

	// Check that the user has share permissions
	if !permissions.RoleFromResourcePermissions(statRes.Info.PermissionSet).OCSPermissions().Contain(permissions.PermissionShare) {
		handleCustomError(ctx, errors.New("user does not have share permissions"), http.StatusUnauthorized, w)
		return
	}

	force := r.Header.Get("Force") == "true"

	// And we keep a list of share responses
	response := make([]*libregraph.Permission, 0, len(invite.Recipients))

	// Finally, we create the actual share for every requested recipient
	for _, recipient := range invite.Recipients {
		// We check if the sharee exists
		if recipient.ObjectId == nil {
			handleBadRequest(ctx, errors.New("missing recipient data"), w)
		}
		// If the recipient is a user or a group, we create a local share
		switch *recipient.LibreGraphRecipientType {
		case "user", "group":
			resp, err := s.createLocalShare(ctx, gw, statRes.Info.Id, path, owner, statRes.Info.Type, *recipient.LibreGraphRecipientType, *recipient.ObjectId, exp, requestedPerms, force)
			if err != nil {
				if conflictErr, ok := err.(*sharehierarchy.HierarchyConflictError); ok {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusConflict)
					json.NewEncoder(w).Encode(conflictErr)
					return
				}
				log.Error().Err(err).Msg("")
				handleError(ctx, err, w)
				return
			}
			share := resp.GetShare()
			lgPerm, err := s.shareToLibregraphPerm(ctx, &GenericShare{
				shareType: ShareTypeShare,
				share:     share,
				ID:        share.GetId().GetOpaqueId(),
			})

			if err != nil || lgPerm == nil {
				log.Error().Err(err).Any("share", share).Err(err).Any("lgPerm", lgPerm).Msg("error converting created share to permissions")
				handleError(ctx, err, w)
				return
			}
			response = append(response, lgPerm)
		case "remote":
			ocmUser, err := ocmd.GetUserIdFromOCMAddress(*recipient.ObjectId)
			if err != nil {
				handleBadRequest(ctx, errors.New("invalid remote recipient address, must be remote_user_id@remote_ocm_fqdn"), w)
				return
			}
			resp, err := s.createOCMShare(ctx, gw, resourceId, ocmUser, roles[0])
			if err != nil {
				log.Error().Err(err).Msg("")
				handleError(ctx, err, w)
				return
			}
			ocmshare := resp.GetShare()
			if ocmshare == nil {
				log.Error().Any("response", resp).Msg("share is nil")
				handleCustomError(ctx, errors.New("share is nil"), http.StatusInternalServerError, w)
				return
			}
			lgPerm, err := s.shareToLibregraphPerm(ctx, &GenericShare{
				shareType: ShareTypeOCMShare,
				ocmshare:  ocmshare,
				ID:        ocmshare.GetId().GetOpaqueId(),
			})
			if err != nil || lgPerm == nil {
				log.Error().Err(err).Any("ocmshare", ocmshare).Err(err).Any("lgPerm", lgPerm).Msg("error converting created share to permissions")
				handleError(ctx, err, w)
				return
			}
			response = append(response, lgPerm)
		}
	}
	log.Debug().Any("response", response).Msg("created shares successfully")

	_ = json.NewEncoder(w).Encode(&ListResponse{
		Value: response,
	})
}

func (s *svc) createLink(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	// First we get the gateway client
	gw, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting gateway client")
		handleError(ctx, err, w)
		return
	}

	// We extract the inode and storage ID from the request
	resourceID := r.PathValue("resourceID")
	resourceID, _ = url.QueryUnescape(resourceID)
	storageID, _, itemID, ok := spaces.DecodeToResourceID(resourceID)
	if !ok {
		log.Error().Str("resource-id", resourceID).Msg("resource id cannot be decoded")
		handleBadRequest(ctx, errors.New("error decoding resource id"), w)
		return
	}

	// We use this to fetch the path and the owner
	statRes, err := gw.Stat(ctx, &provider.StatRequest{
		Ref: &provider.Reference{
			ResourceId: &provider.ResourceId{
				StorageId: storageID,
				OpaqueId:  itemID,
			},
		},
	})
	if err != nil {
		handleError(ctx, err, w)
		return
	}
	if statRes.Status.Code != rpc.Code_CODE_OK {
		handleRpcStatus(ctx, statRes.Status, fmt.Sprintf("ocgraph: failed to stat resource '%s' passed to createLink", resourceID), w)
		return
	}

	// Now we decode the request body
	linkRequest := &libregraph.DriveItemCreateLink{}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err = dec.Decode(linkRequest); err != nil {
		log.Error().Err(err).Interface("Body", r.Body).Msg("failed unmarshalling request body")
		handleBadRequest(ctx, err, w)
		return
	}

	// Then we also set an expiry, if needed
	var exp *types.Timestamp
	if linkRequest.ExpirationDateTime != nil {
		exp = &types.Timestamp{
			Seconds: uint64(linkRequest.ExpirationDateTime.Unix()),
		}
	}

	// And we set a password, if needed
	password := ""
	if linkRequest.Password != nil {
		password = *linkRequest.Password
	}

	// Check that the user has share permissions
	if !permissions.RoleFromResourcePermissions(statRes.Info.PermissionSet).OCSPermissions().Contain(permissions.PermissionShare) {
		handleCustomError(ctx, errors.New("user does not have the necessary permissions"), http.StatusUnauthorized, w)
		return
	}

	if linkRequest.Type == nil {
		log.Error().Err(err).Interface("Body", r.Body).Msg("failed unmarshalling request body")
		handleBadRequest(ctx, errors.New("must pass a link type"), w)
		return
	}

	req := &link.CreatePublicShareRequest{
		ResourceInfo: statRes.Info,
		Grant: &link.Grant{
			Expiration: exp,
			Password:   password,
			Permissions: &link.PublicSharePermissions{
				Permissions: LinkTypeToPermissions(*linkRequest.Type, statRes.Info.Type),
			},
		},
	}

	resp, err := gw.CreatePublicShare(ctx, req)
	if err != nil {
		handleError(ctx, err, w)
		return
	}
	if resp.Status.Code != rpc.Code_CODE_OK {
		handleRpcStatus(ctx, resp.Status, "ocgraph: failed to create public share", w)
		return
	}

	lgPerm, err := s.shareToLibregraphPerm(ctx, &GenericShare{
		shareType: ShareTypeLink,
		ID:        resp.GetShare().GetId().GetOpaqueId(),
		link:      resp.GetShare(),
	})
	if err != nil || lgPerm == nil {
		log.Error().Err(err).Any("link", resp.GetShare()).Err(err).Any("lgPerm", lgPerm).Msg("error converting created link to permissions")
		handleError(ctx, err, w)
		return
	}
	_ = json.NewEncoder(w).Encode(lgPerm)
}

func encodeSpaceIDForShareJail(res *provider.ResourceInfo) string {
	return spaces.EncodeToStringifiedResourceID(res.Id)
}

func (s *svc) getUserByID(ctx context.Context, u *userpb.UserId) (*userpb.User, error) {
	client, err := service.Gateway(ctx)
	if err != nil {
		return nil, err
	}

	res, err := client.GetUser(ctx, &userpb.GetUserRequest{
		UserId:                 u,
		SkipFetchingUserGroups: true,
	})
	if err != nil {
		return nil, err
	}
	if res.Status == nil {
		return nil, errors.New("Did not get status from getUserByID")
	}
	if res.Status.Code != rpc.Code_CODE_OK {
		return nil, fmt.Errorf("failed to get user by ID, with code %s and message %s", res.Status.Code, res.Status.Message)
	}

	return res.User, nil
}

func (s *svc) getGroupByID(ctx context.Context, g *grouppb.GroupId) (*grouppb.Group, error) {
	if g == nil {
		return nil, fmt.Errorf("must pass a non-nil group id to getGroupByID")
	}

	client, err := service.Gateway(ctx)
	if err != nil {
		return nil, err
	}

	res, err := client.GetGroup(ctx, &grouppb.GetGroupRequest{
		GroupId:             g,
		SkipFetchingMembers: true,
	})
	if err != nil {
		return nil, err
	}
	if res.Status == nil {
		return nil, errors.New("Did not get status from getGroupByID")
	}
	if res.Status.Code != rpc.Code_CODE_OK {
		return nil, fmt.Errorf("failed to get group by ID, with code %s and message %s", res.Status.Code, res.Status.Message)
	}

	return res.Group, nil
}

func groupByResourceID(shares []*gateway.ShareResourceInfo, publicShares []*gateway.PublicShareResourceInfo, ocmShares []*gateway.OCMShareResourceInfo) (map[string][]*GenericShare, map[string]*provider.ResourceInfo) {
	grouped := make(map[string][]*GenericShare, len(shares)+len(publicShares)+len(ocmShares)) // at most we have the sum of all three lists
	infos := make(map[string]*provider.ResourceInfo, len(shares)+len(publicShares)+len(ocmShares))

	for _, s := range shares {
		id := spaces.ResourceIdToString(s.Share.ResourceId)
		grouped[id] = append(grouped[id], &GenericShare{
			shareType: ShareTypeShare,
			ID:        s.Share.Id.OpaqueId,
			share:     s.Share,
		})
		infos[id] = s.ResourceInfo // all shares of the same resource are assumed to have the same ResourceInfo payload, here we take the last
	}

	for _, s := range publicShares {
		id := spaces.ResourceIdToString(s.PublicShare.ResourceId)
		grouped[id] = append(grouped[id], &GenericShare{
			shareType: ShareTypeLink,
			ID:        s.PublicShare.Id.OpaqueId,
			link:      s.PublicShare,
		})
		infos[id] = s.ResourceInfo
	}

	if len(ocmShares) > 0 {
		for _, s := range ocmShares {
			id := spaces.ResourceIdToString(s.OcmShare.ResourceId)
			grouped[id] = append(grouped[id], &GenericShare{
				shareType: ShareTypeOCMShare,
				ID:        s.OcmShare.Id.OpaqueId,
				ocmshare:  s.OcmShare,
			})
			infos[id] = s.ResourceInfo
		}
	}

	return grouped, infos
}

func (s *svc) getSharedByMe(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	gw, err := service.Gateway(ctx)
	if err != nil {
		handleError(ctx, err, w)
		return
	}

	user, ok := appctx.ContextGetUser(ctx)
	if !ok {
		handleCustomError(ctx, fmt.Errorf("No user in context"), http.StatusUnauthorized, w)
		return
	}

	if utils.IsExternalUser(user) {
		handleCustomError(ctx, errors.New("external accounts do not have permission to share"), http.StatusUnauthorized, w)
	}

	spaceID := r.URL.Query().Get("spaceId")

	filters := []*collaboration.Filter{
		{
			Type: collaboration.Filter_TYPE_CREATOR,
			Term: &collaboration.Filter_Creator{
				Creator: user.Id,
			},
		},
	}
	linkFilters := []*link.ListPublicSharesRequest_Filter{
		{
			Type: link.ListPublicSharesRequest_Filter_TYPE_CREATOR,
			Term: &link.ListPublicSharesRequest_Filter_Creator{
				Creator: user.Id,
			},
		},
	}

	if spaceID != "" {
		_, id, ok := strings.Cut(spaceID, "$")
		if !ok {
			handleCustomError(ctx, errors.New("invalid spaceId: expected <storage_id>$<space_id>"), http.StatusNotFound, w)
			return
		}

		filters = []*collaboration.Filter{
			{
				Type: collaboration.Filter_TYPE_SPACE_ID,
				Term: &collaboration.Filter_SpaceId{SpaceId: id},
			},
		}
		linkFilters = []*link.ListPublicSharesRequest_Filter{
			{
				Type: link.ListPublicSharesRequest_Filter_TYPE_SPACE_ID,
				Term: &link.ListPublicSharesRequest_Filter_SpaceId{SpaceId: id},
			},
		}
	}

	shares, err := gw.ListExistingShares(ctx, &collaboration.ListSharesRequest{
		Filters: filters,
	})
	if err != nil {
		handleError(ctx, err, w)
		return
	}
	if shares.Status.Code != rpc.Code_CODE_OK {
		handleRpcStatus(ctx, shares.Status, "ocgraph: failed to perform ListExistingShares", w)
		return
	}

	publicShares, err := gw.ListExistingPublicShares(ctx, &link.ListPublicSharesRequest{
		Filters: linkFilters,
	})
	if err != nil {
		handleError(ctx, err, w)
		return
	}
	if publicShares.Status.Code != rpc.Code_CODE_OK {
		handleRpcStatus(ctx, publicShares.Status, "ocgraph: failed to perform ListExistingPublicShares", w)
		return
	}

	var OCMShares *gateway.ListExistingOCMSharesResponse
	// spaceID needs to be checked since the OCM shares API do not have the space filter
	if s.c.OCMEnabled && !utils.IsExternalUser(user) && spaceID == "" {
		// include ocm shares in the response
		OCMShares, err = gw.ListExistingOCMShares(ctx, &ocm.ListOCMSharesRequest{
			Filters: []*ocm.ListOCMSharesRequest_Filter{
				{
					Type: ocm.ListOCMSharesRequest_Filter_TYPE_CREATOR,
					Term: &ocm.ListOCMSharesRequest_Filter_Creator{
						Creator: user.Id,
					},
				},
			},
		})
		if err != nil {
			handleError(ctx, err, w)
			log.Fatal().Err(err).Msg("ListOCMShares returned error - user will not be able to see their OCM shares")
		} else if OCMShares != nil {
			if OCMShares.Status == nil || OCMShares.Status.Code != rpc.Code_CODE_OK {
				handleRpcStatus(ctx, OCMShares.Status, "ocgraph: failed to perform ListOCMShares ", w)
			}
		}
	}

	grouped, infos := groupByResourceID(
		shares.ShareInfos,
		publicShares.ShareInfos,
		func() []*gateway.OCMShareResourceInfo {
			if OCMShares == nil {
				return []*gateway.OCMShareResourceInfo{}
			}
			return OCMShares.ShareInfos
		}())

	labelsByID := resourceLabels(ctx, gw, list.Map(slices.Collect(maps.Values(infos)), (*provider.ResourceInfo).GetId))
	// convert to libregraph share drives
	shareDrives := make([]*LabeledDriveItem, 0, len(grouped))
	for id, shares := range grouped {
		info := infos[id]
		drive, err := s.cs3ShareToDriveItem(ctx, info, shares)
		if err != nil {
			log.Error().Err(err).Msg("error getting received shares")
			handleError(ctx, err, w)
			return
		}
		shareDrives = append(shareDrives, &LabeledDriveItem{
			DriveItem: *drive,
			Labels:    labelsByID[info.GetId()],
		})
	}

	if err := json.NewEncoder(w).Encode(map[string]any{
		"value": shareDrives,
	}); err != nil {
		log.Error().Err(err).Msg("error marshalling shares as json")
		handleError(ctx, err, w)
		return
	}
}

func (s *svc) updateReceivedShare(w http.ResponseWriter, r *http.Request) {
	// :(
	shareJailID := "a0ca6a90-a365-4782-871e-d44447bbc668"

	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	gw, err := service.Gateway(ctx)
	if err != nil {
		handleError(ctx, err, w)
		return
	}

	// We extract the ShareID from the request
	// Which is wrapped in some ugly form with the ShareJail unfortunately ...
	spaceID := r.PathValue("spaceID")
	spaceID, _ = url.QueryUnescape(spaceID)

	if spaceID != fmt.Sprintf("%s$%s", shareJailID, shareJailID) {
		handleCustomError(ctx, fmt.Errorf("spaceID for this share not found"), http.StatusNotFound, w)
		return
	}

	resourceID := r.PathValue("resourceID")
	resourceID, _ = url.QueryUnescape(resourceID)

	// Now we decode the request body
	req := &libregraph.DriveItem{}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err = dec.Decode(req); err != nil {
		log.Error().Err(err).Interface("Body", r.Body).Msg("failed unmarshalling request body")
		handleBadRequest(ctx, err, w)
		return
	}

	if req.UIHidden == nil {
		handleBadRequest(ctx, fmt.Errorf("Must provide @UI.Hidden when updating received share"), w)
		return
	}

	// A regular received share has its id wrapped in the share jail form
	// <shareJail>$<shareJail>!<shareID>, whereas a received OCM share carries a
	// bare share id. We use the presence of the wrapper to route the update to
	// the correct backend.
	parts := strings.Split(resourceID, "!")
	switch len(parts) {
	case 2:
		if parts[0] != fmt.Sprintf("%s$%s", shareJailID, shareJailID) {
			handleCustomError(ctx, fmt.Errorf("spaceID for this share not found"), http.StatusNotFound, w)
			return
		}
		s.updateReceivedRegularShare(ctx, w, gw, parts[1], *req.UIHidden)
	case 1:
		s.updateReceivedOCMShare(ctx, w, gw, parts[0], *req.UIHidden)
	default:
		handleBadRequest(ctx, fmt.Errorf("Invalid resource ID"), w)
	}
}

// updateReceivedRegularShare hides (rejects) or shows (accepts) a regular
// received share and writes the resulting DriveItem to w.
func (s *svc) updateReceivedRegularShare(ctx context.Context, w http.ResponseWriter, gw gateway.GatewayAPIClient, shareID string, hidden bool) {
	log := appctx.GetLogger(ctx)

	shareRequest := &collaboration.UpdateReceivedShareRequest{
		Share: &collaboration.ReceivedShare{
			Share: &collaboration.Share{Id: &collaboration.ShareId{OpaqueId: shareID}},
		},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"state"}},
	}
	if hidden {
		shareRequest.Share.State = collaboration.ShareState_SHARE_STATE_REJECTED
	} else {
		shareRequest.Share.State = collaboration.ShareState_SHARE_STATE_ACCEPTED
	}

	shareRes, err := gw.UpdateReceivedShare(ctx, shareRequest)
	if err != nil {
		handleError(ctx, err, w)
		return
	}
	if shareRes.Status == nil || shareRes.Status.Code != rpc.Code_CODE_OK {
		handleRpcStatus(ctx, shareRes.Status, "ocgraph: failed to update received share", w)
		return
	}

	// We also need the ResourceInfo to turn this into a DriveItem for the response
	statRes, err := gw.Stat(ctx, &provider.StatRequest{
		Ref: &provider.Reference{
			ResourceId: shareRes.Share.Share.ResourceId,
		},
	})
	if err != nil {
		handleError(ctx, err, w)
		return
	}
	if statRes.Status == nil || statRes.Status.Code != rpc.Code_CODE_OK {
		handleRpcStatus(ctx, statRes.Status, "ocgraph: failed to stat resource behind received share", w)
		return
	}

	drive, err := s.cs3ReceivedShareToDriveItem(ctx, &gateway.ReceivedShareResourceInfo{
		ReceivedShare: shareRes.Share,
		ResourceInfo:  statRes.Info,
	})
	if err != nil {
		handleCustomError(ctx, fmt.Errorf("Error converting ReceivedShare to DriveItem"), http.StatusInternalServerError, w)
		return
	}

	if err := json.NewEncoder(w).Encode(drive); err != nil {
		log.Error().Err(err).Msg("error marshalling ReceivedShare as json")
		handleError(ctx, err, w)
		return
	}
}

// updateReceivedOCMShare hides or shows a received OCM share and writes the
// resulting DriveItem to w. The share state cannot be reused here as it tracks
// the embedded transfer lifecycle (pending -> transferring -> accepted), so the
// hidden flag is carried by the dedicated Hidden field instead.
func (s *svc) updateReceivedOCMShare(ctx context.Context, w http.ResponseWriter, gw gateway.GatewayAPIClient, shareID string, hidden bool) {
	log := appctx.GetLogger(ctx)

	shareRequest := &ocm.UpdateReceivedOCMShareRequest{
		Share: &ocm.ReceivedShare{
			Id:     &ocm.ShareId{OpaqueId: shareID},
			Hidden: hidden,
		},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"hidden"}},
	}

	shareRes, err := gw.UpdateReceivedOCMShare(ctx, shareRequest)
	if err != nil {
		handleError(ctx, err, w)
		return
	}
	if shareRes.Status == nil || shareRes.Status.Code != rpc.Code_CODE_OK {
		handleRpcStatus(ctx, shareRes.Status, "ocgraph: failed to update received OCM share", w)
		return
	}

	// The update response does not carry the share, so fetch it back to build
	// the DriveItem for the response.
	getRes, err := gw.GetReceivedOCMShare(ctx, &ocm.GetReceivedOCMShareRequest{
		Ref: &ocm.ShareReference{
			Spec: &ocm.ShareReference_Id{
				Id: &ocm.ShareId{OpaqueId: shareID},
			},
		},
	})
	if err != nil {
		handleError(ctx, err, w)
		return
	}
	if getRes.Status == nil || getRes.Status.Code != rpc.Code_CODE_OK {
		handleRpcStatus(ctx, getRes.Status, "ocgraph: failed to get received OCM share", w)
		return
	}

	drive, err := s.OCMReceivedShareToDriveItem(ctx, getRes.Share)
	if err != nil {
		handleCustomError(ctx, fmt.Errorf("Error converting ReceivedShare to DriveItem"), http.StatusInternalServerError, w)
		return
	}

	if err := json.NewEncoder(w).Encode(drive); err != nil {
		log.Error().Err(err).Msg("error marshalling ReceivedShare as json")
		handleError(ctx, err, w)
		return
	}
}
