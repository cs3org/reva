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

package gateway

import (
	"context"
	"fmt"
	"hash/fnv"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alitto/pond/v2"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	collaboration "github.com/cs3org/go-cs3apis/cs3/sharing/collaboration/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typesv1beta1 "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"

	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/service"
	revashare "github.com/cs3org/reva/v3/pkg/share"
	"github.com/cs3org/reva/v3/pkg/sharehierarchy"
	"github.com/cs3org/reva/v3/pkg/spaces"
	"github.com/cs3org/reva/v3/pkg/utils"
	"github.com/cs3org/reva/v3/pkg/utils/resourceid"

	"github.com/pkg/errors"

	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/rgrpc/status"
	"github.com/cs3org/reva/v3/pkg/storage/utils/grants"
)

func (s *svc) CreateShare(ctx context.Context, req *collaboration.CreateShareRequest) (*collaboration.CreateShareResponse, error) {
	if s.isSharedFolder(ctx, req.ResourceInfo.GetPath()) {
		return nil, errtypes.AlreadyExists("gateway: can't share the share folder itself")
	}

	log := appctx.GetLogger(ctx)

	shareClient, err := service.UserShareProvider(ctx)
	if err != nil {
		return &collaboration.CreateShareResponse{
			Status: status.NewInternal(ctx, err, "error getting user share provider client"),
		}, nil
	}

	// The resource info comes from the caller, so we stat the resource ourselves
	// to check the permissions of the user on it.
	perms, st := s.permissionsOnResource(ctx, req.GetResourceInfo().GetId())
	if st != nil {
		return &collaboration.CreateShareResponse{Status: st}, nil
	}
	if !perms.GetAddGrant() {
		return &collaboration.CreateShareResponse{
			Status: status.NewPermissionDenied(ctx, nil, "no permission to create shares on this resource"),
		}, nil
	}

	// The grantee also comes from the caller, who may leave out the user type. The storage
	// needs it to apply the grant (a lightweight account has no uid for an ACL), so we take
	// the user id from the user provider.
	if req.Grant.GetGrantee().GetType() == provider.GranteeType_GRANTEE_TYPE_USER {
		user, st, err := s.getGranteeUser(ctx, req.Grant.Grantee.GetUserId())
		if err != nil {
			return nil, errors.Wrap(err, "gateway: error getting the grantee")
		}
		if st.Code != rpc.Code_CODE_OK {
			return &collaboration.CreateShareResponse{Status: st}, nil
		}
		req.Grant.Grantee.Id = &provider.Grantee_UserId{UserId: user.GetId()}
	}

	// First we ping the db
	// --------------------
	// See ADR-REVA-003
	_, err = shareClient.GetShare(ctx, &collaboration.GetShareRequest{
		Ref: &collaboration.ShareReference{
			Spec: &collaboration.ShareReference_Id{
				Id: &collaboration.ShareId{
					OpaqueId: "0",
				},
			},
		},
	})

	// We expect a "not found" error when querying ID 0
	// error checking is kind of ugly, because we lose the original error object over grpc
	if !strings.HasSuffix(err.Error(), errtypes.NotFound("0").Error()) {
		return nil, errtypes.InternalError("ShareManager is not online")
	}

	// Hierarchy check (ADR-GENERAL-005)
	// (https://gitlab.cern.ch/cernbox/adr/-/blob/master/decisions/general/0005-sharing.md)
	// ---------------------------------
	spaceId := req.ResourceInfo.Id.SpaceId
	if spaceId == "" {
		if stat, statErr := s.Stat(ctx, &provider.StatRequest{Ref: &provider.Reference{ResourceId: req.ResourceInfo.Id}}); statErr == nil && stat.Status.Code == rpc.Code_CODE_OK && stat.Info.Id.SpaceId != "" {
			spaceId = stat.Info.Id.SpaceId
			req.ResourceInfo.Id.SpaceId = spaceId
			log.Debug().Str("spaceId", spaceId).Msg("sharehierarchy: populated missing spaceId via stat")
		} else {
			log.Error().Msg("sharehierarchy: spaceId missing and stat could not resolve it")
			return nil, errors.New("SpaceID missing when creating share")
		}
	}

	// Force means we delete child shares, instead of returning a conflict error
	force := parseForce(req.Opaque)

	existingShares, err := s.listSharesForGranteeInSpace(ctx, shareClient, spaceId, req.Grant.Grantee)
	if err != nil {
		return &collaboration.CreateShareResponse{
			Status: status.NewStatusFromErrType(ctx, "error listing shares for hierarchy check", err),
		}, nil
	}

	checker := &sharehierarchy.Checker{GetPath: s.getPathForResourceId}
	result, err := checker.CheckGrantConsistency(ctx, req.ResourceInfo.Path, req.Grant.Permissions.Permissions, existingShares)
	if err != nil {
		conflictErr := err.(*sharehierarchy.HierarchyConflictError)
		return &collaboration.CreateShareResponse{
			Status: status.NewConflict(ctx, conflictErr, conflictErr.MarshalToJSON()),
		}, nil
	}
	// If we don't force, we show a warning to the user that shares will be deleted
	if !force && len(result.ToDelete) > 0 {
		conflictErr := sharehierarchy.NewChildConflictError(sharehierarchy.ChildConflictMessage(result.ToDelete), result.ToDelete)
		return &collaboration.CreateShareResponse{
			Status: status.NewConflict(ctx, conflictErr, conflictErr.MarshalToJSON()),
		}, nil
	}

	// If we commit to the storage, apply the parent grant before reapplying any child-specific grants.
	toDelete := sharehierarchy.Shares(result.ToDelete)
	toReapply := sharehierarchy.Shares(result.ToReapply)
	if s.c.CommitShareToStorageGrant {
		if grantStatus, err := s.applyGrant(ctx, req.ResourceInfo.Id, req.Grant.Grantee, req.Grant.Permissions.Permissions); err != nil || grantStatus.Code != rpc.Code_CODE_OK {
			if err != nil {
				return nil, errors.Wrap(err, "gateway: error applying grant to storage")
			}
			return &collaboration.CreateShareResponse{Status: grantStatus}, nil
		}
		// Re-apply grants for children that retain higher permissions (N=R, C=RW).
		// ToReapply is already sorted shallowest-first by CheckGrantConsistency.
		if grantStatus, err := s.reapplyChildGrants(ctx, toReapply); err != nil || grantStatus.Code != rpc.Code_CODE_OK {
			if err != nil {
				return nil, errors.Wrap(err, "gateway: error re-applying child grants")
			}
			return &collaboration.CreateShareResponse{Status: grantStatus}, nil
		}
	}

	// Finally, we write to the db
	res, err := shareClient.CreateShare(ctx, req)
	if err != nil {
		log.Error().Str("ResourceInfo", req.ResourceInfo.String()).Str("Grantee", req.Grant.Grantee.String()).Msg("Failed to Create Share but ACLs are already set")
		return nil, errors.Wrap(err, "gateway: error calling CreateShare")
	}
	if res.Status.Code != rpc.Code_CODE_OK {
		return &collaboration.CreateShareResponse{Status: res.Status}, nil
	}

	// And we remove from the db the deleted shares made redundant by the new share.
	s.removeChildShareRecords(ctx, shareClient, toDelete)

	return res, nil

}

