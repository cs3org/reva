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

package ocmincoming

import (
	"context"
	"errors"

	incoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/internal/ocmnotify"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/rgrpc/status"
	"google.golang.org/protobuf/proto"
)

func (s *service) UpdateOCMIncomingShare(ctx context.Context, req *incoming.UpdateOCMIncomingShareRequest) (*incoming.UpdateOCMIncomingShareResponse, error) {
	if req.GetNotificationType() == incoming.NotificationType_NOTIFICATION_TYPE_INVALID && req.GetSenderDomain() == "" && req.GetProviderId() == "" {
		return nil, errtypes.NotSupported("not implemented")
	}
	if !isNotificationCaller(ctx) {
		return &incoming.UpdateOCMIncomingShareResponse{Status: status.NewPermissionDenied(ctx, nil, "machine authentication required")}, nil
	}
	if req.GetNotificationType() != incoming.NotificationType_NOTIFICATION_TYPE_SHARE_CHANGE_PERMISSION {
		return &incoming.UpdateOCMIncomingShareResponse{Status: status.NewUnimplemented(ctx, nil, "incoming notification update not supported")}, nil
	}
	grant, failure := notificationGrant(ctx, req.GetSenderDomain(), req.GetProviderId(), req.GetSharedResourceType(), req.GetRecipientType())
	if failure != nil {
		return &incoming.UpdateOCMIncomingShareResponse{Status: failure}, nil
	}
	if grant.ResourceType == ocm.SharedResourceType_SHARE_RESOURCE_TYPE_EMBEDDED || grant.RecipientType == ocm.RecipientType_RECIPIENT_TYPE_GROUP {
		return &incoming.UpdateOCMIncomingShareResponse{Status: status.NewUnimplemented(ctx, nil, "permission change requires a user file or folder grant")}, nil
	}
	updater, ok := s.repo.(share.ReceivedWebDAVPermissionUpdater)
	if !ok {
		return &incoming.UpdateOCMIncomingShareResponse{Status: status.NewUnimplemented(ctx, nil, "permission change not supported")}, nil
	}
	if req.GetPermissions() == nil {
		return &incoming.UpdateOCMIncomingShareResponse{Status: status.NewOK(ctx)}, nil
	}
	permissions := proto.CloneOf(req.GetPermissions())
	snapshot := &ocm.SharePermissions{Permissions: permissions, Reshare: permissions.GetAddGrant()}
	permissions.AddGrant = false
	receipt, err := updater.ChangeReceivedWebDAVPermissions(ctx, grant, snapshot)
	result := grantMutationStatus(ctx, receipt, err)
	if result.GetCode() == rpc.Code_CODE_OK && receipt.Changed {
		ocmnotify.PublishGrant(ctx, s.conf.UserEvents.SharePermissionsChanged, receipt.Recipients, s.conf.AllowVerifiedEmptyRecipientIdp)
	}
	return &incoming.UpdateOCMIncomingShareResponse{Status: result}, nil
}

func (s *service) DeleteOCMIncomingShare(ctx context.Context, req *incoming.DeleteOCMIncomingShareRequest) (*incoming.DeleteOCMIncomingShareResponse, error) {
	if req.GetNotificationType() == incoming.NotificationType_NOTIFICATION_TYPE_INVALID && req.GetSenderDomain() == "" && req.GetProviderId() == "" && req.GetCollectionId() == "" {
		return nil, errtypes.NotSupported("not implemented")
	}
	if !isNotificationCaller(ctx) {
		return &incoming.DeleteOCMIncomingShareResponse{Status: status.NewPermissionDenied(ctx, nil, "machine authentication required")}, nil
	}
	// The standard withdrawal has no notification type. A typed collection
	// decline is a different operation and cannot withdraw a file grant.
	if req.GetNotificationType() != incoming.NotificationType_NOTIFICATION_TYPE_INVALID || req.GetCollectionId() != "" || req.GetCollectionShareWith() != nil {
		return &incoming.DeleteOCMIncomingShareResponse{Status: status.NewUnimplemented(ctx, nil, "incoming notification deletion not supported")}, nil
	}
	grant, failure := notificationGrant(ctx, req.GetSenderDomain(), req.GetProviderId(), req.GetSharedResourceType(), req.GetRecipientType())
	if failure != nil {
		return &incoming.DeleteOCMIncomingShareResponse{Status: failure}, nil
	}
	receipt, err := s.repo.WithdrawReceivedGrant(ctx, grant)
	result := grantMutationStatus(ctx, receipt, err)
	if result.GetCode() == rpc.Code_CODE_OK && receipt.Changed &&
		grant.RecipientType != ocm.RecipientType_RECIPIENT_TYPE_GROUP && grant.ResourceType != ocm.SharedResourceType_SHARE_RESOURCE_TYPE_EMBEDDED {
		ocmnotify.PublishGrant(ctx, s.conf.UserEvents.ShareWithdrawn, receipt.Recipients, s.conf.AllowVerifiedEmptyRecipientIdp)
	}
	return &incoming.DeleteOCMIncomingShareResponse{Status: result}, nil
}

func isNotificationCaller(ctx context.Context) bool {
	scopes, _ := appctx.ContextGetScopes(ctx)
	return scopes[scope.MachineScope] != nil
}

func notificationGrant(ctx context.Context, domain, id string, kind ocm.SharedResourceType, recipient ocm.RecipientType) (*share.GrantWithdrawal, *rpc.Status) {
	// The signed HTTP ingress has already checked the complete host and
	// source IP. The standard RPC carries the host, without a peer IP field.
	origin, err := share.CanonicalGrantOrigin(domain)
	if err != nil || !share.SupportedResourceType(kind) {
		return nil, status.NewInvalidArg(ctx, "invalid grant selector")
	}
	if _, err := share.GrantKey(origin, id); err != nil {
		return nil, status.NewInvalidArg(ctx, "invalid grant selector")
	}
	switch recipient {
	case ocm.RecipientType_RECIPIENT_TYPE_INVALID, ocm.RecipientType_RECIPIENT_TYPE_USER, ocm.RecipientType_RECIPIENT_TYPE_GROUP:
	default:
		return nil, status.NewInvalidArg(ctx, "invalid grant recipient type")
	}
	return &share.GrantWithdrawal{Origin: origin, RemoteShareID: id, ResourceType: kind, RecipientType: recipient}, nil
}

func grantMutationStatus(ctx context.Context, receipt *share.ReceivedGrantChangeReceipt, err error) *rpc.Status {
	var unsupported errtypes.NotSupported
	switch {
	case errors.Is(err, share.ErrCommitUnknown), err == nil && receipt == nil:
		return &rpc.Status{Code: rpc.Code_CODE_UNKNOWN, Message: "grant change outcome unknown"}
	case errors.Is(err, share.ErrInvalidGrantIdentity):
		return status.NewInvalidArg(ctx, "invalid grant selector")
	case errors.Is(err, share.ErrTransferInProgress):
		return status.NewConflict(ctx, err, "embedded copy in progress")
	case errors.Is(err, share.ErrReceivedGrantWithoutWebDAV):
		return status.NewFailedPrecondition(ctx, nil, "grant does not carry WebDAV")
	case errors.As(err, &unsupported):
		return status.NewUnimplemented(ctx, nil, "grant change not supported")
	case err != nil:
		return status.NewInternal(ctx, err, "grant change did not complete")
	default:
		return status.NewOK(ctx)
	}
}
