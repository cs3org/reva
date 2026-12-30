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

package shares

import (
	"context"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"google.golang.org/grpc"

	"github.com/cs3org/reva/v3/internal/http/services/owncloud/ocs/conversions"
	"github.com/cs3org/reva/v3/pkg/appctx"
)

type contactGateway struct {
	gateway.GatewayAPIClient
	contact *invitepb.GetAcceptedUserResponse
}

func (g contactGateway) GetAcceptedUser(context.Context, *invitepb.GetAcceptedUserRequest, ...grpc.CallOption) (*invitepb.GetAcceptedUserResponse, error) {
	return g.contact, nil
}

func TestFederatedShareKeepsTheRecipient(t *testing.T) {
	ctx := appctx.ContextSetUser(t.Context(), &userpb.User{Id: &userpb.UserId{OpaqueId: "einstein"}})
	for want, contact := range map[string]*invitepb.GetAcceptedUserResponse{
		"Marie Curie":        {Status: &rpc.Status{Code: rpc.Code_CODE_OK}, RemoteUser: &userpb.User{DisplayName: "Marie Curie"}},
		"marie@peer.example": {Status: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}},
	} {
		sd := &conversions.ShareData{ShareWith: "marie@peer.example"}
		(&Handler{}).mapUserIdsFederatedShare(ctx, contactGateway{contact: contact}, sd)
		if sd.ShareWith != "marie@peer.example" || sd.ShareWithDisplayname != want {
			t.Errorf("got %q, %q, want the address and %q", sd.ShareWith, sd.ShareWithDisplayname, want)
		}
	}
}
