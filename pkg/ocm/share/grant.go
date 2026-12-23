// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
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
	"context"

	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
)

// ErrInvalidGrant is returned for a grant that cannot name a received share.
var ErrInvalidGrant = errtypes.BadRequest("invalid grant")

// Grant names the shares that a provider sent with one share ID.
type Grant struct {
	// Origin is the host of the provider that sent the share.
	Origin        string
	RemoteShareID string
	ResourceType  ocm.SharedResourceType
	// RecipientType is optional.
	RecipientType ocm.RecipientType
}

// GrantReceiver is implemented by the stores that can apply the changes a
// provider announces. Both methods only touch shares that have not expired and
// report whether they changed any.
type GrantReceiver interface {
	WithdrawReceivedGrant(ctx context.Context, g *Grant) (bool, error)
	// ChangeReceivedWebDAVPermissions also changes the rights of a web app that
	// comes with the share. It returns errtypes.NotSupported if the share is
	// embedded or its WebDAV rights cannot be kept exactly.
	ChangeReceivedWebDAVPermissions(ctx context.Context, g *Grant, p *ocm.SharePermissions) (bool, error)
}