func (s *svc) RemoveShare(ctx context.Context, req *collaboration.RemoveShareRequest) (*collaboration.RemoveShareResponse, error) {
	log := appctx.GetLogger(ctx)

	c, err := service.UserShareProvider(ctx)
	if err != nil {
		return &collaboration.RemoveShareResponse{
			Status: status.NewInternal(ctx, err, "error getting user share provider client"),
		}, nil
	}

	getShareRes, err := c.GetShare(ctx, &collaboration.GetShareRequest{Ref: req.Ref})
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling GetShare")
	}
	if getShareRes.Status.Code != rpc.Code_CODE_OK {
		return &collaboration.RemoveShareResponse{
			Status: getShareRes.Status,
		}, nil
	}
	share := getShareRes.Share

	perms, st := s.permissionsOnResource(ctx, share.GetResourceId())
	if st != nil {
		return &collaboration.RemoveShareResponse{Status: st}, nil
	}
	if !perms.GetRemoveGrant() {
		return &collaboration.RemoveShareResponse{
			Status: status.NewPermissionDenied(ctx, nil, "no permission to remove shares on this resource"),
		}, nil
	}

	if share.ResourceId.SpaceId == "" {
		if stat, statErr := s.Stat(ctx, &provider.StatRequest{Ref: &provider.Reference{ResourceId: share.ResourceId}}); statErr == nil && stat.Status.Code == rpc.Code_CODE_OK && stat.Info.Id.SpaceId != "" {
			share.ResourceId.SpaceId = stat.Info.Id.SpaceId
			log.Debug().Str("spaceId", share.ResourceId.SpaceId).Msg("sharehierarchy: populated missing spaceId for DeleteShare via stat")
		} else {
			log.Warn().Msg("sharehierarchy: spaceId missing on DeleteShare and stat could not resolve it")
		}
	}

	if s.c.CommitShareToStorageGrant {
		if revokeStatus, err := s.revokeGrant(ctx, c, share); err != nil || revokeStatus.Code != rpc.Code_CODE_OK {
			if err != nil {
				return nil, err
			}
			return &collaboration.RemoveShareResponse{Status: revokeStatus}, nil
		}
	}

	res, err := c.RemoveShare(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling RemoveShare")
	}

	return res, nil
}

// TODO(labkode): we need to validate share state vs storage grant and storage ref
// If there are any inconsistencies, the share needs to be flag as invalid and a background process
// or active fix needs to be performed.
func (s *svc) GetShare(ctx context.Context, req *collaboration.GetShareRequest) (*collaboration.GetShareResponse, error) {
	return s.getShare(ctx, req)
}

func (s *svc) getShare(ctx context.Context, req *collaboration.GetShareRequest) (*collaboration.GetShareResponse, error) {
	c, err := service.UserShareProvider(ctx)
	if err != nil {
		err = errors.Wrap(err, "gateway: error calling GetUserShareProviderClient")
		return &collaboration.GetShareResponse{
			Status: status.NewInternal(ctx, err, "error getting user share provider client"),
		}, nil
	}

	res, err := c.GetShare(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling GetShare")
	}

	return res, nil
}

// TODO(labkode): read GetShare comment.
func (s *svc) ListShares(ctx context.Context, req *collaboration.ListSharesRequest) (*collaboration.ListSharesResponse, error) {
	user, ok := appctx.ContextGetUser(ctx)
	if !ok {
		return &collaboration.ListSharesResponse{
			Status: status.NewUnauthenticated(ctx, nil, "no user in context"),
		}, nil
	}

	// Without a resource or an own creator filter, the query would return the shares of the whole instance.
	var byResource, byMe, byOthers bool
	for _, f := range req.GetFilters() {
		switch f.GetType() {
		case collaboration.Filter_TYPE_RESOURCE_ID:
			byResource = true
		case collaboration.Filter_TYPE_CREATOR:
			if f.GetCreator().GetOpaqueId() == user.GetId().GetOpaqueId() {
				byMe = true
			} else {
				byOthers = true
			}
		}
	}
	if !byResource && (!byMe || byOthers) {
		return &collaboration.ListSharesResponse{
			Status: status.NewInvalidArg(ctx, "a resource filter or a creator filter for the user is required"),
		}, nil
	}

	c, err := service.UserShareProvider(ctx)
	if err != nil {
		err = errors.Wrap(err, "gateway: error calling GetUserShareProviderClient")
		return &collaboration.ListSharesResponse{
			Status: status.NewInternal(ctx, err, "error getting user share provider client"),
		}, nil

	}

	res, err := c.ListShares(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling ListShares")
	}
	if res.Status.Code != rpc.Code_CODE_OK {
		return res, nil
	}

	res.Shares = keepManageable(ctx, s, user, res.Shares)
	return res, nil
}

func (s *svc) ListExistingShares(ctx context.Context, req *collaboration.ListSharesRequest) (*gateway.ListExistingSharesResponse, error) {
	shares, err := s.ListShares(ctx, req)
	if err != nil {
		err := errors.Wrap(err, "gateway: error calling ListExistingShares")
		return &gateway.ListExistingSharesResponse{
			Status: status.NewInternal(ctx, err, "error listing shares"),
		}, nil
	}

	sharesCh := make(chan *gateway.ShareResourceInfo, len(shares.Shares))
	pool := pond.NewPool(50)

	for _, share := range shares.Shares {
		pool.SubmitErr(func() error {
			key := resourceid.OwnCloudResourceIDWrap(share.ResourceId)
			var resourceInfo *provider.ResourceInfo
			if res, err := s.resourceInfoCache.Get(key); err == nil && res != nil {
				resourceInfo = res
			} else {
				stat, err := s.Stat(ctx, &provider.StatRequest{
					Ref: &provider.Reference{
						ResourceId: share.ResourceId,
					},
				})
				if err != nil {
					return err
				}
				if stat.Status.Code != rpc.Code_CODE_OK {
					return status.NewErrtypeFromStatus(stat.Status)
				}
				resourceInfo = stat.Info
				if s.resourceInfoCacheTTL > 0 {
					_ = s.resourceInfoCache.SetWithExpire(key, resourceInfo, s.resourceInfoCacheTTL)
				}
			}

			sharesCh <- &gateway.ShareResourceInfo{
				ResourceInfo: resourceInfo,
				Share:        share,
			}

			return nil
		})
	}

	sris := make([]*gateway.ShareResourceInfo, 0, len(shares.Shares))
	done := make(chan struct{})
	go func() {
		for s := range sharesCh {
			sris = append(sris, s)
		}
		done <- struct{}{}
	}()
	err = pool.Stop().Wait()
	close(sharesCh)
	<-done
	close(done)

	if err != nil {
		return &gateway.ListExistingSharesResponse{
			ShareInfos: sris,
			Status:     status.NewInternal(ctx, err, "An error occured listing existing shares"),
		}, err
	}

	return &gateway.ListExistingSharesResponse{
		ShareInfos: sris,
		Status:     status.NewOK(ctx),
	}, nil
}

