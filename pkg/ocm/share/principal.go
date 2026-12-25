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

package share

import (
	"strings"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/providerdomain"
)

// GrantPrincipal returns the federated recipient of a stored share, unless the share is expired.
// It sets no username: storage drivers would look for a local home under that name.
// The host keeps its stored spelling, because the share lookup compares it exactly.
func GrantPrincipal(s *ocm.Share) (*userpb.User, error) {
	grantee, ok := s.GetGrantee().GetId().(*provider.Grantee_UserId)
	if !ok || grantee == nil || s.Grantee.Type != provider.GranteeType_GRANTEE_TYPE_USER {
		return nil, errtypes.InvalidCredentials("ocm share is missing grantee")
	}
	id := grantee.UserId
	if strings.TrimSpace(id.GetOpaqueId()) == "" {
		return nil, errtypes.InvalidCredentials("ocm share is missing grantee")
	}
	if _, err := providerdomain.CanonicalOCMHost(id.GetIdp()); err != nil {
		return nil, errtypes.InvalidCredentials("ocm share is missing grantee")
	}
	// Shares without an expiration can have a zero date.
	if exp := s.GetExpiration().GetSeconds(); exp != 0 && exp <= uint64(time.Now().Unix()) {
		return nil, errtypes.InvalidCredentials("ocm share is expired")
	}
	return &userpb.User{
		Id: &userpb.UserId{
			OpaqueId: id.OpaqueId,
			Idp:      id.Idp,
			TenantId: id.TenantId,
			Type:     userpb.UserType_USER_TYPE_FEDERATED,
		},
	}, nil
}
