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

// Package ocmexchangedtoken validates exchanged JWTs for OCM access.
// The JWT names the user and one share. The rights come from the share as it is
// now, which is read through the gateway on each request.
//
// The protected gateway must accept the exchanged credential for the share lookup.
// During rollout, check that it accepts credentials issued before the upgrade.
package ocmexchangedtoken

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth"
	"github.com/cs3org/reva/v3/pkg/auth/manager/registry"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	ocmshare "github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/token"
	tokenregistry "github.com/cs3org/reva/v3/pkg/token/manager/registry"
	"github.com/cs3org/reva/v3/pkg/utils"
	"github.com/cs3org/reva/v3/pkg/utils/cfg"
	"github.com/pkg/errors"
	"google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"
)

func init() {
	registry.Register("ocmexchangedtoken", New)
}

type manager struct {
	tokenmgr token.Manager
}

type config struct {
	TokenManager  string                    `mapstructure:"token_manager"`
	TokenManagers map[string]map[string]any `mapstructure:"token_managers"`
}

func (c *config) ApplyDefaults() {
	if c.TokenManager == "" {
		c.TokenManager = "jwt"
	}
}

// New creates a new ocmexchangedtoken authentication manager.
func New(ctx context.Context, m map[string]any) (auth.Manager, error) {
	var c config
	if err := cfg.Decode(m, &c); err != nil {
		return nil, errors.Wrap(err, "ocmexchangedtoken: error decoding config")
	}

	tokenmgr, err := getTokenManager(c.TokenManager, c.TokenManagers)
	if err != nil {
		return nil, err
	}

	return &manager{tokenmgr: tokenmgr}, nil
}

func (m *manager) Configure(ml map[string]any) error {
	return nil
}

// Authenticate validates an exchanged JWT and returns the embedded user, with
// a scope made from the current share. The owner can change or remove a share
// while the token is valid, thus each request reads the share again.
// It does NOT call GetAcceptedUser -- the user is already in the JWT claims.
func (m *manager) Authenticate(ctx context.Context, clientID, bearerToken string) (*userpb.User, map[string]*authpb.Scope, error) {
	user, scopes, err := m.tokenmgr.DismantleToken(ctx, bearerToken)
	if err != nil {
		return nil, nil, errtypes.InvalidCredentials("invalid exchanged token")
	}

	ocmShares, err := scope.GetOCMSharesFromScopes(scopes)
	// The user has a single role, and a bare-root request (e.g. PROPFIND /dav/ocm/)
	// names no share. Both are ambiguous with more than one share.
	if err != nil || len(ocmShares) != 1 {
		return nil, nil, errtypes.InvalidCredentials("exchanged token requires exactly one OCM share scope")
	}
	granted := ocmShares[0]
	id := granted.GetId().GetOpaqueId()

	// The new scope replaces the old one by key. Under another key the old role would stay.
	if _, ok := scopes["ocmshare:"+id]; !ok || strings.TrimSpace(id) == "" {
		return nil, nil, errtypes.InvalidCredentials("malformed OCM share scope in exchanged token")
	}
	kind := ocmshare.WebDAV
	if clientID == ocmshare.WebappClientID {
		kind = ocmshare.Webapp
	} else if clientID != "" && clientID != id {
		return nil, nil, errtypes.InvalidCredentials("scope mismatch for share " + clientID)
	}
	// An app launch opens the share that the user entry names.
	if launch, ok := user.GetOpaque().GetMap()["ocm-share-id"]; ok && string(launch.GetValue()) != id {
		return nil, nil, errtypes.InvalidCredentials("launch share does not match the OCM share scope")
	}

	return currentShare(ctx, bearerToken, user, scopes, granted, kind)
}