func (s *svc) UpdateShare(ctx context.Context, req *collaboration.UpdateShareRequest) (*collaboration.UpdateShareResponse, error) {
	c, err := service.UserShareProvider(ctx)
	if err != nil {
		err = errors.Wrap(err, "gateway: error calling GetUserShareProviderClient")
		return &collaboration.UpdateShareResponse{
			Status: status.NewInternal(ctx, err, "error getting share provider client"),
		}, nil
	}

	// Fetch the current share before updating so we have its path and space.
	getRes, err := c.GetShare(ctx, &collaboration.GetShareRequest{Ref: req.Ref})
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling GetShare for UpdateShare")
	}
	if getRes.Status.Code != rpc.Code_CODE_OK {
		return &collaboration.UpdateShareResponse{
			Status: getRes.Status,
		}, nil
	}
	currentShare := getRes.Share

	perms, st := s.permissionsOnResource(ctx, currentShare.GetResourceId())
	if st != nil {
		return &collaboration.UpdateShareResponse{Status: st}, nil
	}
	if !perms.GetUpdateGrant() {
		return &collaboration.UpdateShareResponse{
			Status: status.NewPermissionDenied(ctx, nil, "no permission to update shares on this resource"),
		}, nil
	}

	_, isPermUpdate := req.Field.GetField().(*collaboration.UpdateShareRequest_UpdateField_Permissions)
	_, isExpUpdate := req.Field.GetField().(*collaboration.UpdateShareRequest_UpdateField_Expiration)
	wasExpired := isExpired(currentShare.Expiration)
	willBeExpired := isExpUpdate && isExpired(req.Field.GetExpiration())

	// An expired share has no storage grant: a permission update on it only changes the db,
	// and the grant comes back (through the hierarchy check) when the expiration moves to the future.
	regrant := (isPermUpdate && !wasExpired) || (isExpUpdate && wasExpired && !willBeExpired)
	revoke := isExpUpdate && !wasExpired && willBeExpired
	newPerms := currentShare.Permissions.Permissions
	if isPermUpdate {
		newPerms = req.Field.GetPermissions().GetPermissions()
	}

	if (regrant || revoke) && currentShare.ResourceId.SpaceId == "" {
		if stat, statErr := s.Stat(ctx, &provider.StatRequest{Ref: &provider.Reference{ResourceId: currentShare.ResourceId}}); statErr == nil && stat.Status.Code == rpc.Code_CODE_OK && stat.Info.Id.SpaceId != "" {
			currentShare.ResourceId.SpaceId = stat.Info.Id.SpaceId
			appctx.GetLogger(ctx).Debug().Str("spaceId", currentShare.ResourceId.SpaceId).Msg("sharehierarchy: populated missing spaceId for UpdateShare via stat")
		} else {
			appctx.GetLogger(ctx).Warn().Msg("sharehierarchy: spaceId missing on UpdateShare and stat could not resolve it")
		}
	}

	// Hierarchy check (ADR-GENERAL-005) — only when the grant is (re)applied and SpaceId is available.
	// Returns early on conflict; on success, populates toDelete/toReapply for use below.
	checker := &sharehierarchy.Checker{GetPath: s.getPathForResourceId}
	var toDelete, toReapply []*collaboration.Share
	if regrant && currentShare.ResourceId.SpaceId != "" {
		force := parseForce(req.Opaque)

		existingShares, listErr := s.listSharesForGranteeInSpace(ctx, c, currentShare.ResourceId.SpaceId, currentShare.Grantee)
		if listErr != nil {
			return &collaboration.UpdateShareResponse{
				Status: status.NewStatusFromErrType(ctx, "error listing shares for hierarchy check", listErr),
			}, nil
		}
		existingShares = filterOutShare(existingShares, currentShare.Id.OpaqueId)

		currentPath, pathErr := s.getPathForResourceId(ctx, currentShare.ResourceId)
		if pathErr != nil {
			return &collaboration.UpdateShareResponse{
				Status: status.NewStatusFromErrType(ctx, "error resolving share path for hierarchy check", pathErr),
			}, nil
		}

		result, checkErr := checker.CheckGrantConsistency(ctx, currentPath, newPerms, existingShares)
		if checkErr != nil {
			conflictErr := checkErr.(*sharehierarchy.HierarchyConflictError)
			return &collaboration.UpdateShareResponse{
				Status: status.NewConflict(ctx, conflictErr, conflictErr.MarshalToJSON()),
			}, nil
		}
		if !force && len(result.ToDelete) > 0 {
			conflictErr := sharehierarchy.NewChildConflictError(sharehierarchy.ChildConflictMessage(result.ToDelete), result.ToDelete)
			return &collaboration.UpdateShareResponse{
				Status: status.NewConflict(ctx, conflictErr, conflictErr.MarshalToJSON()),
			}, nil
		}
		toDelete = sharehierarchy.Shares(result.ToDelete)
		toReapply = sharehierarchy.Shares(result.ToReapply)
	}

	if revoke && s.c.CommitShareToStorageGrant {
		if revokeStatus, err := s.revokeGrant(ctx, c, currentShare); err != nil || revokeStatus.Code != rpc.Code_CODE_OK {
			if err != nil {
				return nil, err
			}
			return &collaboration.UpdateShareResponse{Status: revokeStatus}, nil
		}
	}

	if regrant && s.c.CommitShareToStorageGrant {
		var grantStatus *rpc.Status
		if isPermUpdate {
			grantStatus, err = s.updateGrant(ctx, currentShare.ResourceId, currentShare.Grantee, newPerms)
		} else {
			grantStatus, err = s.applyGrant(ctx, currentShare.ResourceId, currentShare.Grantee, newPerms)
		}
		if err != nil || grantStatus.Code != rpc.Code_CODE_OK {
			if err != nil {
				return nil, errors.Wrap(err, "gateway: error committing grant to storage")
			}
			return &collaboration.UpdateShareResponse{Status: grantStatus}, nil
		}

		// Re-apply grants for children that retain higher permissions.
		// toReapply is already sorted shallowest-first by CheckGrantConsistency.
		if grantStatus, err := s.reapplyChildGrants(ctx, toReapply); err != nil || grantStatus.Code != rpc.Code_CODE_OK {
			if err != nil {
				return nil, errors.Wrap(err, "gateway: error re-applying child grants")
			}
			return &collaboration.UpdateShareResponse{Status: grantStatus}, nil
		}
	}

	res, err := c.UpdateShare(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling UpdateShare")
	}
	if res.Status.Code != rpc.Code_CODE_OK {
		return res, nil
	}
	// Remove child share records made redundant by the updated permissions.
	s.removeChildShareRecords(ctx, c, toDelete)

	return res, nil
}

