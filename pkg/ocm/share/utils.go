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
	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
)

// Defaults for webapp shares created by this server, according to
// the OCM specifications: the webapp protocol requires non-empty
// requirements (including `must-exchange-token`) and targets.
var (
	DefaultWebappRequirements = []string{"must-exchange-token"}
	DefaultWebappTargets      = []string{"blank"}
)

// ValidateAccessMethods rejects a share without access methods, or with one that
// has no options or permissions. Stored shares can lack them.
func ValidateAccessMethods(s *ocm.Share) error {
	if len(s.GetAccessMethods()) == 0 {
		return errtypes.InvalidCredentials("ocm share has no access methods")
	}
	malformed := errtypes.InvalidCredentials("malformed ocm share access method")
	for _, m := range s.GetAccessMethods() {
		if m == nil || m.Term == nil {
			return malformed
		}
		switch v := m.Term.(type) {
		case *ocm.AccessMethod_WebdavOptions:
			if v == nil || v.WebdavOptions.GetPermissions() == nil {
				return malformed
			}
		case *ocm.AccessMethod_WebappOptions:
			if v == nil || v.WebappOptions.GetPermissions() == nil {
				return malformed
			}
		}
	}
	return nil
}

// GetRole derives the auth role (and its string form) granted by an OCM share.
// It assumes all access methods carry consistent permissions and inspects the first match.
// One malformed method makes the role invalid, so that the order of the methods does not
// decide if the share is usable. The OCM logins refuse a malformed share before that, but
// accept valid methods with empty permissions: older shares can have them.
func GetRole(s *ocm.Share) (authpb.Role, string) {
	if ValidateAccessMethods(s) != nil {
		return authpb.Role_ROLE_INVALID, "invalid"
	}
	for _, m := range s.GetAccessMethods() {
		switch v := m.Term.(type) {
		case *ocm.AccessMethod_WebdavOptions:
			p := v.WebdavOptions.Permissions
			if p.InitiateFileUpload {
				return authpb.Role_ROLE_EDITOR, "editor"
			}
			if p.InitiateFileDownload {
				return authpb.Role_ROLE_VIEWER, "viewer"
			}
		case *ocm.AccessMethod_WebappOptions:
			p := v.WebappOptions.Permissions
			if p.InitiateFileUpload {
				return authpb.Role_ROLE_EDITOR, "editor"
			}
			if p.Stat {
				return authpb.Role_ROLE_VIEWER, "viewer"
			}
		}
	}
	return authpb.Role_ROLE_INVALID, "invalid"
}

// NewWebDAVProtocol is an abstraction for creating a WebDAV protocol.
func NewWebDAVProtocol(uri, sharedSecret string, perms *ocm.SharePermissions, accTypes []ocm.AccessType, reqs []string) *ocm.Protocol {
	return &ocm.Protocol{
		Term: &ocm.Protocol_WebdavOptions{
			WebdavOptions: &ocm.WebDAVProtocol{
				Uri:          uri,
				SharedSecret: sharedSecret,
				Permissions:  perms,
				AccessTypes:  accTypes,
				Requirements: reqs,
			},
		},
	}
}

// NewWebappProtocol is an abstraction for creating a Webapp protocol.
func NewWebappProtocol(uri, sharedSecret string, perms *provider.ResourcePermissions, reqs, targets []string, appIconHint string, apps []*ocm.WebappApp) *ocm.Protocol {
	return &ocm.Protocol{
		Term: &ocm.Protocol_WebappOptions{
			WebappOptions: &ocm.WebappProtocol{
				Uri:              uri,
				SharedSecret:     sharedSecret,
				SharePermissions: perms,
				Requirements:     reqs,
				Targets:          targets,
				AppIconHint:      appIconHint,
				Apps:             apps,
			},
		},
	}
}

// NewEmbeddedProtocol is an abstraction for creating an OCM embedded protocol.
func NewEmbeddedProtocol(payload string) *ocm.Protocol {
	return &ocm.Protocol{
		Term: &ocm.Protocol_EmbeddedOptions{
			EmbeddedOptions: &ocm.EmbeddedProtocol{
				Payload: payload,
			},
		},
	}
}

// NewWebDavAccessMethod is an abstraction for creating a WebDAV access method,
// which is the protocol used by remote users to access an OCM share.
func NewWebDavAccessMethod(perms *provider.ResourcePermissions, accTypes []ocm.AccessType, reqs []string) *ocm.AccessMethod {
	return &ocm.AccessMethod{
		Term: &ocm.AccessMethod_WebdavOptions{
			WebdavOptions: &ocm.WebDAVAccessMethod{
				Permissions:  perms,
				AccessTypes:  accTypes,
				Requirements: reqs,
			},
		},
	}
}

// NewWebappAccessMethod is an abstraction for creating a Webapp access method,
// which is the protocol used by remote users to access an OCM share.
func NewWebappAccessMethod(perms *provider.ResourcePermissions, reqs []string) *ocm.AccessMethod {
	return &ocm.AccessMethod{
		Term: &ocm.AccessMethod_WebappOptions{
			WebappOptions: &ocm.WebappAccessMethod{
				Permissions:  perms,
				Requirements: reqs,
			},
		},
	}
}
