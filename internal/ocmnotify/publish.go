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

package ocmnotify

import (
	"context"
	"strings"
	"time"

	gatewaypb "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/notifications"
	"github.com/cs3org/reva/v3/pkg/service"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Publish submits one best-effort local notification after an acknowledged effect.
func Publish(ctx context.Context, eventName string, claims []*userpb.UserId) {
	publish(ctx, eventName, claims, false)
}

// PublishGrant allows the incoming share service to opt in to local recipients.
// Contact notifications always require a populated IdP.
func PublishGrant(ctx context.Context, eventName string, claims []*userpb.UserId, allowVerifiedEmptyIDP bool) {
	publish(ctx, eventName, claims, allowVerifiedEmptyIDP)
}

func publish(ctx context.Context, eventName string, claims []*userpb.UserId, allowVerifiedEmptyIDP bool) {
	if strings.TrimSpace(eventName) == "" || len(claims) == 0 {
		return
	}
	scopes, _ := appctx.ContextGetScopes(ctx)
	if scopes[scope.MachineScope] == nil {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// Keep recipient and payload data out of diagnostics.
	log := appctx.GetLogger(ctx).With().Str("event", eventName).Logger()
	gw, err := service.Gateway(ctx)
	if err != nil || gw == nil {
		log.Warn().Err(err).Str("reason", "gateway_unavailable").Msg("OCM effect event not published")
		return
	}

	var invalid, lookupFailed, mismatch, noMail int
	seen := make(map[[3]string]struct{}, len(claims))
	recipients := make([]*userpb.User, 0, len(claims))
	for _, id := range claims {
		if id.GetOpaqueId() == "" || (id.GetIdp() == "" && !allowVerifiedEmptyIDP) || id.GetType() != userpb.UserType_USER_TYPE_PRIMARY {
			invalid++
			continue
		}
		key := [3]string{id.GetIdp(), id.GetOpaqueId(), id.GetTenantId()}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		user := lookupRecipient(ctx, gw, id)
		if user == nil {
			lookupFailed++
			continue
		}
		if !proto.Equal(user.GetId(), id) {
			mismatch++
			continue
		}
		if mail := strings.TrimSpace(user.GetMail()); mail != "" {
			recipients = append(recipients, &userpb.User{Id: id, Mail: mail})
		} else {
			noMail++
		}
	}
	if skipped := invalid + lookupFailed + mismatch + noMail; skipped != 0 {
		log.Warn().Str("reason", "recipients_skipped").Int("eligible", len(recipients)).Int("invalid_claim", invalid).
			Int("lookup_failed", lookupFailed).Int("identity_mismatch", mismatch).Int("no_mail", noMail).Msg("OCM effect event recipients skipped")
	}
	if len(recipients) == 0 {
		return
	}

	event := notifications.EncodeEvent(eventName, recipients, nil)
	res, err := gw.PublishEvent(ctx, &gatewaypb.PublishEventRequest{Event: event})
	switch {
	case err != nil:
		log.Warn().Str("reason", "transport_error").Str("code", status.Code(err).String()).Msg("OCM effect event publish failed")
	case res.GetStatus() == nil:
		log.Warn().Str("reason", "missing_status").Msg("OCM effect event publish failed")
	case res.GetStatus().GetCode() != rpc.Code_CODE_OK:
		log.Warn().Str("reason", "status").Str("code", res.GetStatus().GetCode().String()).Msg("OCM effect event publish failed")
	}
}

func lookupRecipient(ctx context.Context, gw gatewaypb.GatewayAPIClient, id *userpb.UserId) *userpb.User {
	if id.GetIdp() == "" {
		// Use the same local userid claim as grant admission, never a login alias.
		directory, err := service.UserProvider(ctx)
		if err != nil || directory == nil {
			return nil
		}
		res, err := directory.GetUserByClaim(ctx, &userpb.GetUserByClaimRequest{
			Claim: "userid", Value: id.GetOpaqueId(), SkipFetchingUserGroups: true,
		})
		if err != nil || res.GetStatus() == nil || res.GetStatus().GetCode() != rpc.Code_CODE_OK {
			return nil
		}
		return res.GetUser()
	}
	res, err := gw.GetUser(ctx, &userpb.GetUserRequest{UserId: id, SkipFetchingUserGroups: true})
	if err != nil || res.GetStatus() == nil || res.GetStatus().GetCode() != rpc.Code_CODE_OK {
		return nil
	}
	return res.GetUser()
}