// TODO(labkode): listing received shares just goes to the user share manager and gets the list of
// received shares. The display name of the shares should be the a friendly name, like the basename
// of the original file.
func (s *svc) ListReceivedShares(ctx context.Context, req *collaboration.ListReceivedSharesRequest) (*collaboration.ListReceivedSharesResponse, error) {
	c, err := service.UserShareProvider(ctx)
	if err != nil {
		err = errors.Wrap(err, "gateway: error calling GetUserShareProviderClient")
		return &collaboration.ListReceivedSharesResponse{
			Status: status.NewInternal(ctx, err, "error getting share provider client"),
		}, nil
	}

	res, err := c.ListReceivedShares(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling ListReceivedShares")
	}
	return res, nil
}

func (s *svc) ListExistingReceivedShares(ctx context.Context, req *collaboration.ListReceivedSharesRequest) (*gateway.ListExistingReceivedSharesResponse, error) {
	rshares, err := s.ListReceivedShares(ctx, req)
	if err != nil {
		err := errors.Wrap(err, "gateway: error calling ListExistingReceivedShares")
		return &gateway.ListExistingReceivedSharesResponse{
			Status: status.NewInternal(ctx, err, "error listing received shares"),
		}, nil
	}

	if rshares.Status == nil || rshares.Status.Code != rpc.Code_CODE_OK {
		return &gateway.ListExistingReceivedSharesResponse{
			Status: rshares.Status,
		}, nil
	}

	// One deadline for all the stats: with a deadline for each stat, the pool
	// would wait for each batch of shares on a storage that is down.
	statCtx, cancel := context.WithTimeout(ctx, s.shareResolutionTimeout)
	defer cancel()
	var incomplete atomic.Bool

	sharesCh := make(chan *gateway.ReceivedShareResourceInfo, len(rshares.Shares))
	pool := pond.NewPool(50)
	for _, rs := range rshares.Shares {
		pool.SubmitErr(func() error {
			if rs.State == collaboration.ShareState_SHARE_STATE_INVALID {
				return errors.New("Invalid Share State")
			}

			key := resourceid.OwnCloudResourceIDWrap(rs.Share.ResourceId)
			var resourceInfo *provider.ResourceInfo
			if res, err := s.resourceInfoCache.Get(key); err == nil && res != nil {
				resourceInfo = res
			} else {
				stat, err := s.Stat(statCtx, &provider.StatRequest{
					Ref: &provider.Reference{
						ResourceId: rs.Share.ResourceId,
					},
				})
				if err == nil && stat.Status.Code != rpc.Code_CODE_OK {
					err = status.NewErrtypeFromStatus(stat.Status)
				}
				if err != nil {
					if statCtx.Err() != nil {
						appctx.GetLogger(ctx).Warn().Err(err).Str("share_id", rs.Share.GetId().GetOpaqueId()).Msg("gateway: received share not resolved in time, it is left out")
						incomplete.Store(true)
					}
					return err
				}
				resourceInfo = stat.Info
				if s.resourceInfoCacheTTL > 0 {
					_ = s.resourceInfoCache.SetWithExpire(key, resourceInfo, s.resourceInfoCacheTTL)
				}
			}
			sharesCh <- &gateway.ReceivedShareResourceInfo{
				ResourceInfo:  resourceInfo,
				ReceivedShare: rs,
			}
			return nil
		})
	}

	sris := make([]*gateway.ReceivedShareResourceInfo, 0, len(rshares.Shares))
	done := make(chan struct{})
	go func() {
		for s := range sharesCh {
			sris = append(sris, s)
		}
		done <- struct{}{}
	}()
	err = pool.Stop().Wait()
	close(sharesCh)
	<-done
	close(done)

	if err != nil {
		return &gateway.ListExistingReceivedSharesResponse{
			ShareInfos: sris,
			Status:     status.NewInternal(ctx, err, "An error occured listing received shares"),
		}, err
	}

	res := &gateway.ListExistingReceivedSharesResponse{
		ShareInfos: sris,
		Status:     status.NewOK(ctx),
	}
	if incomplete.Load() {
		res.Opaque = &typesv1beta1.Opaque{Map: map[string]*typesv1beta1.OpaqueEntry{
			spaces.OpaqueIncomplete: {Decoder: "plain", Value: []byte("true")},
		}}
	}
	return res, nil
}

func (s *svc) GetReceivedShare(ctx context.Context, req *collaboration.GetReceivedShareRequest) (*collaboration.GetReceivedShareResponse, error) {
	c, err := service.UserShareProvider(ctx)
	if err != nil {
		err := errors.Wrap(err, "gateway: error getting user share provider client")
		return &collaboration.GetReceivedShareResponse{
			Status: status.NewInternal(ctx, err, "error getting received share"),
		}, nil
	}

	res, err := c.GetReceivedShare(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling GetReceivedShare")
	}

	return res, nil
}

