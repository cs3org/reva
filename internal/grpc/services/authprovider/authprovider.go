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

package authprovider

import (
	"context"
	"fmt"
	"time"

	provider "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth"
	authcache "github.com/cs3org/reva/v3/pkg/auth/cache"
	"github.com/cs3org/reva/v3/pkg/auth/manager/registry"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/rgrpc"
	"github.com/cs3org/reva/v3/pkg/rgrpc/status"
	"github.com/cs3org/reva/v3/pkg/sharedconf"
	"github.com/cs3org/reva/v3/pkg/user"
	"github.com/cs3org/reva/v3/pkg/utils/cfg"
	"github.com/pkg/errors"
	"google.golang.org/grpc"
)

func init() {
	rgrpc.Register("authprovider", New)
}

type config struct {
	AuthManager      string                    `mapstructure:"auth_manager"`
	AuthManagers     map[string]map[string]any `mapstructure:"auth_managers"`
	authcache.Config `mapstructure:",squash"`
	blockedUsers     []string
}

func (c *config) ApplyDefaults() {
	if c.AuthManager == "" {
		c.AuthManager = "json"
	}
	c.blockedUsers = sharedconf.GetBlockedUsers()
}

type service struct {
	authmgr      auth.Manager
	conf         *config
	blockedUsers *user.BlockedUsers
	cache        *authcache.Cache
}

func getAuthManager(ctx context.Context, manager string, m map[string]map[string]any) (auth.Manager, error) {
	if manager == "" {
		return nil, errtypes.InternalError("authsvc: driver not configured for auth manager")
	}
	if f, ok := registry.NewFuncs[manager]; ok {
		authmgr, err := f(ctx, m[manager])
		return authmgr, err
	}
	return nil, errtypes.NotFound(fmt.Sprintf("authsvc: driver %s not found for auth manager", manager))
}

// New returns a new AuthProviderServiceServer.
func New(ctx context.Context, m map[string]any) (rgrpc.Service, error) {
	var c config
	if err := cfg.Decode(m, &c); err != nil {
		return nil, err
	}

	authManager, err := getAuthManager(ctx, c.AuthManager, c.AuthManagers)
	if err != nil {
		return nil, err
	}
	if cm, ok := authManager.(auth.Cacheable); !ok || !cm.Cacheable() {
		c.TTL = -1
	}

	// Share the process-wide blocked set (seeded from config, blocked_users) with
	// the auth interceptor so both gates enforce the same list.
	blockedUsers := user.SharedBlockedUsers()
	blockedUsers.Add(c.blockedUsers...)

	svc := &service{
		conf:         &c,
		authmgr:      authManager,
		blockedUsers: blockedUsers,
		cache:        authcache.New(c.Config),
	}

	return svc, nil
}

func (s *service) Close() error {
	return nil
}

func (s *service) UnprotectedEndpoints() []string {
	return []string{"/cs3.auth.provider.v1beta1.ProviderAPI/Authenticate"}
}

func (s *service) Register(ss *grpc.Server) {
	provider.RegisterProviderAPIServer(ss, s)
}

// The blocked user check stays outside the cache, so blocking a user takes
// effect at once.
func (s *service) authenticate(ctx context.Context, username, password string) (*userpb.User, map[string]*provider.Scope, error) {
	key := authcache.Key(username, password)
	if id, rejected, ok := s.cache.Get(key); ok {
		if rejected != nil {
			return nil, nil, rejected
		}
		return id.User, id.Scopes, nil
	}

	u, scope, err := s.authmgr.Authenticate(ctx, username, password)
	switch err.(type) {
	case nil, errtypes.InvalidCredentials, errtypes.NotFound, errtypes.Conflict:
		// A settled answer about the credential. Any other error means the store
		// or the identity provider failed, which must be retried, not cached.
		s.cache.Set(key, &authcache.Identity{User: u, Scopes: scope}, err, time.Time{})
	}
	return u, scope, err
}

func (s *service) Authenticate(ctx context.Context, req *provider.AuthenticateRequest) (*provider.AuthenticateResponse, error) {
	log := appctx.GetLogger(ctx)
	username := req.ClientId
	password := req.ClientSecret

	if s.blockedUsers.IsBlocked(username) {
		return &provider.AuthenticateResponse{
			Status: status.NewPermissionDenied(ctx, errtypes.PermissionDenied(""), "user is blocked"),
		}, nil
	}

	u, scope, err := s.authenticate(ctx, username, password)
	switch v := err.(type) {
	case nil:
		log.Info().Interface("userId", u.Id).Msg("user authenticated")
		return &provider.AuthenticateResponse{
			Status:     status.NewOK(ctx),
			User:       u,
			TokenScope: scope,
		}, nil
	case errtypes.InvalidCredentials:
		return &provider.AuthenticateResponse{
			Status: status.NewPermissionDenied(ctx, v, "wrong password"),
		}, nil
	case errtypes.NotFound:
		return &provider.AuthenticateResponse{
			Status: status.NewRedactedStatusFromErrType(ctx, "unknown client id", err),
		}, nil
	case errtypes.Conflict:
		return &provider.AuthenticateResponse{
			Status: status.NewConflict(ctx, v, err.Error()),
		}, nil
	case errtypes.PreconditionFailed:
		return &provider.AuthenticateResponse{
			Status: status.NewFailedPrecondition(ctx, v, err.Error()),
		}, nil
	default:
		err = errors.Wrap(err, "authsvc: error in Authenticate")
		// The share is read on each login, and a failed read says nothing about the token.
		if s.conf.AuthManager == "ocmexchangedtoken" || s.conf.AuthManager == "ocmshares" {
			return &provider.AuthenticateResponse{
				Status: status.NewInternal(ctx, err, "error authenticating user"),
			}, nil
		}
		return &provider.AuthenticateResponse{
			Status: status.NewUnauthenticated(ctx, err, "error authenticating user"),
		}, nil
	}
}
