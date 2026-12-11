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
	"net/url"
	"slices"
	"sync"

	"github.com/alitto/pond/v2"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	link "github.com/cs3org/go-cs3apis/cs3/sharing/link/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/pkg/errors"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/rgrpc/status"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/utils/resourceid"
)

func (s *svc) CreatePublicShare(ctx context.Context, req *link.CreatePublicShareRequest) (*link.CreatePublicShareResponse, error) {
	if s.isSharedFolder(ctx, req.ResourceInfo.GetPath()) {
		return nil, errtypes.AlreadyExists("gateway: can't create a public share of the share folder itself")
	}

	log := appctx.GetLogger(ctx)
	log.Info().Msg("create public share")

	c, err := service.PublicShareProvider(ctx)
	if err != nil {
		return nil, err
	}

	// The resource info comes from the caller, so we stat the resource ourselves
	// to check the permissions of the user on it.
	perms, st := s.permissionsOnResource(ctx, req.GetResourceInfo().GetId())
	if st != nil {
		return &link.CreatePublicShareResponse{Status: st}, nil
	}
	if !perms.GetAddGrant() {
		return &link.CreatePublicShareResponse{
			Status: status.NewPermissionDenied(ctx, nil, "no permission to create public links on this resource"),
		}, nil
	}

	res, err := c.CreatePublicShare(ctx, req)
	if err != nil {
		return nil, err
	}
	s.setPublicLinkURL(res.GetShare())

	return res, nil
}

func (s *svc) RemovePublicShare(ctx context.Context, req *link.RemovePublicShareRequest) (*link.RemovePublicShareResponse, error) {
	log := appctx.GetLogger(ctx)
	log.Info().Msg("remove public share")

	driver, err := service.PublicShareProvider(ctx)
	if err != nil {
		return nil, err
	}

	getRes, err := driver.GetPublicShare(ctx, &link.GetPublicShareRequest{Ref: req.Ref})
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error getting public share to be removed")
	}
	if getRes.Status.Code != rpc.Code_CODE_OK {
		return &link.RemovePublicShareResponse{Status: getRes.Status}, nil
	}

	perms, st := s.permissionsOnResource(ctx, getRes.GetShare().GetResourceId())
	if st != nil {
		return &link.RemovePublicShareResponse{Status: st}, nil
	}
	if !perms.GetRemoveGrant() {
		return &link.RemovePublicShareResponse{
			Status: status.NewPermissionDenied(ctx, nil, "no permission to remove public links on this resource"),
		}, nil
	}

	res, err := driver.RemovePublicShare(ctx, req)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *svc) GetPublicShareByToken(ctx context.Context, req *link.GetPublicShareByTokenRequest) (*link.GetPublicShareByTokenResponse, error) {
	log := appctx.GetLogger(ctx)
	log.Info().Msg("get public share by token")

	driver, err := service.PublicShareProvider(ctx)
	if err != nil {
		return nil, err
	}

	res, err := driver.GetPublicShareByToken(ctx, req)
	if err != nil {
		return nil, err
	}
	s.setPublicLinkURL(res.GetShare())

	return res, nil
}

func (s *svc) GetPublicShare(ctx context.Context, req *link.GetPublicShareRequest) (*link.GetPublicShareResponse, error) {
	log := appctx.GetLogger(ctx)
	log.Info().Msg("get public share")

	pClient, err := service.PublicShareProvider(ctx)
	if err != nil {
		log.Err(err).Msg("error connecting to a public share provider")
		return &link.GetPublicShareResponse{
			Status: &rpc.Status{
				Code: rpc.Code_CODE_INTERNAL,
			},
		}, nil
	}

	res, err := pClient.GetPublicShare(ctx, req)
	if err != nil || res.Status.Code != rpc.Code_CODE_OK {
		return res, err
	}
	s.setPublicLinkURL(res.GetShare())

	// A public link session resolves its own link by token, and it has no grant permissions.
	if isOwnPublicLink(ctx, req.GetRef().GetToken()) {
		return res, nil
	}

	// The response holds the token, so only a user who can manage the link may read it.
	perms, st := s.permissionsOnResource(ctx, res.GetShare().GetResourceId())
	if st != nil {
		return &link.GetPublicShareResponse{Status: st}, nil
	}
	if !perms.GetUpdateGrant() && !perms.GetRemoveGrant() {
		return &link.GetPublicShareResponse{
			Status: status.NewPermissionDenied(ctx, nil, "no permission to get public links on this resource"),
		}, nil
	}

	return res, nil
}

