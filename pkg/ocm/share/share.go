// Copyright 2018-2024 CERN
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
	"context"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"google.golang.org/genproto/protobuf/field_mask"
	"google.golang.org/protobuf/proto"
)

// Repository is the interface that manipulates the OCM shares repository.
type Repository interface {
	// GenerateID generates a unique ID for a new share, so that the share can
	// be referenced (e.g. in the payload sent to the remote OCM server) before
	// it is persisted with StoreShare.
	GenerateID(ctx context.Context) (*ocm.ShareId, error)

	// StoreShare stores a share. The share must carry an ID pre-generated with
	// GenerateID, under which it is stored.
	StoreShare(ctx context.Context, share *ocm.Share) (*ocm.Share, error)

	// GetShare gets the information for a share by the given ref.
	GetShare(ctx context.Context, user *userpb.User, ref *ocm.ShareReference) (*ocm.Share, error)

	// DeleteShare deletes the share pointed by ref and returns what was removed.
	DeleteShare(ctx context.Context, user *userpb.User, ref *ocm.ShareReference) (*ocm.Share, error)

	// UpdateShare updates the mode of the given share.
	UpdateShare(ctx context.Context, user *userpb.User, ref *ocm.ShareReference, f ...*ocm.UpdateOCMShareRequest_UpdateField) (*ShareUpdate, error)

	// ListShares returns the shares created by the user. If md is provided is not nil,
	// it returns only shares attached to the given resource.
	ListShares(ctx context.Context, user *userpb.User, filters []*ocm.ListOCMSharesRequest_Filter) ([]*ocm.Share, error)

	// StoreReceivedShare stores a received share.
	StoreReceivedShare(ctx context.Context, share *ocm.ReceivedShare) (*ocm.ReceivedShare, error)

	// ListReceivedShares returns the list of shares the user has access.
	ListReceivedShares(ctx context.Context, user *userpb.User, filters []*ocm.ListReceivedOCMSharesRequest_Filter) ([]*ocm.ReceivedShare, error)

	// GetReceivedShare returns the information for a received share the user has access.
	GetReceivedShare(ctx context.Context, user *userpb.User, ref *ocm.ShareReference) (*ocm.ReceivedShare, error)

	// UpdateReceivedShare updates the received share with share state.
	UpdateReceivedShare(ctx context.Context, user *userpb.User, share *ocm.ReceivedShare, fieldMask *field_mask.FieldMask) (*ReceivedShareUpdate, error)

	// WithdrawReceivedGrant removes matching shares, including expired ones.
	WithdrawReceivedGrant(ctx context.Context, g *Grant) error

	// ChangeReceivedWebDAVPermissions replaces only WebDAV rights on matching active shares.
	// It returns errtypes.NotSupported if the rights cannot be stored exactly.
	ChangeReceivedWebDAVPermissions(ctx context.Context, g *Grant, p *ocm.SharePermissions) error

	// GetEmbeddedPayload returns the RO-Crate JSON payload carried by the embedded
	// protocol of a received share, or an empty string if the share carries no
	// embedded protocol. It is used to drive the background transfer of embedded
	// share contents.
	GetEmbeddedPayload(ctx context.Context, user *userpb.User, share *ocm.ReceivedShare) (string, error)
}

// ShareUpdate is an updated outgoing share.
type ShareUpdate struct {
	After *ocm.Share
	// PermissionsChanged tells if the stored WebDAV rights differ from before.
	PermissionsChanged bool
}

// ReceivedShareUpdate is an updated received share.
type ReceivedShareUpdate struct {
	Before *ocm.ReceivedShare
	After  *ocm.ReceivedShare
}

// Grant names the shares that a provider sent with one share ID.
// A grant without a matching share is not an error.
type Grant struct {
	// Origin is the host of the provider that sent the share.
	Origin        string
	RemoteShareID string
	ResourceType  ocm.SharedResourceType
	// RecipientType is optional.
	RecipientType ocm.RecipientType
}

// PermissionsChanged compares the WebDAV rights of the access methods. The
// notification to the peer names no others.
func PermissionsChanged(before, after []*ocm.AccessMethod) bool {
	return !proto.Equal(WebDAVPermissions(before), WebDAVPermissions(after))
}

// WebDAVPermissions returns nil if there is no WebDAV method.
func WebDAVPermissions(methods []*ocm.AccessMethod) *provider.ResourcePermissions {
	for _, m := range methods {
		if o := m.GetWebdavOptions(); o != nil {
			return o.GetPermissions()
		}
	}
	return nil
}

// ParseWebDAVPermissions returns the rights with these OCM names. The right to
// share is AddGrant.
func ParseWebDAVPermissions(names []string) (*provider.ResourcePermissions, error) {
	p := &provider.ResourcePermissions{}
	for _, name := range names {
		switch name {
		case "read":
			p.InitiateFileDownload, p.ListContainer = true, true
		case "create":
			p.CreateContainer = true
		case "update":
			p.InitiateFileUpload = true
		case "delete":
			p.Delete, p.DeleteContainer = true, true
		case "write":
			p.CreateContainer, p.InitiateFileUpload, p.Delete, p.DeleteContainer = true, true, true, true
		case "share":
			p.AddGrant = true
			continue
		default:
			return nil, errtypes.NotSupported("WebDAV permission not supported")
		}
		p.Stat, p.GetPath = true, true
	}
	return p, nil
}

// ResourceIDFilter is an abstraction for creating filter by resource id.
func ResourceIDFilter(id *provider.ResourceId) *ocm.ListOCMSharesRequest_Filter {
	return &ocm.ListOCMSharesRequest_Filter{
		Type: ocm.ListOCMSharesRequest_Filter_TYPE_RESOURCE_ID,
		Term: &ocm.ListOCMSharesRequest_Filter_ResourceId{
			ResourceId: id,
		},
	}
}

// ErrShareAlreadyExisting is the error returned when the share already exists
// for the 3-tuple consisting of (owner, resource, grantee).
var ErrShareAlreadyExisting = errtypes.AlreadyExists("share already exists")

// ErrShareNotFound is the error returned where the share does not exist.
var ErrShareNotFound = errtypes.NotFound("share not found")
