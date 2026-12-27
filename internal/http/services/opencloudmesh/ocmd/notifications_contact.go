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
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/providerdomain"
	"github.com/cs3org/reva/v3/pkg/service"
)

// handleContactRemoved removes the contact between a user of the sender and one
// of ours. Their shares stay.
func handleContactRemoved(ctx context.Context, n *Notification) error {
	remoteID, remoteHost, err := providerdomain.ParseOCMAddress(n.User.UserID)
	if err != nil || remoteHost != n.SenderDomain {
		return errtypes.BadRequest("the user is not from the sender")
	}
	localID, localHost, err := providerdomain.ParseOCMAddress(n.User.TargetUserID)
	if err != nil {
		return errtypes.BadRequest("invalid target user")
	}
	ctx, err = notificationContext(ctx)
	if err != nil {
		return err
	}
	gw, err := service.Gateway(ctx)
	if err != nil {
		return err
	}
	res, err := gw.DeleteAcceptedUser(ctx, &invitepb.DeleteAcceptedUserRequest{
		RemoteUserId:     &userpb.UserId{OpaqueId: NormalizeRemoteUserID(remoteID, remoteHost), Idp: remoteHost, Type: userpb.UserType_USER_TYPE_FEDERATED},
		LocalUserId:      &userpb.UserId{OpaqueId: localID, Idp: localHost},
		NotificationType: ocmincoming.NotificationType_NOTIFICATION_TYPE_CONTACT_REMOVED,
	})
	return rpcError(res.GetStatus(), err)
}
