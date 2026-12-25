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

package ocmd

import (
	"context"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/rhttp/global"
	"github.com/cs3org/reva/v3/pkg/rhttp/ratelimit"
	"github.com/cs3org/reva/v3/pkg/rhttp/router"
	"github.com/cs3org/reva/v3/pkg/sharedconf"
	"github.com/cs3org/reva/v3/pkg/utils/cfg"
	"github.com/rs/zerolog"
)

// mount is where the OCM API is served.
const mount = "/ocm"

func init() {
	global.Register("ocm", New)
}

type config struct {
	GatewaySvc                 string                    `mapstructure:"gatewaysvc"                    validate:"required"`
	ExposeRecipientDisplayName bool                      `mapstructure:"expose_recipient_display_name"`
	TokenManager               string                    `mapstructure:"token_manager"`
	TokenManagers              map[string]map[string]any `mapstructure:"token_managers"`
	// MachineSecret is the shared secret used to impersonate the recipient of an
	// incoming OCM share when auto-registering its remote sender/owner as accepted users.
	MachineSecret string `mapstructure:"machine_secret"`
	// AutoAcceptProviders is a list of regular expressions matched against the sender's
	// provider domain, ignoring case. A match activates auto-registration of the share's
	// remote users for all OCM share types (embedded shares are always auto-registered).
	AutoAcceptProviders []string `mapstructure:"auto_accept_providers"`
	// TrustForwardedFor reads the sender IP from X-Forwarded-For. Enable it only
	// behind a reverse proxy that sets the header, else peers can spoof it.
	TrustForwardedFor bool `mapstructure:"trust_forwarded_for"`
	// Endpoint is the public URL of this server, the same as the endpoint of the
	// wellknown ocmprovider. Signatures are verified against it, not against the Host
	// header that the client sets. This stops the replay of signed requests.
	// If it is empty, the shared public_url is used.
	Endpoint string `mapstructure:"endpoint" validate:"required,http_url"`
	// HTTPSigMode is permissive (the default) or strict. Strict rejects every unsigned
	// request. Permissive rejects an unsigned request only from a server that lists http-sig.
	HTTPSigMode string `mapstructure:"http_sig_mode" validate:"omitempty,oneof=permissive strict"`
	// OCMClientInsecure skips TLS verification when probing a remote provider's
	// discovery endpoint. Off by default; turning it on exposes discovery to MITM.
	OCMClientInsecure bool `mapstructure:"ocm_client_insecure"`
	// OCMClientTimeout is the per-request timeout, in seconds, for probing a
	// remote provider's discovery endpoint. Defaults to 10 when unset or zero.
	OCMClientTimeout int `mapstructure:"ocm_client_timeout"`
	// AllowLoopbackFederation lets inbound share discovery dial loopback. Off
	// by default; only local two-provider integration topologies should enable it.
	AllowLoopbackFederation bool `mapstructure:"allow_loopback_federation"`
	// OCMClientUseEnvProxy lets inbound share discovery honor HTTP_PROXY,
	// HTTPS_PROXY, and NO_PROXY. Off by default; public-only discovery stays
	// direct unless operators opt in.
	OCMClientUseEnvProxy bool `mapstructure:"ocm_client_use_env_proxy"`
	// AllowedFederationCIDRs is an explicit private-network exception list for
	// inbound share discovery. Off by default; only controlled federation
	// deployments with private RFC 1918 / IPv6 ULA destinations should set it.
	// Each entry must be a canonical CIDR wholly inside RFC 1918 or fc00::/7;
	// any invalid element fails service startup before discovery runs.
	AllowedFederationCIDRs []string `mapstructure:"allowed_federation_cidrs"`
	// RateLimit guards all the OCM ingress routes, which are unauthenticated
	// at the HTTP layer. Callers are remote providers, typically a few egress
	// addresses each: raise the limit for partners that send large bursts.
	RateLimit ratelimit.ServiceConfig `mapstructure:",squash"`
}

func (c *config) ApplyDefaults() {
	c.GatewaySvc = sharedconf.GetGatewaySVC(c.GatewaySvc)
	if c.Endpoint == "" {
		c.Endpoint = sharedconf.GetPublicURL()
	}
	if c.TokenManager == "" {
		c.TokenManager = "jwt"
	}
	if c.OCMClientTimeout == 0 {
		c.OCMClientTimeout = 10
	}
	c.RateLimit.ApplyDefaults()
}

type svc struct {
	Conf    *config
	limiter *ratelimit.Limiter

	shares        *sharesHandler
	invites       *invitesHandler
	notifications *notifHandler
	token         *tokenHandler
}

// New returns a new ocmd object, that implements
// the OCM APIs specified in https://cs3org.github.io/OCM-API/docs.html
func New(ctx context.Context, m map[string]any) (global.Service, error) {
	var c config
	if err := cfg.Decode(m, &c); err != nil {
		return nil, err
	}

	s := &svc{Conf: &c}

	if err := s.handlersInit(appctx.GetLogger(ctx)); err != nil {
		_ = s.Close()
		return nil, err
	}

	return s, nil
}

func (s *svc) handlersInit(log *zerolog.Logger) error {
	// Build the limiter before any handler startup work, so that an invalid
	// trusted_proxy_cidrs entry fails fast, like allowed_federation_cidrs.
	limiter, err := s.Conf.RateLimit.NewLimiter(log)
	if err != nil {
		return err
	}
	s.limiter = limiter
	if limiter != nil && s.Conf.TrustForwardedFor && len(s.Conf.RateLimit.TrustedProxyCIDRs) == 0 {
		log.Warn().Msg("trust_forwarded_for is set but trusted_proxy_cidrs is empty: " +
			"all remote providers behind the proxy share a single rate limit bucket")
	}

	sharesHandler := new(sharesHandler)
	invitesHandler := new(invitesHandler)
	notifHandler := new(notifHandler)

	if err := sharesHandler.init(s.Conf); err != nil {
		return err
	}
	if err := invitesHandler.init(s.Conf); err != nil {
		return err
	}
	if err := notifHandler.init(s.Conf); err != nil {
		return err
	}
	tokenHandler := new(tokenHandler)
	if err := tokenHandler.init(s.Conf); err != nil {
		return err
	}
	// These handlers discover a remote server that the request names, thus they use the same public-only client.
	invitesHandler.ocmClient = sharesHandler.ocmClient
	tokenHandler.ocmClient = sharesHandler.ocmClient
	notifHandler.ocmClient = sharesHandler.ocmClient

	s.shares = sharesHandler
	s.invites = invitesHandler
	s.notifications = notifHandler
	s.token = tokenHandler
	return nil
}

// Close performs cleanup.
func (s *svc) Close() error {
	s.limiter.Close()
	return nil
}

// Routes declares the OCM ingress endpoints. They authenticate at the protocol
// layer, so they stay reachable without the outer auth middleware.
func (s *svc) Routes(r *router.Router) {
	r.Group(mount, func(r *router.Router) {
		r.Post(sharesPath, s.shares.CreateShare, router.Unprotected())
		r.Post(inviteAcceptedPath, s.invites.AcceptInvite, router.Unprotected())
		r.Post(notificationsPath, s.notifications.Notifications, router.Unprotected())
		r.Post(tokenPath, s.token.ExchangeToken, router.Unprotected())
	}, s.limiter.Middleware)
}
