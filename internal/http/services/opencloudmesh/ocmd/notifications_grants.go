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

package ocmd

import (
	"context"
	"errors"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	incoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/service"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func handleGrantNotification(ctx context.Context, n *Notification) error {
	ingress, ok := ctx.Value(verifiedNotificationKey{}).(verifiedNotification)
	if !ok {
		return errNotificationSignatureRequired
	}
	if n.File == nil {
		return errtypes.BadRequest("missing notification grant selector")
	}
	var kind ocm.SharedResourceType
	switch n.ResourceType {
	case "file":
		kind = ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE
	case "folder":
		kind = ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER
	case "ro-crate":
		kind = ocm.SharedResourceType_SHARE_RESOURCE_TYPE_EMBEDDED
	default:
		return errtypes.BadRequest("invalid grant resource type")
	}
	var recipient ocm.RecipientType
	switch n.ShareType {
	case "":
	case "user":
		recipient = ocm.RecipientType_RECIPIENT_TYPE_USER
	case "group":
		recipient = ocm.RecipientType_RECIPIENT_TYPE_GROUP
	default:
		return errtypes.BadRequest("invalid grant recipient type")
	}

	machineCtx, err := notificationMachineContext(ctx)
	if err != nil {
		return err
	}
	gw, err := service.Gateway(machineCtx)
	if err != nil {
		return err
	}
	switch n.Type {
	case NotificationShareUnshared:
		res, err := gw.DeleteOCMIncomingShare(machineCtx, &incoming.DeleteOCMIncomingShareRequest{
			SenderDomain: ingress.senderDomain, ProviderId: n.File.ProviderID,
			SharedResourceType: kind, RecipientType: recipient,
		})
		if err == nil && res.GetStatus().GetCode() == rpc.Code_CODE_ABORTED {
			return errNotificationCopyInProgress
		}
		return notificationEffectResult(res.GetStatus(), err)
	case NotificationShareChangePermission:
		var permissions *provider.ResourcePermissions
		if n.File.Permissions != nil {
			snapshot, err := share.ParseWebDAVPermissionsForResource(kind, n.File.Permissions)
			if err != nil {
				return err
			}
			permissions = snapshot.Permissions
			permissions.AddGrant = snapshot.Reshare
		}
		res, err := gw.UpdateOCMIncomingShare(machineCtx, &incoming.UpdateOCMIncomingShareRequest{
			NotificationType: incoming.NotificationType_NOTIFICATION_TYPE_SHARE_CHANGE_PERMISSION,
			SenderDomain:     ingress.senderDomain, ProviderId: n.File.ProviderID,
			SharedResourceType: kind, RecipientType: recipient, Permissions: permissions,
		})
		return notificationEffectResult(res.GetStatus(), err)
	default:
		return errtypes.NotSupported("grant notification not supported")
	}
}

func notificationMachineContext(ctx context.Context) (context.Context, error) {
	ctx = appctx.ContextSetUser(ctx, &userpb.User{Id: &userpb.UserId{OpaqueId: "ocm-notification-service"}})
	ctx = appctx.ContextSetScopes(ctx, nil)
	return scope.ContextWithMachineScope(ctx)
}

func notificationEffectResult(result *rpc.Status, err error) error {
	if grpcstatus.Code(err) == codes.Unimplemented {
		return errtypes.NotSupported("notification effect not supported")
	}
	if err != nil {
		return err
	}
	if result == nil {
		return errors.New("missing notification effect status")
	}
	switch result.GetCode() {
	case rpc.Code_CODE_OK:
		return nil
	case rpc.Code_CODE_UNIMPLEMENTED, rpc.Code_CODE_FAILED_PRECONDITION:
		return errtypes.NotSupported("notification effect not supported")
	case rpc.Code_CODE_PERMISSION_DENIED:
		return errNotificationEffectDenied
	case rpc.Code_CODE_INVALID_ARGUMENT:
		return errtypes.BadRequest("invalid notification effect selector")
	default:
		// An unauthenticated RPC concerns the local service. The peer has already signed.
		return errors.New("notification effect did not complete")
	}
}