func currentShare(ctx context.Context, bearerToken string, user *userpb.User, scopes map[string]*authpb.Scope, granted *ocm.Share, kind ocmshare.MethodKind) (*userpb.User, map[string]*authpb.Scope, error) {
	gw, err := service.Gateway(ctx)
	if err != nil {
		return nil, nil, err
	}

	// Read the share as the token holder. The repository gives a share only to its parties.
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Set(appctx.TokenHeader, bearerToken)
	ctx = metadata.NewOutgoingContext(appctx.ContextSetToken(ctx, bearerToken), md)

	id := granted.GetId().GetOpaqueId()
	res, err := gw.GetOCMShare(ctx, &ocm.GetOCMShareRequest{
		Ref: &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: granted.GetId()}},
	})
	switch {
	case err != nil:
		// The message can contain internal details, so only the code is kept.
		return nil, nil, errtypes.InternalError("reading ocm share " + id + ": " + grpcstatus.Code(err).String())
	case res.GetStatus().GetCode() == rpc.Code_CODE_NOT_FOUND:
		return nil, nil, errtypes.InvalidCredentials("ocm share " + id + " no longer exists")
	case res.GetStatus().GetCode() != rpc.Code_CODE_OK:
		return nil, nil, errtypes.InternalError("reading ocm share " + id + ": " + res.GetStatus().GetCode().String())
	}
	live := res.GetShare()
	if live.GetId().GetOpaqueId() != id || !utils.ResourceIDEqual(live.GetResourceId(), granted.GetResourceId()) {
		return nil, nil, errtypes.InvalidCredentials("ocm share " + id + " no longer matches the token")
	}
	// The repository also gives the share to its owner and creator, and SQL compares
	// them without the provider. Thus a successful read does not prove the grantee.
	if !utils.UserEqual(live.GetGrantee().GetUserId(), user.GetId()) {
		return nil, nil, errtypes.InvalidCredentials("ocm share " + id + " is not granted to the token user")
	}
	if len(live.GetAccessMethods()) == 0 {
		return nil, nil, errtypes.InvalidCredentials("ocm share has no access methods")
	}
	for _, m := range live.GetAccessMethods() {
		if err := ocmshare.ValidateAccessMethod(m); err != nil {
			return nil, nil, err
		}
	}
	role, roleStr, found := ocmshare.MethodRole(live, kind)
	if !found {
		if kind == ocmshare.Webapp {
			return nil, nil, errtypes.NotFound("ocm share has no webapp method")
		}
		return nil, nil, errtypes.InvalidCredentials("ocm share has no WebDAV method")
	}

	scoped := ocmshare.ForMethod(live, kind)
	if kind == ocmshare.Webapp && role == authpb.Role_ROLE_EDITOR {
		for _, method := range live.GetAccessMethods() {
			if permissions.IsExactFileEditor(method.GetWebdavOptions().GetPermissions()) ||
				permissions.IsExactFileEditor(method.GetWebappOptions().GetPermissions()) {
				scoped.AccessMethods[0].GetWebappOptions().Permissions = permissions.NewFileEditorRole().CS3ResourcePermissions()
				break
			}
		}
		// The Webapp rows have no delete, create or move right. The scope signs them
		// as the app method alone: from the WebDAV method when there is one, else as
		// an app editor had them before. The File Editor has none of them.
		app := scoped.AccessMethods[0].GetWebappOptions().GetPermissions()
		switch i := slices.IndexFunc(live.GetAccessMethods(), func(m *ocm.AccessMethod) bool { return m.GetWebdavOptions() != nil }); {
		case permissions.IsExactFileEditor(app):
		case i >= 0:
			dav := live.GetAccessMethods()[i].GetWebdavOptions().GetPermissions()
			app.Delete, app.CreateContainer, app.Move = dav.GetDelete(), dav.GetCreateContainer(), dav.GetMove()
		default:
			app.Delete, app.CreateContainer, app.Move = true, true, true
		}
	}
	current, err := scope.AddCodeFlowOCMShareScope(scoped, role, maps.Clone(scopes))
	if err != nil {
		return nil, nil, err
	}

	// The storage drivers and WOPI read the role from the user.
	if user.Opaque == nil {
		user.Opaque = &types.Opaque{}
	}
	if user.Opaque.Map == nil {
		user.Opaque.Map = map[string]*types.OpaqueEntry{}
	}
	user.Opaque.Map["ocm-share-role"] = &types.OpaqueEntry{Decoder: "plain", Value: []byte(roleStr)}
	return user, current, nil
}

func getTokenManager(manager string, m map[string]map[string]any) (token.Manager, error) {
	if f, ok := tokenregistry.NewFuncs[manager]; ok {
		return f(m[manager])
	}
	return nil, errtypes.NotFound(fmt.Sprintf("driver %s not found for token manager", manager))
}