// When updating a received share:
// if the update contains update for displayName:
//  1. if received share is mounted: we also do a rename in the storage
//  2. if received share is not mounted: we only rename in user share provider.
//
// A share carries its storage grant from the moment it is created, so a
// recipient who rejects it has to lose that grant, and a recipient who accepts
// one they rejected earlier has to get it back. Both calls change the ACL of the
// owner's resource, and a storage provider only lets the owner change it, so the
// gateway makes them as the owner of the share rather than as the recipient.
// When updating a received share:
// if the update contains update for displayName:
//  1. if received share is mounted: we also do a rename in the storage
//  2. if received share is not mounted: we only rename in user share provider.
//
// A share carries its storage grant from the moment it is created, so a
// recipient who rejects it has to lose that grant, and a recipient who accepts
// one they rejected earlier has to get it back. Both calls change the ACL of the
// owner's resource, and a storage provider only lets the owner change it, so the
// gateway makes them as the owner of the share rather than as the recipient.
func (s *svc) UpdateReceivedShare(ctx context.Context, req *collaboration.UpdateReceivedShareRequest) (*collaboration.UpdateReceivedShareResponse, error) {
	log := appctx.GetLogger(ctx)

	// sanity checks
	switch {
	case req.GetShare() == nil:
		return &collaboration.UpdateReceivedShareResponse{
			Status: status.NewInvalidArg(ctx, "updating requires a received share object"),
		}, nil
	case req.GetShare().GetShare() == nil:
		return &collaboration.UpdateReceivedShareResponse{
			Status: status.NewInvalidArg(ctx, "share missing"),
		}, nil
	case req.GetShare().GetShare().GetId() == nil:
		return &collaboration.UpdateReceivedShareResponse{
			Status: status.NewInvalidArg(ctx, "share id missing"),
		}, nil
	case req.GetShare().GetShare().GetId().GetOpaqueId() == "":
		return &collaboration.UpdateReceivedShareResponse{
			Status: status.NewInvalidArg(ctx, "share id empty"),
		}, nil
	}

	c, err := service.UserShareProvider(ctx)
	if err != nil {
		err = errors.Wrap(err, "gateway: error calling GetUserShareProviderClient")
		return &collaboration.UpdateReceivedShareResponse{
			Status: status.NewInternal(ctx, err, "error getting share provider client"),
		}, nil
	}

	if !s.c.CommitShareToStorageGrant {
		return s.forwardReceivedShareUpdate(ctx, c, req)
	}

	id := req.GetShare().GetShare().GetId().GetOpaqueId()
	// The grant follows the state the provider stores, and two updates of the same
	// share would otherwise interleave, so the whole update holds the share's lock.
	unlock := s.lockShare(id)
	defer unlock()

	share, previousState, err := s.getReceivedShare(ctx, c, id)
	if err != nil {
		log.Err(err).Str("share_id", id).Msg("gateway: error reading the received share")
		return &collaboration.UpdateReceivedShareResponse{
			Status: status.NewStatusFromErrType(ctx, "error reading the received share", err),
		}, nil
	}

	res, err := s.forwardReceivedShareUpdate(ctx, c, req)
	if err != nil {
		return nil, err
	}
	if res.GetStatus().GetCode() != rpc.Code_CODE_OK {
		return res, nil
	}

	// The update mask may leave the state alone, and a manager may store the state
	// it sees fit, so the grant is reconciled with the state that was stored
	// instead of the state that was requested.
	_, state, err := s.getReceivedShare(ctx, c, id)
	if err != nil {
		log.Err(err).Str("share_id", id).Msg("gateway: error reading the received share after the update")
		return res, nil
	}
	if state == previousState {
		return res, nil
	}

	ownerCtx, err := s.impersonateUser(ctx, share.GetOwner())
	if err != nil {
		s.rollBackReceivedShareState(ctx, c, req, previousState)
		return nil, err
	}

	var grantStatus *rpc.Status
	switch state {
	case collaboration.ShareState_SHARE_STATE_REJECTED:
		grantStatus, err = s.revokeGrant(ownerCtx, c, share)
	case collaboration.ShareState_SHARE_STATE_ACCEPTED:
		grantStatus, err = s.applyGrantWithHierarchy(ownerCtx, c, share)
	default:
		return res, nil
	}
	if err != nil || grantStatus.GetCode() != rpc.Code_CODE_OK {
		log.Err(err).
			Str("share_id", id).
			Str("state", state.String()).
			Str("grant_status", grantStatus.String()).
			Msg("gateway: error changing the grant of the received share")
		// A share must not end up rejected while its grant is still active, nor
		// accepted without the access the grant carries, so the state goes back to
		// the one the grant still matches.
		s.rollBackReceivedShareState(ctx, c, req, previousState)
		if grantStatus != nil {
			return &collaboration.UpdateReceivedShareResponse{Status: grantStatus}, nil
		}
		return nil, err
	}

	return res, nil
}

// forwardReceivedShareUpdate hands the update to the share provider.
func (s *svc) forwardReceivedShareUpdate(ctx context.Context, c collaboration.CollaborationAPIClient, req *collaboration.UpdateReceivedShareRequest) (*collaboration.UpdateReceivedShareResponse, error) {
	log := appctx.GetLogger(ctx)

	res, err := c.UpdateReceivedShare(ctx, req)
	if err != nil {
		log.Err(err).Msg("gateway: error calling UpdateReceivedShare")
		return &collaboration.UpdateReceivedShareResponse{
			Status: &rpc.Status{
				Code: rpc.Code_CODE_INTERNAL,
			},
		}, nil
	}
	if res == nil || res.Status == nil {
		return &collaboration.UpdateReceivedShareResponse{
			Status: status.NewInternal(ctx, errors.New("share provider returned no status"), "invalid response updating received share"),
		}, nil
	}
	return res, nil
}

// lockShare serialises the updates of one received share. Stripes keep the lock
// set bounded instead of keeping one mutex per share.
func (s *svc) lockShare(id string) func() {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(id))
	lock := &s.receivedShareLocks[hash.Sum32()%shareLockStripes]
	lock.Lock()
	return lock.Unlock
}

// getReceivedShare reads a received share back so the gateway knows the resource,
// the grantee and the permissions of the grant it carries, and the owner it has
// to act as.
func (s *svc) getReceivedShare(ctx context.Context, c collaboration.CollaborationAPIClient, id string) (*collaboration.Share, collaboration.ShareState, error) {
	res, err := c.ListReceivedShares(ctx, &collaboration.ListReceivedSharesRequest{})
	if err != nil {
		return nil, 0, errors.Wrap(err, "gateway: error calling ListReceivedShares")
	}
	if res.Status.Code != rpc.Code_CODE_OK {
		return nil, 0, status.NewErrtypeFromStatus(res.Status)
	}
	for _, received := range res.Shares {
		if received.GetShare().GetId().GetOpaqueId() == id {
			return received.GetShare(), received.GetState(), nil
		}
	}
	return nil, 0, errtypes.NotFound(id)
}

