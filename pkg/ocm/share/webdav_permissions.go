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
	"context"
	"errors"
	"slices"

	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"google.golang.org/protobuf/proto"
)

// ParseWebDAVPermissions translates one explicit WebDAV wire permission set.
func ParseWebDAVPermissions(names []string) (*ocm.SharePermissions, error) {
	return ParseWebDAVPermissionsForResource(ocm.SharedResourceType_SHARE_RESOURCE_TYPE_INVALID, names)
}

// ParseWebDAVPermissionsForResource translates a wire snapshot for the given resource type.
func ParseWebDAVPermissionsForResource(resourceType ocm.SharedResourceType, names []string) (*ocm.SharePermissions, error) {
	var read, create, update, deleteResource, reshare bool
	for _, name := range names {
		switch name {
		case "read":
			read = true
		case "write":
			create, update, deleteResource = true, true, true
		case "create":
			create = true
		case "update":
			update = true
		case "delete":
			deleteResource = true
		case "share":
			reshare = true
		case "view":
			return nil, errtypes.NotSupported("Webapp permission in a WebDAV snapshot")
		default:
			return nil, errtypes.BadRequest("invalid WebDAV permission")
		}
	}
	if !WebDAVUploadRepresentable(resourceType, create, update) {
		return nil, errtypes.NotSupported("asymmetric WebDAV file upload permissions")
	}
	return &ocm.SharePermissions{
		Permissions: &provider.ResourcePermissions{
			GetPath:              read || deleteResource || create || update,
			Stat:                 read || deleteResource || create || update,
			ListContainer:        read,
			InitiateFileDownload: read,
			InitiateFileUpload:   update,
			CreateContainer:      create,
			Delete:               deleteResource,
			DeleteContainer:      deleteResource,
		},
		Reshare: reshare,
	}, nil
}

// WebDAVUploadRepresentable distinguishes overwriting a single shared file
// from folder upload, which cannot separate creating from overwriting children.
func WebDAVUploadRepresentable(resourceType ocm.SharedResourceType, create, update bool) bool {
	return create == update || resourceType == ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE && update
}

// CheckWebDAVRepresentable refuses a WebDAV grant that the stores cannot keep
// as asked. Create calls it before the peer hears of the share, update calls it
// under the stored kind, and both stores call it before they write, so one rule
// decides everywhere. Only the native roles may carry what a role mask holds
// and the wire cannot say: Move and Uploader, and Manager with its share right.
func CheckWebDAVRepresentable(resourceType ocm.SharedResourceType, p *provider.ResourcePermissions) error {
	if p == nil {
		return nil
	}
	names := WebDAVPermissionNames(p, false)
	// A native role must match exactly: extra Move, container delete or share right is not the role.
	native := func(r *permissions.Role) bool { return proto.Equal(p, r.CS3ResourcePermissions()) }
	editor := permissions.NewEditorRole().CS3ResourcePermissions()
	switch {
	case p.GetAddGrant() && !native(permissions.NewManagerRole()):
		return errtypes.BadRequest("a share cannot grant the share right")
	case p.GetMove() && (!slices.Equal(names, WebDAVPermissionNames(editor, false)) || p.GetDeleteContainer() != editor.GetDeleteContainer()):
		return errtypes.BadRequest("move belongs to the Editor and Manager roles only")
	// Old rows can lack a type. They keep working as they did.
	case resourceType == ocm.SharedResourceType_SHARE_RESOURCE_TYPE_INVALID,
		WebDAVUploadRepresentable(resourceType, p.GetCreateContainer(), p.GetInitiateFileUpload()),
		native(permissions.NewUploaderRole()):
		return nil
	}
	return errtypes.BadRequest("a folder share must grant create and update together")
}

// WebDAVPermissionNames serializes WebDAV rights without promoting a subset to write.
func WebDAVPermissionNames(p *provider.ResourcePermissions, reshare bool) []string {
	out := []string{}
	if p.GetInitiateFileDownload() {
		out = append(out, "read")
	}
	create, update, deleteResource := p.GetCreateContainer(), p.GetInitiateFileUpload(), p.GetDelete()
	if create && update && deleteResource {
		out = append(out, "write")
	} else {
		if create {
			out = append(out, "create")
		}
		if update {
			out = append(out, "update")
		}
		if deleteResource {
			out = append(out, "delete")
		}
	}
	if reshare {
		out = append(out, "share")
	}
	return out
}

// SameWebDAVOperations compares the operations represented by the wire
// vocabulary. The live provider can also have native MOVE authority, and
// a received grant can store an independent container-delete bit.
func SameWebDAVOperations(a, b *provider.ResourcePermissions) bool {
	return a.GetGetPath() == b.GetGetPath() &&
		a.GetStat() == b.GetStat() &&
		a.GetListContainer() == b.GetListContainer() &&
		a.GetInitiateFileDownload() == b.GetInitiateFileDownload() &&
		a.GetInitiateFileUpload() == b.GetInitiateFileUpload() &&
		a.GetCreateContainer() == b.GetCreateContainer() &&
		a.GetDelete() == b.GetDelete()
}

// ErrReceivedGrantWithoutWebDAV means the active grant lacks the requested protocol.
var ErrReceivedGrantWithoutWebDAV = errors.New("active received grant does not carry WebDAV")

// ReceivedWebDAVPermissionUpdater is supported by repositories with atomic
// updates to an unambiguous active received WebDAV grant.
type ReceivedWebDAVPermissionUpdater interface {
	ChangeReceivedWebDAVPermissions(context.Context, *GrantWithdrawal, *ocm.SharePermissions) (*ReceivedGrantChangeReceipt, error)
}
