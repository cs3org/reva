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
	"slices"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"google.golang.org/protobuf/proto"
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

// MethodKind identifies the access method used for an OCM login.
type MethodKind uint8

const (
	WebDAV MethodKind = iota + 1
	Webapp
)

// WebappClientID selects the Webapp method for the share identified by the token.
// DAV supplies a share ID consisting of a single path segment.
const WebappClientID = "/webapp"

func (kind MethodKind) permissions(m *ocm.AccessMethod) *provider.ResourcePermissions {
	switch kind {
	case WebDAV:
		return m.GetWebdavOptions().GetPermissions()
	case Webapp:
		return m.GetWebappOptions().GetPermissions()
	}
	return nil
}

// MethodRole reports the role, its name and whether the method is present.
// Older shares can have a method with empty permissions. It has the invalid role.
func MethodRole(s *ocm.Share, kind MethodKind) (authpb.Role, string, bool) {
	if ValidateAccessMethods(s) != nil {
		return authpb.Role_ROLE_INVALID, "invalid", false
	}
	var found, read, write bool
	for _, m := range s.GetAccessMethods() {
		p := kind.permissions(m)
		if p == nil {
			continue
		}
		found = true
		write = write || p.InitiateFileUpload
		read = read || (kind == WebDAV && p.InitiateFileDownload) || (kind == Webapp && p.Stat)
	}
	if write {
		return authpb.Role_ROLE_EDITOR, "editor", true
	}
	if read {
		return authpb.Role_ROLE_VIEWER, "viewer", true
	}
	return authpb.Role_ROLE_INVALID, "invalid", found
}

// ForMethod returns a copy of the share with only the requested access methods.
func ForMethod(s *ocm.Share, kind MethodKind) *ocm.Share {
	scoped := proto.CloneOf(s)
	scoped.AccessMethods = slices.DeleteFunc(scoped.AccessMethods, func(m *ocm.AccessMethod) bool {
		return kind.permissions(m) == nil
	})
	return scoped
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