// changeStoredGrant applies or revokes the storage grant a received share
// carries, as the owner of the share.
// applyGrantWithHierarchy applies the grant of an accepted share and then re-applies
// the grants of the shares below it that keep higher permissions, the way
// CreateShare does: a grant applied on a container also overwrites the grants of
// its descendants in drivers such as EOS.
func (s *svc) applyGrantWithHierarchy(ctx context.Context, c collaboration.CollaborationAPIClient, share *collaboration.Share) (*rpc.Status, error) {
	log := appctx.GetLogger(ctx)
	id := share.GetId().GetOpaqueId()

	var children []*collaboration.Share
	existing, err := s.listSharesForGranteeInSpace(ctx, c, share.GetResourceId().GetSpaceId(), share.GetGrantee())
	if err != nil {
		return status.NewStatusFromErrType(ctx, "error listing shares for hierarchy reapply", err), nil
	}
	// The listing skips expired shares, but the accepted share has to be present to
	// resolve its path.
	existing = append(filterOutShare(existing, id), share)
	path, err := s.getPathForResourceId(ctx, share.GetResourceId())
	if err != nil {
		log.Warn().Err(err).Str("share_id", id).Msg("sharehierarchy: cannot resolve path of the accepted share, not re-applying child grants")
	} else {
		checker := &sharehierarchy.Checker{GetPath: s.getPathForResourceId}
		result, err := checker.CheckGrantConsistency(ctx, path, share.GetPermissions().GetPermissions(), existing)
		if err != nil {
			log.Warn().Err(err).Str("share_id", id).Msg("sharehierarchy: hierarchy inconsistent on accept, not re-applying child grants")
		} else {
			children = sharehierarchy.Shares(result.ToReapply)
		}
	}

	grantStatus, err := s.applyGrant(ctx, share.GetResourceId(), share.GetGrantee(), share.GetPermissions().GetPermissions())
	if err != nil || grantStatus.GetCode() != rpc.Code_CODE_OK {
		return grantStatus, err
	}
	return s.reapplyChildGrants(ctx, children)
}

// impersonateUser returns a context that acts as the given user. Storage
// providers authorise access per user and only let the owner of a resource change
// its ACL, while accepting and rejecting a received share is driven by the
// recipient, so those flows have to speak to the storage as the share owner.
func (s *svc) impersonateUser(ctx context.Context, id *userpb.UserId) (context.Context, error) {
	// Without an identity or a token manager there is nothing to act with, so the
	// caller's context is kept.
	if id.GetOpaqueId() == "" || s.tokenmgr == nil {
		return ctx, nil
	}
	actingUser := &userpb.User{Id: id}
	// Share records store only the username, so resolve the full user: storage
	// providers need the username to locate the user's home.
	if res, err := s.GetUser(ctx, &userpb.GetUserRequest{UserId: id}); err == nil &&
		res.GetStatus().GetCode() == rpc.Code_CODE_OK && res.GetUser().GetId().GetOpaqueId() != "" {
		actingUser = res.GetUser()
	}
	scopes, err := scope.AddOwnerScope(nil)
	if err != nil {
		return ctx, errors.Wrap(err, "gateway: error building the impersonated user scope")
	}
	tkn, err := s.tokenmgr.MintToken(ctx, actingUser, scopes)
	if err != nil {
		return ctx, errors.Wrap(err, "gateway: error minting a token for the impersonated user")
	}
	userCtx := appctx.ContextSetUser(ctx, actingUser)
	userCtx = appctx.ContextSetToken(userCtx, tkn)
	// Replace the caller's token instead of appending to it: services read the
	// first value of the header, so an appended token would be ignored.
	md, ok := metadata.FromOutgoingContext(userCtx)
	if !ok {
		md = metadata.MD{}
	}
	md = md.Copy()
	md.Set(appctx.TokenHeader, tkn)
	return metadata.NewOutgoingContext(userCtx, md), nil
}

// rollBackReceivedShareState puts a received share back into the state it had
// before its grant could not be committed.
func (s *svc) rollBackReceivedShareState(ctx context.Context, c collaboration.CollaborationAPIClient, req *collaboration.UpdateReceivedShareRequest, state collaboration.ShareState) {
	log := appctx.GetLogger(ctx)
	id := req.GetShare().GetShare().GetId().GetOpaqueId()

	rollbackReq := proto.Clone(req).(*collaboration.UpdateReceivedShareRequest)
	rollbackReq.Share.State = state
	res, err := c.UpdateReceivedShare(ctx, rollbackReq)
	if err != nil {
		log.Err(err).
			Str("share_id", id).
			Msg("failed to roll back the share state after the grant could not be committed")
		return
	}
	if res == nil || res.GetStatus().GetCode() != rpc.Code_CODE_OK {
		log.Error().
			Str("share_id", id).
			Msg("share state rollback returned a failure status after the grant could not be committed")
	}
}

// ---------------------------------------------------------------------------
// Hierarchy helpers (ADR-0005-P01)
// ---------------------------------------------------------------------------

// parseForce reads the "force" flag from the request opaque map.
func parseForce(opaque *typesv1beta1.Opaque) bool {
	if opaque == nil {
		return false
	}
	v, ok := opaque.Map["force"]
	return ok && string(v.Value) == "true"
}

// getPathForResourceId resolves a ResourceId to its current filesystem path.
func (s *svc) getPathForResourceId(ctx context.Context, id *provider.ResourceId) (string, error) {
	res, err := s.GetPath(ctx, &provider.GetPathRequest{ResourceId: id})
	if err != nil {
		return "", errors.Wrap(err, "gateway: error calling GetPath")
	}
	if res.Status.Code != rpc.Code_CODE_OK {
		return "", status.NewErrtypeFromStatus(res.Status)
	}
	return res.Path, nil
}

// getGranteeUser looks up the user a share is for. We first try the opaque id as a username,
// which is how the share manager looks the grantee up when it reads the share back, so both
// agree on the user type. Unlike GetUser, this also fetches external accounts that are not
// cached yet, and refuses accounts that cannot be shared with, such as linked accounts.
// Where the username is not the opaque id, we fall back to GetUser.
func (s *svc) getGranteeUser(ctx context.Context, id *userpb.UserId) (*userpb.User, *rpc.Status, error) {
	claimRes, err := s.GetUserByClaim(ctx, &userpb.GetUserByClaimRequest{
		Claim:                  "username",
		Value:                  id.GetOpaqueId(),
		SkipFetchingUserGroups: true,
	})
	if err != nil {
		return nil, nil, err
	}
	if claimRes.Status.Code != rpc.Code_CODE_NOT_FOUND {
		return claimRes.User, claimRes.Status, nil
	}

	userRes, err := s.GetUser(ctx, &userpb.GetUserRequest{
		UserId:                 id,
		SkipFetchingUserGroups: true,
	})
	if err != nil {
		return nil, nil, err
	}
	return userRes.User, userRes.Status, nil
}

// listSharesForGranteeInSpace returns all active shares for the given grantee in the given space.
func (s *svc) listSharesForGranteeInSpace(ctx context.Context, c collaboration.CollaborationAPIClient, spaceId string, grantee *provider.Grantee) ([]*collaboration.Share, error) {
	if spaceId == "" {
		appctx.GetLogger(ctx).Warn().Msg("sharehierarchy: spaceId is empty, skipping hierarchy check")
		return nil, nil
	}

	res, err := c.ListShares(ctx, &collaboration.ListSharesRequest{
		Filters: []*collaboration.Filter{
			revashare.SpaceIDFilter(spaceId),
			revashare.GranteeFilter(grantee),
		},
	})
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error listing shares for grantee in space")
	}
	if res.Status.Code != rpc.Code_CODE_OK {
		return nil, status.NewErrtypeFromStatus(res.Status)
	}
	// Expired shares hold no storage grant, so they take no part in the hierarchy.
	return slices.DeleteFunc(res.Shares, func(sh *collaboration.Share) bool {
		return isExpired(sh.Expiration)
	}), nil
}

