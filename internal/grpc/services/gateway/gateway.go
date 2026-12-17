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

package gateway

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ReneKroon/ttlcache/v2"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	"google.golang.org/grpc"

	"github.com/cs3org/reva/v3/internal/grpc/services/gateway/ratelimiters"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/notifications/backends"
	"github.com/cs3org/reva/v3/pkg/rgrpc"
	"github.com/cs3org/reva/v3/pkg/share/cache"
	cachereg "github.com/cs3org/reva/v3/pkg/share/cache/registry"
	"github.com/cs3org/reva/v3/pkg/sharedconf"
	"github.com/cs3org/reva/v3/pkg/token"
	"github.com/cs3org/reva/v3/pkg/token/manager/registry"
	"github.com/cs3org/reva/v3/pkg/utils/cfg"
)

func init() {
	rgrpc.Register("gateway", New)
}

type config struct {
	// Per-service addresses are resolved through the service registry now, so
	// the *svc endpoint keys are gone. The data gateway URL is resolved through
	// the registry too (see InitiateFileDownload/Upload).
	CommitShareToStorageGrant  bool   `mapstructure:"commit_share_to_storage_grant"`
	DisableHomeCreationOnLogin bool   `mapstructure:"disable_home_creation_on_login"`
	TransferSharedSecret       string `mapstructure:"transfer_shared_secret"`
	TransferExpires            int64  `mapstructure:"transfer_expires"`
	TokenManager               string `mapstructure:"token_manager"`
	// ShareFolder is the location where to create shares in the recipient's storage provider.
	ShareFolder              string                    `mapstructure:"share_folder"`
	DataTransfersFolder      string                    `mapstructure:"data_transfers_folder"`
	TokenManagers            map[string]map[string]any `mapstructure:"token_managers"`
	EtagCacheTTL             int                       `mapstructure:"etag_cache_ttl"`
	AllowedUserAgents        map[string][]string       `mapstructure:"allowed_user_agents"` // map[path][]user-agent
	CreateHomeCacheTTL       int                       `mapstructure:"create_home_cache_ttl"`
	ResourceInfoCacheDriver  string                    `mapstructure:"resource_info_cache_type"`
	ResourceInfoCacheTTL     int                       `mapstructure:"resource_info_cache_ttl"`
	ResourceInfoCacheDrivers map[string]map[string]any `mapstructure:"resource_info_caches"`
	SpaceInfoCacheDriver     string                    `mapstructure:"space_info_cache_type"`
	SpaceInfoCacheTTL        int                       `mapstructure:"space_info_cache_ttl"`
	SpaceInfoCacheDrivers    map[string]map[string]any `mapstructure:"space_info_caches"`
	HomeLayout               string                    `mapstructure:"home_layout"`
	OCMEnabled               bool                      `mapstructure:"ocm_enabled"`
	Events                   eventBackendConfig        `mapstructure:"events"`
	// LightweightHomeLayout is the path of the folder shared with a lightweight
	// account as its home on login. Empty disables lightweight homes.
	LightweightHomeLayout string `mapstructure:"lightweight_home_layout"`
	// ShareResolutionTimeout is the time in seconds to stat all the received
	// shares of a user. The shares that are not resolved in time are left out.
	ShareResolutionTimeout int `mapstructure:"share_resolution_timeout"`
}

// sets defaults.
func (c *config) ApplyDefaults() {
	if c.ShareFolder == "" {
		c.ShareFolder = "MyShares"
	}

	c.ShareFolder = strings.Trim(c.ShareFolder, "/")

	if c.TokenManager == "" {
		c.TokenManager = "jwt"
	}

	// use shared secret if not set
	c.TransferSharedSecret = sharedconf.GetJWTSecret(c.TransferSharedSecret)

	// lifetime for the transfer token (TUS upload)
	if c.TransferExpires == 0 {
		c.TransferExpires = 100 * 60 // seconds
	}

	// default to /home
	if c.HomeLayout == "" {
		c.HomeLayout = "/home"
	}

	if c.SpaceInfoCacheDriver == "" {
		c.SpaceInfoCacheDriver = "memory_space"
	}

	// projects change rarely
	if c.SpaceInfoCacheTTL == 0 {
		c.SpaceInfoCacheTTL = 3600
	}

	if c.ShareResolutionTimeout == 0 {
		c.ShareResolutionTimeout = 3
	}
}

