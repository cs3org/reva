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

package ocminvitemanager

import (
	"context"
	"errors"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	incoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/internal/ocmnotify"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/ocm/invite"
	"github.com/cs3org/reva/v3/pkg/rgrpc/status"
	revaservice "github.com/cs3org/reva/v3/pkg/service"
)

func (s *service) DeleteAcceptedUser(ctx context.Context, req *invitepb.DeleteAcceptedUserRequest) (*invitepb.DeleteAcceptedUserResponse, error) {
	if req == nil {
		return &invitepb.DeleteAcceptedUserResponse{Status: status.NewInvalidArg(ctx, "missing request")}, nil
	}
	var result *rpc.Status
	if req.GetNotificationType() != incoming.NotificationType_NOTIFICATION_TYPE_INVALID || req.GetLocalUserId() != nil {
		result = s.deleteNotifiedContact(ctx, req)
	} else {
		result = s.deleteLocalContact(ctx, req.GetRemoteUserId())
	}
	return &invitepb.DeleteAcceptedUserResponse{Status: result}, nil
}

func (s *service) deleteLocalContact(ctx context.Context, remote *userpb.UserId) *rpc.Status {
	user, err := contextUser(ctx)
	if err != nil {
		return status.NewUnauthenticated(ctx, nil, "user not found in context")
	}
	scopes, _ := appctx.ContextGetScopes(ctx)
	shares, err := scope.GetOCMSharesFromScopes(scopes)
	if err != nil || len(shares) != 0 {
		return status.NewPermissionDenied(ctx, nil, "local user required")
	}
	if err := invite.ValidateUserID(remote, "remote user id"); err != nil {
		return status.NewInvalidArg(ctx, "invalid remote user id")
	}
	var host string
	if remote.GetIdp() != "" {
		host, err = invite.CanonicalProvider(remote.GetIdp())
		if err != nil {
			return status.NewInvalidArg(ctx, "invalid remote provider")
		}
	}

	repo, ok := s.repo.(invite.ExactContactRepository)
	if !ok {
		// Existing drivers can service a local unlink. Their old interface
		// cannot confirm a change, so it cannot produce a notification.
		if s.repo == nil || remote.GetIdp() == "" {
			return status.NewUnimplemented(ctx, nil, "exact contact storage unavailable")
		}
		err := s.repo.DeleteRemoteUser(ctx, user.GetId(), remote)
		if err != nil {
			return status.NewStatusFromErrType(ctx, "error deleting remote users", err)
		}
		return status.NewOK(ctx)
	}
	remove := repo.DeleteRemoteUserWithReceipt
	if localRepo, ok := s.repo.(invite.LocalContactRepository); ok {
		remove = localRepo.DeleteLocalContact
	}
	caller := user.GetId()
	receipt, err := remove(ctx, caller, remote)
	// Forwarding binds the original caller. Only a pre-write owner mismatch
	// can require the additional fields that acceptance obtained from the directory.
	if receipt == nil && err == invite.ErrContactOwnerIncomplete {
		resolved, lookupErr := s.getUserInfo(ctx, caller)
		if lookupErr != nil {
			return status.NewStatusFromErrType(ctx, "error resolving contact owner", lookupErr)
		}
		if invite.MatchesInitiator(caller, resolved.Id) && !invite.SameLocalUser(caller, resolved.Id) {
			receipt, err = remove(ctx, resolved.Id, remote)
		}
	}
	if err == invite.ErrAmbiguousContact {
		return status.NewInvalidArg(ctx, err.Error())
	}
	result := contactRemovalStatus(ctx, receipt, err)
	// A local unlink can omit the provider, but a peer notice needs the host from the request.
	if result.GetCode() == rpc.Code_CODE_OK && receipt.Changed && !receipt.PairStillActive && host != "" &&
		s.conf != nil && s.notifier != nil && s.signingKey != nil {
		n, err := ocmd.BuildContactRemoved(receipt.Initiator, remote, s.conf.ProviderDomain)
		if err == nil {
			s.notifier.NewNotification(ctx, host, n)
		}
	}
	return result
}

