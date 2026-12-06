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
	"net/url"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	incoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/providerdomain"
	"github.com/cs3org/reva/v3/pkg/service"
)

func (h *notifHandler) handleContactRemoval(ctx context.Context, n *Notification) error {
	ingress, ok := ctx.Value(verifiedNotificationKey{}).(verifiedNotification)
	if !ok {
		return errtypes.PermissionDenied("verified signature required")
	}
	if n.User == nil {
		return errtypes.BadRequest("invalid contact selector")
	}
	actorID, actorHost, err := providerdomain.ParseOCMAddress(n.User.UserID)
	if err != nil || actorHost != ingress.senderDomain {
		return errtypes.BadRequest("invalid contact actor")
	}
	targetID, targetHost, err := providerdomain.ParseOCMAddress(n.User.TargetUserID)
	if err != nil {
		return errtypes.BadRequest("invalid contact target")
	}
	localEndpoint, err := url.Parse(h.endpoint)
	if err != nil {
		return errtypes.InternalError("local OCM endpoint is invalid")
	}
	localHost, err := providerdomain.CanonicalOCMHost(localEndpoint.Host)
	if err != nil || targetHost != localHost {
		return errtypes.BadRequest("invalid contact target host")
	}
	machineCtx, err := notificationMachineContext(ctx)
	if err != nil {
		return err
	}
	gw, err := service.Gateway(machineCtx)
	if err != nil {
		return err
	}
	res, err := gw.DeleteAcceptedUser(machineCtx, &invitepb.DeleteAcceptedUserRequest{
		RemoteUserId:     &userpb.UserId{OpaqueId: actorID, Idp: actorHost, Type: userpb.UserType_USER_TYPE_FEDERATED},
		LocalUserId:      &userpb.UserId{OpaqueId: targetID, Idp: targetHost},
		NotificationType: incoming.NotificationType_NOTIFICATION_TYPE_CONTACT_REMOVED,
	})
	return notificationEffectResult(res.GetStatus(), err)
}