type svc struct {
	c                    *config
	tokenmgr             token.Manager
	etagCache            *ttlcache.Cache `mapstructure:"etag_cache"`
	createHomeCache      *ttlcache.Cache `mapstructure:"create_home_cache"`
	resourceInfoCache    cache.ResourceInfoCache
	resourceInfoCacheTTL time.Duration
	spaceInfoCache       cache.SpaceInfoCache
	spaceInfoCacheTTL    time.Duration
	eventBackend         backends.Backend
	eventLimiter         ratelimiters.Limiter
	// publicURL is the shared public_url, used to fill the url of public links.
	publicURL string
	// Drains the NATS connection on service close
	closeEventBackend      func() error
	shareResolutionTimeout time.Duration
	// receivedShareLocks serialises the state and grant changes of a received share.
	receivedShareLocks [shareLockStripes]sync.Mutex
}

// shareLockStripes is the number of locks that serialise received share updates.
const shareLockStripes = 64

// New creates a new gateway svc that acts as a proxy for any grpc operation.
// The gateway is responsible for high-level controls: rate-limiting, coordination between svcs
// like sharing and storage acls, asynchronous transactions,...
func New(ctx context.Context, m map[string]any) (rgrpc.Service, error) {
	var c config
	if err := cfg.Decode(m, &c); err != nil {
		return nil, err
	}

	tokenManager, err := getTokenManager(c.TokenManager, c.TokenManagers)
	if err != nil {
		return nil, err
	}

	etagCache := ttlcache.NewCache()
	_ = etagCache.SetTTL(time.Duration(c.EtagCacheTTL) * time.Second)
	etagCache.SkipTTLExtensionOnHit(true)

	createHomeCache := ttlcache.NewCache()
	_ = createHomeCache.SetTTL(time.Duration(c.CreateHomeCacheTTL) * time.Second)
	createHomeCache.SkipTTLExtensionOnHit(true)

	eventBackend, closeEventBackend, err := newEventBackend(ctx, c.Events)
	if err != nil {
		return nil, err
	}

	s := &svc{
		c:                 &c,
		tokenmgr:          tokenManager,
		etagCache:         etagCache,
		createHomeCache:   createHomeCache,
		eventBackend:      eventBackend,
		eventLimiter:      ratelimiters.Noop{},
		publicURL:         sharedconf.GetPublicURL(),
		closeEventBackend: closeEventBackend,
	}

	ricache, err := getCacheManager(&c)
	if err == nil {
		s.resourceInfoCache = ricache
		s.resourceInfoCacheTTL = time.Second * time.Duration(c.ResourceInfoCacheTTL)
	}

	sicache, err := getSpaceInfoCacheManager(&c)
	if err != nil {
		return nil, err
	}
	s.spaceInfoCache = sicache
	s.spaceInfoCacheTTL = time.Second * time.Duration(c.SpaceInfoCacheTTL)
	s.shareResolutionTimeout = time.Second * time.Duration(c.ShareResolutionTimeout)

	return s, nil
}

func (s *svc) Register(ss *grpc.Server) {
	gateway.RegisterGatewayAPIServer(ss, s)
}

func (s *svc) Close() error {
	s.etagCache.Close()
	if s.closeEventBackend != nil {
		return s.closeEventBackend()
	}
	return nil
}