func (s *service) deleteNotifiedContact(ctx context.Context, req *invitepb.DeleteAcceptedUserRequest) *rpc.Status {
	scopes, _ := appctx.ContextGetScopes(ctx)
	if scopes[scope.MachineScope] == nil {
		return status.NewPermissionDenied(ctx, nil, "machine authentication required")
	}
	if req.GetNotificationType() != incoming.NotificationType_NOTIFICATION_TYPE_CONTACT_REMOVED {
		return status.NewUnimplemented(ctx, nil, "contact notification not supported")
	}
	target, actor := req.GetLocalUserId(), req.GetRemoteUserId()
	if s.conf == nil || invite.ValidatePair(target, actor) != nil {
		return status.NewInvalidArg(ctx, "invalid contact pair")
	}
	localHost, err := invite.CanonicalProvider(s.conf.ProviderDomain)
	if err != nil || target.GetIdp() != localHost {
		return status.NewInvalidArg(ctx, "invalid local contact host")
	}
	repo, ok := s.repo.(invite.ExactContactRepository)
	identityRepo, bound := s.repo.(invite.ContactIdentityRepository)
	if !ok || !bound {
		return status.NewUnimplemented(ctx, nil, "exact contact storage unavailable")
	}
	owner, err := identityRepo.GetContactIdentity(ctx, target, actor)
	if errors.Is(err, invite.ErrContactOwnerUnbound) {
		// Before owner bindings, rows used the opaque local ID. Resolve it
		// through the local directory and require the exact result.
		owner, err = historicalContactOwner(ctx, target)
	}
	if errors.Is(err, invite.ErrContactOwnerUnbound) {
		return status.NewPermissionDenied(ctx, nil, "contact owner unavailable")
	}
	if err != nil {
		return status.NewStatusFromErrType(ctx, "contact owner unavailable", err)
	}
	if owner == nil {
		return status.NewOK(ctx)
	}
	receipt, err := repo.DeleteRemoteUserWithReceipt(ctx, owner, actor)
	result := contactRemovalStatus(ctx, receipt, err)
	if result.GetCode() == rpc.Code_CODE_OK && receipt.Changed {
		ocmnotify.Publish(ctx, s.conf.UserEvents.ContactRemoved, []*userpb.UserId{receipt.Initiator})
	}
	return result
}

func historicalContactOwner(ctx context.Context, target *userpb.UserId) (*userpb.UserId, error) {
	directory, err := revaservice.UserProvider(ctx)
	if err != nil {
		return nil, err
	}
	res, err := directory.GetUserByClaim(ctx, &userpb.GetUserByClaimRequest{
		Claim: "userid", Value: target.GetOpaqueId(), SkipFetchingUserGroups: true,
	})
	if err != nil {
		return nil, err
	}
	id := res.GetUser().GetId()
	if res.GetStatus() == nil || res.GetStatus().GetCode() != rpc.Code_CODE_OK ||
		id.GetOpaqueId() != target.GetOpaqueId() || id.GetType() != userpb.UserType_USER_TYPE_PRIMARY {
		return nil, invite.ErrContactOwnerUnbound
	}
	return id, nil
}

func contactRemovalStatus(ctx context.Context, receipt *invite.RemoteUserRemoval, err error) *rpc.Status {
	switch {
	case errors.Is(err, invite.ErrContactCommitUnknown), err == nil && receipt == nil:
		return &rpc.Status{Code: rpc.Code_CODE_UNKNOWN, Message: "contact removal outcome unknown"}
	case err != nil:
		return status.NewStatusFromErrType(ctx, "contact removal did not complete", err)
	default:
		return status.NewOK(ctx)
	}
}
