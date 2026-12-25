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

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmincoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/rgrpc/status"
	"github.com/cs3org/reva/v3/pkg/service"
)

// handleGrantNotification applies a change that the server of the sender made
// to a share. The signature of that server was checked before.
func handleGrantNotification(ctx context.Context, n *Notification) error {
	var recipientType ocm.RecipientType
	switch n.ShareType {
	case "":
	case "user":
		recipientType = ocm.RecipientType_RECIPIENT_TYPE_USER
	case "group":
		recipientType = ocm.RecipientType_RECIPIENT_TYPE_GROUP
	default:
		return errtypes.BadRequest("invalid share type")
	}

	ctx, err := notificationContext(ctx)
	if err != nil {
		return err
	}
	gw, err := service.Gateway(ctx)
	if err != nil {
		return err
	}

	if n.Type == NotificationShareUnshared {
		res, err := gw.DeleteOCMIncomingShare(ctx, &ocmincoming.DeleteOCMIncomingShareRequest{
			SenderDomain:       n.SenderDomain,
			ProviderId:         n.File.ProviderID,
			SharedResourceType: ParseResourceType(n.ResourceType),
			RecipientType:      recipientType,
		})
		return rpcError(res.GetStatus(), err)
	}

	if n.File.Permissions == nil {
		// Only an empty list takes all rights away.
		return nil
	}
	permissions, err := share.ParseWebDAVPermissions(n.File.Permissions)
	if err != nil {
		return err
	}
	res, err := gw.UpdateOCMIncomingShare(ctx, &ocmincoming.UpdateOCMIncomingShareRequest{
		NotificationType:   ocmincoming.NotificationType_NOTIFICATION_TYPE_SHARE_CHANGE_PERMISSION,
		SenderDomain:       n.SenderDomain,
		ProviderId:         n.File.ProviderID,
		SharedResourceType: ParseResourceType(n.ResourceType),
		RecipientType:      recipientType,
		Permissions:        permissions,
	})
	return rpcError(res.GetStatus(), err)
}

// notificationContext lets Reva call its own services, because there is no user
// in a notification.
func notificationContext(ctx context.Context) (context.Context, error) {
	return scope.ContextWithMachineScope(appctx.ContextSetUser(ctx, &userpb.User{Id: &userpb.UserId{OpaqueId: "ocm-notification-service"}}))
}

// rpcError returns the error of a call, which can also be in its status.
func rpcError(st *rpc.Status, err error) error {
	if err == nil && st.GetCode() != rpc.Code_CODE_OK {
		return status.NewErrtypeFromStatus(st)
	}
	return err
}