func (s *svc) UnprotectedEndpoints() []string {
	return []string{
		"/cs3.gateway.v1beta1.GatewayAPI/ListShare",
		"/cs3.gateway.v1beta1.GatewayAPI/GetAppPassword",
		"/cs3.gateway.v1beta1.GatewayAPI/AddAppProvider",
		"/cs3.gateway.v1beta1.GatewayAPI/ListSupportedMimeTypes",
		"/cs3.gateway.v1beta1.GatewayAPI/Authenticate",
		"/cs3.gateway.v1beta1.GatewayAPI/GetAuthProvider",
		"/cs3.gateway.v1beta1.GatewayAPI/ListAuthProviders",
		"/cs3.gateway.v1beta1.GatewayAPI/CreateOCMIncomingShare",
		"/cs3.gateway.v1beta1.GatewayAPI/AcceptInvite",
		"/cs3.gateway.v1beta1.GatewayAPI/GetAcceptedUser",
		"/cs3.gateway.v1beta1.GatewayAPI/IsProviderAllowed",
		"/cs3.gateway.v1beta1.GatewayAPI/ListAllProviders",
		"/cs3.gateway.v1beta1.GatewayAPI/GetOCMShareByToken",
		"/cs3.gateway.v1beta1.GatewayAPI/GetPublicShareByToken",
		"/cs3.gateway.v1beta1.GatewayAPI/GetUser",
		"/cs3.gateway.v1beta1.GatewayAPI/GetUserByClaim",
		"/cs3.gateway.v1beta1.GatewayAPI/GetUserGroups",

		"/cs3.auth.applications.v1beta1.ApplicationsAPI/GetAppPassword",
		"/cs3.app.registry.v1beta1.RegistryAPI/AddAppProvider",
		"/cs3.app.registry.v1beta1.RegistryAPI/ListSupportedMimeTypes",
		"/cs3.auth.provider.v1beta1.ProviderAPI/Authenticate",
		"/cs3.auth.registry.v1beta1.RegistryAPI/GetAuthProvider",
		"/cs3.auth.registry.v1beta1.RegistryAPI/ListAuthProviders",
		"/cs3.ocm.incoming.v1beta1.OcmIncomingAPI/CreateOCMIncomingShare",
		"/cs3.ocm.invite.v1beta1.InviteAPI/AcceptInvite",
		"/cs3.ocm.invite.v1beta1.InviteAPI/GetAcceptedUser",
		"/cs3.ocm.provider.v1beta1.ProviderAPI/IsProviderAllowed",
		"/cs3.ocm.provider.v1beta1.ProviderAPI/ListAllProviders",
		"/cs3.sharing.ocm.v1beta1.OcmAPI/GetOCMShareByToken",
		"/cs3.sharing.link.v1beta1.LinkAPI/GetPublicShareByToken",
		"/cs3.identity.user.v1beta1.UserAPI/GetUser",
		"/cs3.identity.user.v1beta1.UserAPI/GetUserByClaim",
		"/cs3.identity.user.v1beta1.UserAPI/GetUserGroups",
	}
}

func getTokenManager(manager string, m map[string]map[string]any) (token.Manager, error) {
	if f, ok := registry.NewFuncs[manager]; ok {
		return f(m[manager])
	}

	return nil, errtypes.NotFound(fmt.Sprintf("driver %s not found for token manager", manager))
}

func getCacheManager(c *config) (cache.ResourceInfoCache, error) {
	factory, err := cachereg.GetCacheFunc[cache.ResourceInfoCache]("memory")
	if err != nil {
		return nil, err
	}
	return factory(c.ResourceInfoCacheDrivers[c.ResourceInfoCacheDriver])
}

func getSpaceInfoCacheManager(c *config) (cache.SpaceInfoCache, error) {
	factory, err := cachereg.GetCacheFunc[cache.SpaceInfoCache](c.SpaceInfoCacheDriver)
	if err != nil {
		return nil, err
	}
	return factory(c.SpaceInfoCacheDrivers[c.SpaceInfoCacheDriver])
}
