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

package ocmshareprovider

import (
	"context"
	"slices"

	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
)

// notify sends one notification to the peer. Delivery is best effort: a
// failure never undoes the share change, which is already stored.
func (s *service) notify(ctx context.Context, peer string, resourceType ocm.SharedResourceType, b ocmd.ShareStateNotification, stillCurrent func(context.Context) bool) {
	b.SenderDomain = s.conf.ProviderDomain
	b.ResourceType = ocmd.ResourceTypeName(resourceType)
	n, err := b.Build()
	if err == nil {
		n.StillCurrent = stillCurrent
		err = s.notifier.NewNotification(ctx, peer, n)
	}
	if err != nil {
		appctx.GetLogger(ctx).Warn().Err(err).Str("type", b.Type).Str("peer", peer).
			Str("provider_id", b.ProviderID).Msg("not sending OCM notification")
	}
}

func (s *service) notifyUnshared(ctx context.Context, removal *ocm.Share) {
	s.notify(ctx, removal.GetGrantee().GetUserId().GetIdp(), removal.GetSharedResourceType(), ocmd.ShareStateNotification{
		Type:       ocmd.NotificationShareUnshared,
		ProviderID: removal.GetId().GetOpaqueId(),
	}, nil)
}

func (s *service) notifyPermissionChange(ctx context.Context, update *share.ShareUpdate) {
	permissions := wirePermissions(update.After)
	if !update.PermissionsChanged || len(permissions) == 0 {
		return
	}
	id := update.After.GetId()
	s.notify(ctx, update.After.GetGrantee().GetUserId().GetIdp(), update.After.GetSharedResourceType(), ocmd.ShareStateNotification{
		Type:        ocmd.NotificationShareChangePermission,
		ProviderID:  id.GetOpaqueId(),
		Permissions: permissions,
	}, func(ctx context.Context) bool {
		current, err := s.repo.GetShare(ctx, appctx.ContextMustGetUser(ctx), &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: id}})
		if err != nil {
			warnUnreadable(ctx, id.GetOpaqueId(), err)
			return false
		}
		return slices.Equal(permissions, wirePermissions(current))
	})
}

// warnUnreadable logs why a share could not be read again before its
// notification. A share that was removed in the meantime is normal.
func warnUnreadable(ctx context.Context, providerID string, err error) {
	if _, ok := err.(errtypes.IsNotFound); !ok {
		appctx.GetLogger(ctx).Warn().Err(err).Str("provider_id", providerID).Msg("cannot read the share before sending an OCM notification")
	}
}

// wirePermissions returns nil if the share has no WebDAV rights to name. A new
// share only has read and write, but here write would also allow a file editor
// or an uploader to delete.
func wirePermissions(sh *ocm.Share) []string {
	p := share.WebDAVPermissions(sh.GetAccessMethods())
	var names []string
	if p.GetInitiateFileDownload() {
		names = append(names, "read")
	}
	if !p.GetInitiateFileUpload() {
		return names
	}
	if p.GetDelete() {
		return append(names, "write")
	}
	if p.GetCreateContainer() || !p.GetInitiateFileDownload() {
		names = append(names, "create")
	}
	return append(names, "update")
}

// notifyReceivedState tells the sender of a share that the recipient accepted
// or declined it.
func (s *service) notifyReceivedState(ctx context.Context, update *share.ReceivedShareUpdate) {
	received := update.After
	if update.Before.GetState() == received.GetState() {
		return
	}
	var typ string
	switch received.GetState() {
	case ocm.ShareState_SHARE_STATE_ACCEPTED:
		typ = ocmd.NotificationShareAccepted
	case ocm.ShareState_SHARE_STATE_REJECTED:
		typ = ocmd.NotificationShareDeclined
	default:
		return
	}
	// TODO: the state of an embedded share also follows its copy, which can
	// still fail or be started again. It needs its own notifications.
	if slices.ContainsFunc(received.GetProtocols(), func(p *ocm.Protocol) bool { return p.GetEmbeddedOptions() != nil }) {
		return
	}
	s.notify(ctx, received.GetCreator().GetIdp(), received.GetSharedResourceType(), ocmd.ShareStateNotification{
		Type:       typ,
		ProviderID: received.GetRemoteShareId(),
	}, func(ctx context.Context) bool {
		current, err := s.repo.GetReceivedShare(ctx, appctx.ContextMustGetUser(ctx), &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: received.GetId()}})
		if err != nil {
			warnUnreadable(ctx, received.GetRemoteShareId(), err)
			return false
		}
		return current.GetState() == received.GetState()
	})
}
