// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.

package share

import (
	"strings"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/providerdomain"
)

// GrantPrincipal derives the federated recipient from a stored grant.
// An optional validator can check the original provider before it is canonicalized.
func GrantPrincipal(s *ocm.Share, validateProvider func(string) error) (*userpb.User, error) {
	grantee := s.GetGrantee()
	if grantee == nil || grantee.GetType() != provider.GranteeType_GRANTEE_TYPE_USER {
		return nil, errtypes.InvalidCredentials("ocm share is missing grantee")
	}
	value, ok := grantee.Id.(*provider.Grantee_UserId)
	if !ok || value == nil || value.UserId == nil {
		return nil, errtypes.InvalidCredentials("ocm share is missing grantee")
	}
	providerHost := value.UserId.GetIdp()
	if validateProvider != nil {
		if err := validateProvider(providerHost); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(value.UserId.GetOpaqueId()) == "" {
		return nil, errtypes.InvalidCredentials("ocm share is missing grantee")
	}
	host, err := providerdomain.CanonicalOCMHost(providerHost)
	if err != nil {
		return nil, errtypes.InvalidCredentials("ocm share is missing grantee")
	}
	id := &userpb.UserId{
		OpaqueId: value.UserId.GetOpaqueId(),
		Idp:      host,
		Type:     userpb.UserType_USER_TYPE_FEDERATED,
		TenantId: value.UserId.GetTenantId(),
	}
	return &userpb.User{Id: id, Username: id.OpaqueId}, nil
}