func (s *svc) ListPublicShares(ctx context.Context, req *link.ListPublicSharesRequest) (*link.ListPublicSharesResponse, error) {
	log := appctx.GetLogger(ctx)
	log.Info().Msg("listing public shares")

	user, ok := appctx.ContextGetUser(ctx)
	if !ok {
		return &link.ListPublicSharesResponse{
			Status: status.NewUnauthenticated(ctx, nil, "no user in context"),
		}, nil
	}

	// Without a resource or an own creator filter, the query would return the links of the whole instance.
	var byResource, byMe, byOthers bool
	var spaceIDs []string
	for _, f := range req.GetFilters() {
		switch f.GetType() {
		case link.ListPublicSharesRequest_Filter_TYPE_RESOURCE_ID:
			byResource = true
		case link.ListPublicSharesRequest_Filter_TYPE_CREATOR:
			if f.GetCreator().GetOpaqueId() == user.GetId().GetOpaqueId() {
				byMe = true
			} else {
				byOthers = true
			}
		case link.ListPublicSharesRequest_Filter_TYPE_SPACE_ID:
			spaceIDs = append(spaceIDs, f.GetSpaceId())
		}
	}
	if !byResource && (!byMe || byOthers) {
		if len(spaceIDs) == 0 {
			return &link.ListPublicSharesResponse{
				Status: status.NewInvalidArg(ctx, "a resource filter, a creator filter for the user or a space filter is required"),
			}, nil
		}
		for _, id := range spaceIDs {
			if st := s.checkSpaceManager(ctx, user, id); st != nil {
				return &link.ListPublicSharesResponse{Status: st}, nil
			}
		}
	}

	pClient, err := service.PublicShareProvider(ctx)
	if err != nil {
		log.Err(err).Msg("error connecting to a public share provider")
		return &link.ListPublicSharesResponse{
			Status: &rpc.Status{
				Code: rpc.Code_CODE_INTERNAL,
			},
		}, nil
	}

	res, err := pClient.ListPublicShares(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "error listing shares")
	}
	if res.Status.Code != rpc.Code_CODE_OK {
		return res, nil
	}

	res.Share = keepManageable(ctx, s, user, res.Share)
	for _, share := range res.Share {
		s.setPublicLinkURL(share)
	}
	return res, nil
}

func (s *svc) ListExistingPublicShares(ctx context.Context, req *link.ListPublicSharesRequest) (*gateway.ListExistingPublicSharesResponse, error) {
	shares, err := s.ListPublicShares(ctx, req)
	if err != nil {
		err := errors.Wrap(err, "gateway: error calling ListExistingPublicShares")
		return &gateway.ListExistingPublicSharesResponse{
			Status: status.NewInternal(ctx, err, "error listing public shares"),
		}, nil
	}

	if shares.Status.Code != rpc.Code_CODE_OK {
		return &gateway.ListExistingPublicSharesResponse{
			Status: shares.Status,
		}, nil
	}

	sharesCh := make(chan *gateway.PublicShareResourceInfo, len(shares.Share))
	pool := pond.NewPool(50)
	for _, share := range shares.Share {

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

			sharesCh <- &gateway.PublicShareResourceInfo{
				ResourceInfo: resourceInfo,
				PublicShare:  share,
			}

			return nil
		})
	}

	sris := make([]*gateway.PublicShareResourceInfo, 0, len(shares.Share))
	done := make(chan struct{})
	go func() {
		for s := range sharesCh {
			sris = append(sris, s)
		}
		done <- struct{}{}
	}()
	pool.StopAndWait()
	close(sharesCh)
	<-done
	close(done)

	return &gateway.ListExistingPublicSharesResponse{
		ShareInfos: sris,
		Status:     status.NewOK(ctx),
	}, nil
}