// isExpired reports whether exp lies in the past. An empty timestamp means no expiration.
func isExpired(exp *typesv1beta1.Timestamp) bool {
	return exp.GetSeconds() != 0 && utils.TSToTime(exp).Before(time.Now())
}

// revokeGrant removes the storage grant of share, then re-applies the grants of the
// surrounding shares so the grantee keeps the access they give (ADR-GENERAL-005).
func (s *svc) revokeGrant(ctx context.Context, c collaboration.CollaborationAPIClient, share *collaboration.Share) (*rpc.Status, error) {
	log := appctx.GetLogger(ctx)
	checker := &sharehierarchy.Checker{GetPath: s.getPathForResourceId}

	// Resolve parent / child shares so we can reapply the hierarchy (ADR-GENERAL-005).
	existingShares, listErr := s.listSharesForGranteeInSpace(ctx, c, share.ResourceId.SpaceId, share.Grantee)
	if listErr != nil {
		return status.NewStatusFromErrType(ctx, "error listing shares for hierarchy reapply", listErr), nil
	}
	// The listing skips expired shares, but the removed share must be present to resolve its path.
	existingShares = append(filterOutShare(existingShares, share.Id.OpaqueId), share)
	reapply := checker.GrantsToReapplyAfterRemove(ctx, share.Id.OpaqueId, share.ResourceId, existingShares)

	removeGrantStatus, err := s.removeGrant(ctx, share.ResourceId, share.Grantee, share.Permissions.Permissions)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error removing grant from storage")
	}
	if removeGrantStatus.Code != rpc.Code_CODE_OK {
		return removeGrantStatus, nil
	}

	// Re-apply the closest parent's permissions to the now-unshared node (if any).
	if reapply.ParentGrant != nil {
		if _, err := s.addGrant(ctx, share.ResourceId, share.Grantee, reapply.ParentGrant.Permissions.Permissions); err != nil {
			log.Error().Err(err).Str("shareId", share.Id.OpaqueId).Msg("error reapplying parent grant after revoking grant")
		}
	}

	// Re-apply descendant grants shallowest-first so child permissions are not overridden.
	// (and the results are already pre-sorted to be shallowest-first)
	s.reapplyChildGrants(ctx, reapply.ChildGrants)
	return status.NewOK(ctx), nil
}

// applyGrant sets an ACL on EOS for the given resource, calling denyGrant for empty permissions
// or addGrant for normal permissions.
func (s *svc) applyGrant(ctx context.Context, id *provider.ResourceId, grantee *provider.Grantee, perms *provider.ResourcePermissions) (*rpc.Status, error) {
	if grants.PermissionsEqual(perms, &provider.ResourcePermissions{}) {
		return s.denyGrant(ctx, id, grantee)
	}
	return s.addGrant(ctx, id, grantee, perms)
}

// reapplyChildGrants re-applies the storage grants for the given child shares.
// Children must be pre-sorted shallowest-first so that deeper, more specific
// grants are not overridden.
func (s *svc) reapplyChildGrants(ctx context.Context, children []*collaboration.Share) (*rpc.Status, error) {
	for _, child := range children {
		grantStatus, err := s.addGrant(ctx, child.ResourceId, child.Grantee, child.Permissions.Permissions)
		if err != nil {
			return grantStatus, err
		}
		if grantStatus == nil {
			return status.NewInternal(ctx, errors.New("gateway: nil status re-applying child grant"), "error re-applying child grant"), nil
		}
		if grantStatus.Code != rpc.Code_CODE_OK {
			return grantStatus, nil
		}
	}
	return status.NewOK(ctx), nil
}

// removeChildShareRecords deletes the share DB records for the given child shares
// on a best-effort basis. Failures are logged but do not abort the caller.
func (s *svc) removeChildShareRecords(ctx context.Context, c collaboration.CollaborationAPIClient, children []*collaboration.Share) {
	log := appctx.GetLogger(ctx)
	for _, child := range children {
		if _, err := c.RemoveShare(ctx, &collaboration.RemoveShareRequest{
			Ref: &collaboration.ShareReference{Spec: &collaboration.ShareReference_Id{Id: child.Id}},
		}); err != nil {
			log.Error().Err(err).Str("shareId", child.Id.OpaqueId).Msg("error removing child share from DB")
		}
	}
}

// filterOutShare returns shares with the given opaqueId excluded.
func filterOutShare(shares []*collaboration.Share, opaqueId string) []*collaboration.Share {
	result := make([]*collaboration.Share, 0, len(shares))
	for _, s := range shares {
		if s.Id.OpaqueId != opaqueId {
			result = append(result, s)
		}
	}
	return result
}

// ---------------------------------------------------------------------------

func (s *svc) removeReference(ctx context.Context, resourceID *provider.ResourceId) *rpc.Status {
	log := appctx.GetLogger(ctx)

	idReference := &provider.Reference{ResourceId: resourceID}
	storageProvider, err := s.find(ctx, idReference)
	if err != nil {
		return status.NewStatusFromErrType(ctx, "error finding storage provider", err)
	}

	statRes, err := storageProvider.Stat(ctx, &provider.StatRequest{Ref: idReference})
	if err != nil {
		return status.NewInternal(ctx, err, "gateway: error calling Stat for the share resource id: "+resourceID.String())
	}

	// FIXME how can we delete a reference if the original resource was deleted?
	if statRes.Status.Code != rpc.Code_CODE_OK {
		return statRes.Status
	}

	homeRes, err := s.GetHome(ctx, &provider.GetHomeRequest{})
	if err != nil {
		err := errors.Wrap(err, "gateway: error calling GetHome")
		return status.NewInternal(ctx, err, "could not delete share reference")
	}

	sharePath := path.Join(homeRes.Path, s.c.ShareFolder, path.Base(statRes.Info.Path))
	log.Debug().Str("share_path", sharePath).Msg("remove reference of share")

	homeProvider, err := s.find(ctx, &provider.Reference{Path: sharePath})
	if err != nil {
		return status.NewStatusFromErrType(ctx, "error finding storage provider", err)
	}

	deleteReq := &provider.DeleteRequest{
		Opaque: &typesv1beta1.Opaque{
			Map: map[string]*typesv1beta1.OpaqueEntry{
				// This signals the storageprovider that we want to delete the share reference and not the underlying file.
				"deleting_shared_resource": {},
			},
		},
		Ref: &provider.Reference{Path: sharePath},
	}

	deleteResp, err := homeProvider.Delete(ctx, deleteReq)
	if err != nil {
		return status.NewInternal(ctx, err, "could not delete share reference")
	}

	switch deleteResp.Status.Code {
	case rpc.Code_CODE_OK:
		// we can continue deleting the reference
	case rpc.Code_CODE_NOT_FOUND:
		// This is fine, we wanted to delete it anyway
		return status.NewOK(ctx)
	default:
		return deleteResp.Status
	}

	log.Debug().Str("share_path", sharePath).Msg("share reference successfully removed")

	return status.NewOK(ctx)
}

