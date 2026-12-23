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
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
)

// canCreate is also true for an Uploader, who may add files but not folders.
func canCreate(p *provider.ResourcePermissions) bool {
	return p.GetCreateContainer() || (p.GetInitiateFileUpload() && !p.GetInitiateFileDownload())
}

// WebDAVPermissionNames returns the OCM names of the rights in p.
func WebDAVPermissionNames(p *provider.ResourcePermissions) []string {
	var names []string
	if p.GetInitiateFileDownload() {
		names = append(names, "read")
	}
	create, update, remove := canCreate(p), p.GetInitiateFileUpload(), p.GetDelete()
	if create && update && remove {
		return append(names, "write")
	}
	if create {
		names = append(names, "create")
	}
	if update {
		names = append(names, "update")
	}
	if remove {
		names = append(names, "delete")
	}
	return names
}

// CheckWebDAVPermissions refuses a folder with only one of create and update,
// because CS3 has a single right for uploading a new file and overwriting one.
// A shared file can only be overwritten. Old shares have no resource type.
func CheckWebDAVPermissions(resourceType ocm.SharedResourceType, p *provider.ResourcePermissions) error {
	create, update := canCreate(p), p.GetInitiateFileUpload()
	if create == update || resourceType == ocm.SharedResourceType_SHARE_RESOURCE_TYPE_INVALID ||
		(update && resourceType == ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE) {
		return nil
	}
	return errtypes.BadRequest("create and update rights of a folder must be the same")
}