func (s *svc) UpdatePublicShare(ctx context.Context, req *link.UpdatePublicShareRequest) (*link.UpdatePublicShareResponse, error) {
	log := appctx.GetLogger(ctx)
	log.Info().Msg("update public share")

	pClient, err := service.PublicShareProvider(ctx)
	if err != nil {
		log.Err(err).Msg("error connecting to a public share provider")
		return &link.UpdatePublicShareResponse{
			Status: &rpc.Status{
				Code: rpc.Code_CODE_INTERNAL,
			},
		}, nil
	}

	getRes, err := pClient.GetPublicShare(ctx, &link.GetPublicShareRequest{Ref: req.Ref})
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error getting public share to be updated")
	}
	if getRes.Status.Code != rpc.Code_CODE_OK {
		return &link.UpdatePublicShareResponse{Status: getRes.Status}, nil
	}

	perms, st := s.permissionsOnResource(ctx, getRes.GetShare().GetResourceId())
	if st != nil {
		return &link.UpdatePublicShareResponse{Status: st}, nil
	}
	if !perms.GetUpdateGrant() {
		return &link.UpdatePublicShareResponse{
			Status: status.NewPermissionDenied(ctx, nil, "no permission to update public links on this resource"),
		}, nil
	}

	res, err := pClient.UpdatePublicShare(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "error updating share")
	}
	s.setPublicLinkURL(res.GetShare())
	return res, nil
}

// setPublicLinkURL fills the web address of the link in the gateway only, so that the
// clients and the HTTP services do not each need the base URL to build it.
func (s *svc) setPublicLinkURL(share *link.PublicShare) {
	if s.publicURL == "" || share.GetToken() == "" {
		return
	}
	if u, err := url.JoinPath(s.publicURL, "/s", share.GetToken()); err == nil {
		share.Url = u
	}
}

// permissionsOnResource stats the resource a share points to and returns the
// permissions that the user in the context has on it. It returns a non-nil status if
// the resource could not be statted, in which case the permissions are nil.
func (s *svc) permissionsOnResource(ctx context.Context, id *provider.ResourceId) (*provider.ResourcePermissions, *rpc.Status) {
	if id == nil {
		return nil, status.NewInvalidArg(ctx, "gateway: no resource id to check permissions on")
	}

	statRes, err := s.Stat(ctx, &provider.StatRequest{
		Ref: &provider.Reference{
			ResourceId: id,
		},
	})
	if err != nil {
		return nil, status.NewInternal(ctx, err, "gateway: error statting resource of share")
	}
	if statRes.Status.Code != rpc.Code_CODE_OK {
		return nil, statRes.Status
	}

	return statRes.GetInfo().GetPermissionSet(), nil
}

// isOwnPublicLink tells if the caller authenticated with the public link of this token.
func isOwnPublicLink(ctx context.Context, token string) bool {
	if token == "" {
		return false
	}
	scopes, ok := appctx.ContextGetScopes(ctx)
	if !ok {
		return false
	}
	shares, err := scope.GetPublicSharesFromScopes(scopes)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(shares, func(sh *link.PublicShare) bool { return sh.GetToken() == token })
}

// keepManageable removes the shares that the user cannot manage. The owner keeps their shares.
// For other shares, the user needs UpdateGrant or RemoveGrant on the resource. The creator
// gives no access, because in a project the creator can be anyone.
// The shares are statted once per resource, so that a listing on a large folder stays cheap.
func keepManageable[T interface {
	GetOwner() *userpb.UserId
	GetResourceId() *provider.ResourceId
}](ctx context.Context, s *svc, user *userpb.User, shares []T) []T {
	isOwner := func(sh T) bool { return sh.GetOwner().GetOpaqueId() == user.GetId().GetOpaqueId() }

	var mu sync.Mutex
	allowed := make(map[string]bool)
	seen := make(map[string]bool)
	pool := pond.NewPool(50)
	for _, sh := range shares {
		key := resourceid.OwnCloudResourceIDWrap(sh.GetResourceId())
		if isOwner(sh) || seen[key] {
			continue
		}
		seen[key] = true
		pool.Submit(func() {
			perms, st := s.permissionsOnResource(ctx, sh.GetResourceId())
			mu.Lock()
			allowed[key] = st == nil && (perms.GetUpdateGrant() || perms.GetRemoveGrant())
			mu.Unlock()
		})
	}
	pool.StopAndWait()

	return slices.DeleteFunc(shares, func(sh T) bool {
		return !isOwner(sh) && !allowed[resourceid.OwnCloudResourceIDWrap(sh.GetResourceId())]
	})
}