func (s *svc) createReference(ctx context.Context, resourceID *provider.ResourceId) *rpc.Status {
	ref := &provider.Reference{
		ResourceId: resourceID,
	}
	log := appctx.GetLogger(ctx)

	// get the metadata about the share
	c, err := s.find(ctx, ref)
	if err != nil {
		return status.NewStatusFromErrType(ctx, "error finding storage provider", err)
	}

	statReq := &provider.StatRequest{
		Ref: ref,
	}

	statRes, err := c.Stat(ctx, statReq)
	if err != nil {
		return status.NewInternal(ctx, err, "gateway: error calling Stat for the share resource id: "+resourceID.String())
	}

	if statRes.Status.Code != rpc.Code_CODE_OK {
		log.Err(status.NewErrorFromCode(statRes.Status.GetCode(), "gateway")).Msg("gateway: Stat failed on the share resource id: " + resourceID.String())
		return statRes.Status
	}

	homeRes, err := s.GetHome(ctx, &provider.GetHomeRequest{})
	if err != nil {
		err := errors.Wrap(err, "gateway: error calling GetHome")
		return status.NewInternal(ctx, err, "error updating received share")
	}

	// reference path is the home path + some name
	// CreateReferene(cs3://home/MyShares/x)
	// that can end up in the storage provider like:
	// /eos/user/.shadow/g/gonzalhu/MyShares/x
	// A reference can point to any place, for that reason the namespace starts with cs3://
	// For example, a reference can point also to a dropbox resource:
	// CreateReference(dropbox://x/y/z)
	// It is the responsibility of the gateway to resolve these references and merge the response back
	// from the main request.
	// TODO(labkode): the name of the share should be the filename it points to by default.
	refPath := path.Join(homeRes.Path, s.c.ShareFolder, path.Base(statRes.Info.Path))
	log.Info().Msg("mount path will be:" + refPath)

	createRefReq := &provider.CreateReferenceRequest{
		Ref: &provider.Reference{Path: refPath},
		// cs3 is the Scheme and %s/%s is the Opaque parts of a net.URL.
		TargetUri: fmt.Sprintf("cs3:%s/%s", resourceID.GetStorageId(), resourceID.GetOpaqueId()),
	}

	c, err = s.findByPath(ctx, refPath)
	if err != nil {
		return status.NewStatusFromErrType(ctx, "error finding storage provider", err)
	}

	createRefRes, err := c.CreateReference(ctx, createRefReq)
	if err != nil {
		log.Err(err).Msg("gateway: error calling GetHome")
		return &rpc.Status{
			Code: rpc.Code_CODE_INTERNAL,
		}
	}

	if createRefRes.Status.Code != rpc.Code_CODE_OK {
		return createRefRes.Status
	}

	return status.NewOK(ctx)
}

func (s *svc) denyGrant(ctx context.Context, id *provider.ResourceId, g *provider.Grantee) (*rpc.Status, error) {
	ref := &provider.Reference{
		ResourceId: id,
	}

	grantReq := &provider.DenyGrantRequest{
		Ref:     ref,
		Grantee: g,
	}

	c, err := s.find(ctx, ref)
	if err != nil {
		return status.NewStatusFromErrType(ctx, "error finding storage provider", err), nil
	}

	grantRes, err := c.DenyGrant(ctx, grantReq)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling DenyGrant")
	}
	if grantRes.Status.Code != rpc.Code_CODE_OK {
		return grantRes.Status, nil
	}

	return status.NewOK(ctx), nil
}

func (s *svc) addGrant(ctx context.Context, id *provider.ResourceId, g *provider.Grantee, p *provider.ResourcePermissions) (*rpc.Status, error) {
	ref := &provider.Reference{
		ResourceId: id,
	}

	grantReq := &provider.AddGrantRequest{
		Ref: ref,
		Grant: &provider.Grant{
			Grantee:     g,
			Permissions: p,
		},
	}

	c, err := s.find(ctx, ref)
	if err != nil {
		return status.NewStatusFromErrType(ctx, "error finding storage provider", err), nil
	}

	grantRes, err := c.AddGrant(ctx, grantReq)
	if err != nil {
		err = errors.Wrap(err, "gateway: error calling AddGrant")
		return status.NewInternal(ctx, err, "error committing share to storage grant"), err
	}
	if grantRes.Status.Code != rpc.Code_CODE_OK {
		return grantRes.Status, nil
	}

	return status.NewOK(ctx), nil
}

func (s *svc) updateGrant(ctx context.Context, id *provider.ResourceId, g *provider.Grantee, p *provider.ResourcePermissions) (*rpc.Status, error) {
	ref := &provider.Reference{
		ResourceId: id,
	}
	grantReq := &provider.UpdateGrantRequest{
		Ref: ref,
		Grant: &provider.Grant{
			Grantee:     g,
			Permissions: p,
		},
	}

	c, err := s.find(ctx, ref)
	if err != nil {
		return status.NewStatusFromErrType(ctx, "error finding storage provider", err), nil
	}

	grantRes, err := c.UpdateGrant(ctx, grantReq)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling UpdateGrant")
	}
	if grantRes.Status.Code != rpc.Code_CODE_OK {
		return grantRes.Status, nil
	}

	return status.NewOK(ctx), nil
}

func (s *svc) removeGrant(ctx context.Context, id *provider.ResourceId, g *provider.Grantee, p *provider.ResourcePermissions) (*rpc.Status, error) {
	ref := &provider.Reference{
		ResourceId: id,
	}

	grantReq := &provider.RemoveGrantRequest{
		Ref: ref,
		Grant: &provider.Grant{
			Grantee:     g,
			Permissions: p,
		},
	}

	c, err := s.find(ctx, ref)
	if err != nil {
		return status.NewStatusFromErrType(ctx, "error finding storage provider", err), nil
	}

	grantRes, err := c.RemoveGrant(ctx, grantReq)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling RemoveGrant")
	}
	if grantRes.Status.Code != rpc.Code_CODE_OK {
		return grantRes.Status, nil
	}

	return status.NewOK(ctx), nil
}
