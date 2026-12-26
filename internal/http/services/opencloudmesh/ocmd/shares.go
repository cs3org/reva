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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/pkg/errors"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmincoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/reqres"
	"github.com/cs3org/reva/v3/internal/http/services/wellknown"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/client"
	"github.com/cs3org/reva/v3/pkg/ocm/providerdomain"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/utils"
	"github.com/go-playground/validator/v10"
	"github.com/studio-b12/gowebdav"
	"google.golang.org/grpc/metadata"
)

var validate = validator.New()

// errInvalidShareRequest is the fixed response for an invalid incoming share.
// The cause is only logged, it can quote the body.
var errInvalidShareRequest = errors.New("invalid OCM share request")

// maxShareBody is larger, because an embedded share brings its whole RO-Crate.
// The gRPC server behind it takes no more than this either.
const maxShareBody = 4 << 20

type sharesHandler struct {
	exposeRecipientDisplayName bool
	machineSecret              string
	autoAcceptProviders        []*regexp.Regexp
	trustForwardedFor          bool
	endpoint                   string
	strictHTTPSig              bool
	ocmClient                  *OCMClient
	webdavTransport            http.RoundTripper
	// webappReceiveTargets overrides local discovery when non-nil.
	webappReceiveTargets *[]string
	// mfaPolicy overrides the published mfa_policy when non-nil.
	mfaPolicy *string
}

func (h *sharesHandler) init(c *config) error {
	h.exposeRecipientDisplayName = c.ExposeRecipientDisplayName
	h.machineSecret = c.MachineSecret
	h.trustForwardedFor = c.TrustForwardedFor
	h.endpoint = c.Endpoint
	h.strictHTTPSig = c.HTTPSigMode == "strict"
	// Parse the explicit private-network exception list before any client or
	// network is constructed: an invalid element must fail init, not start a
	// partially accepted policy or run discovery first. The typed value is
	// copied onto the same TransportConfig that carries timeout, TLS, loopback
	// and proxy; tcfg is not rebuilt elsewhere.
	allowedCIDRs, err := client.ParseFederationCIDRs(c.AllowedFederationCIDRs)
	if err != nil {
		return errors.Wrapf(err, "ocm: invalid allowed_federation_cidrs")
	}

	tcfg := client.TransportConfig{
		Timeout:       time.Duration(c.OCMClientTimeout) * time.Second,
		Insecure:      c.OCMClientInsecure,
		AllowLoopback: c.AllowLoopbackFederation,
		UseEnvProxy:   c.OCMClientUseEnvProxy,
	}
	tcfg.AllowedFederationCIDRs = allowedCIDRs

	// Inbound discovery and WebDAV probing share this TransportConfig,
	// so both use the same address and transport policy.
	// One public-only OCMClient so Discover and ExchangeToken share the same dial guard.
	// A discovered token URL cannot skip policy by using a second, unguarded client.
	h.ocmClient = NewPublicOnlyClientWithConfig(tcfg)
	h.webdavTransport = client.NewPublicOnlyRoundTripper(tcfg)
	for _, p := range c.AutoAcceptProviders {
		// The sender's host is in lower case by now, the rule might not be.
		re, err := regexp.Compile("(?i)" + p)
		if err != nil {
			return errors.Wrapf(err, "invalid auto_accept_providers regex %q", p)
		}
		h.autoAcceptProviders = append(h.autoAcceptProviders, re)
	}
	return nil
}

func (h *sharesHandler) receiverWebappTargets() []string {
	if h == nil {
		return wellknown.ResolveLocalWebappReceiveTargets(nil)
	}
	return wellknown.ResolveLocalWebappReceiveTargets(h.webappReceiveTargets)
}

func (h *sharesHandler) receiverAdmitMFA() bool {
	if h == nil {
		return wellknown.ResolveLocalMFAPolicy(nil) == wellknown.MFAPolicyOff
	}
	return wellknown.ResolveLocalMFAPolicy(h.mfaPolicy) == wellknown.MFAPolicyOff
}

// matchesAutoAccept reports whether the given sender provider domain matches any
// of the configured auto-accept provider regexes.
func (h *sharesHandler) matchesAutoAccept(domain string) bool {
	for _, re := range h.autoAcceptProviders {
		if re.MatchString(domain) {
			return true
		}
	}
	return false
}

// isAcceptedUser reports whether remoteUser is already an accepted user of the
// recipient, i.e. they know each other through a prior invitation flow.
func (h *sharesHandler) isAcceptedUser(ctx context.Context, recipient *userpb.User, remoteUser *userpb.UserId) (bool, error) {
	filter, err := utils.MarshalProtoV1ToJSON(recipient.Id)
	if err != nil {
		return false, errors.Wrap(err, "marshalling recipient id")
	}
	gatewayClient, err := service.Gateway(ctx)
	if err != nil {
		return false, errors.Wrap(err, "getting gateway client")
	}
	res, err := gatewayClient.GetAcceptedUser(ctx, &invitepb.GetAcceptedUserRequest{
		RemoteUserId: remoteUser,
		Opaque: &types.Opaque{
			Map: map[string]*types.OpaqueEntry{
				"user-filter": {Decoder: "json", Value: filter},
			},
		},
	})
	if err != nil {
		return false, err
	}
	acceptedStatus := res.GetStatus()
	switch acceptedStatus.GetCode() {
	case rpc.Code_CODE_OK:
		return true, nil
	case rpc.Code_CODE_NOT_FOUND:
		return false, nil
	default:
		return false, fmt.Errorf("accepted user status %s: %s", acceptedStatus.GetCode(), acceptedStatus.GetMessage())
	}
}

// CreateShare implements the OCM /shares call and stores an incoming share
func (h *sharesHandler) CreateShare(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)
	// The signature covers the exact body bytes, thus keep a copy to verify it.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxShareBody))
	if err != nil {
		reqres.WriteError(w, r, reqres.APIErrorInvalidParameter, "error reading the request body", err)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	// Rejections happen at many places, so detect them from the response status.
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	w = sw
	defer func() {
		if sw.status >= http.StatusBadRequest {
			log.Info().Err(err).Int("status", sw.status).Str("remote", r.RemoteAddr).Str("payload", maskPayload(body)).Msg("OCM /shares request rejected, full payload")
		}
	}()
	req, err := h.getCreateShareRequest(r)
	if err != nil {
		rejectShare(w, r, err)
		return
	}
	log.Info().
		Str("remote", r.RemoteAddr).
		Str("sender", req.Sender).
		Str("resource_type", req.ResourceType).
		Msg("OCM /shares request received")

	// All three addresses are checked as received, before any lookup.
	sender, err := ocmUser(req.Sender)
	if err != nil {
		reqres.WriteError(w, r, reqres.APIErrorInvalidParameter, "error with remote sender", err)
		return
	}
	owner, err := ocmUser(req.Owner)
	if err != nil {
		reqres.WriteError(w, r, reqres.APIErrorInvalidParameter, "error with remote owner", err)
		return
	}
	shareWith, err := ocmUser(req.ShareWith)
	if err != nil {
		reqres.WriteError(w, r, reqres.APIErrorInvalidParameter, "error with shareWith user", err)
		return
	}

	// extract the client IP (or the proxied one) from the request and validate it against the allowed providers
	// TODO(lopresti) this should rather be replaced with signed requests as per more recent OCM specifications
	senderIP, err := utils.GetClientIP(r, h.trustForwardedFor)
	if err != nil {
		reqres.WriteError(w, r, reqres.APIErrorServerError, fmt.Sprintf("error retrieving client IP from request: %s", r.RemoteAddr), err)
		return
	}
	providerInfo := ocmprovider.ProviderInfo{
		Domain: sender.Idp,
		Services: []*ocmprovider.Service{
			{
				Host: senderIP,
			},
		},
	}
	gatewayClient, err := service.Gateway(ctx)
	if err != nil {
		reqres.WriteError(w, r, reqres.APIErrorServerError, "error getting gateway client", err)
		return
	}

	providerAllowedResp, err := gatewayClient.IsProviderAllowed(ctx, &ocmprovider.IsProviderAllowedRequest{
		Provider: &providerInfo,
	})
	if err != nil {
		reqres.WriteError(w, r, reqres.APIErrorServerError, "error sending a grpc isProviderAllowed request", err)
		return
	}
	providerStatus := providerAllowedResp.GetStatus()
	switch providerStatus.GetCode() {
	case rpc.Code_CODE_OK:
	case rpc.Code_CODE_NOT_FOUND, rpc.Code_CODE_PERMISSION_DENIED, rpc.Code_CODE_INVALID_ARGUMENT:
		// JSON reports an unlisted provider as not found. Mentix reports an IP mismatch as invalid.
		reqres.WriteError(w, r, reqres.APIErrorUntrustedService, "provider not authorized",
			errors.New(providerStatus.GetMessage()))
		return
	default:
		reqres.WriteError(w, r, reqres.APIErrorServerError, "error verifying provider authorization",
			fmt.Errorf("provider authorizer status %s: %s", providerStatus.GetCode(), providerStatus.GetMessage()))
		return
	}

	userRes, err := gatewayClient.GetUser(ctx, &userpb.GetUserRequest{
		UserId: &userpb.UserId{OpaqueId: shareWith.OpaqueId}, SkipFetchingUserGroups: true,
	})
	if err != nil {
		reqres.WriteError(w, r, reqres.APIErrorServerError, "error searching recipient", err)
		return
	}
	if userRes.Status.Code != rpc.Code_CODE_OK {
		reqres.WriteError(w, r, reqres.APIErrorNotFound, "user not found", errors.New(userRes.Status.Message))
		return
	}

	// By default all incoming shares are accepted only if the sender is already an
	// accepted user of the recipient (i.e. they went through a prior invitation
	// flow).  Configuring a non-empty auto-accept whitelist (that may include `.*`)
	// allows any sender whose provider is on the whitelist to be accepted.
	// Shares matching neither are rejected outright.
	wasAccepted, acceptedUserErr := h.isAcceptedUser(ctx, userRes.User, sender)
	if !h.matchesAutoAccept(sender.Idp) {
		if acceptedUserErr != nil {
			reqres.WriteError(w, r, reqres.APIErrorServerError, "error checking accepted user", acceptedUserErr)
			return
		}
		if !wasAccepted {
			reqres.WriteError(w, r, reqres.APIErrorUntrustedService, "sender provider not in the auto-accept whitelist", nil)
			return
		}
	}
	if acceptedUserErr != nil {
		log.Warn().Err(acceptedUserErr).Str("sender", sender.Idp).Msg("could not check accepted user for auto-accepted provider")
	}

	disco, err := h.ocmClient.Discover(ctx, sender.Idp)
	if err != nil {
		rejectShare(w, r, err)
		return
	}
	if err := verifySignature(ctx, h.ocmClient, r, body, h.endpoint, h.strictHTTPSig, disco); err != nil {
		reqres.WriteError(w, r, reqres.APIErrorUnauthenticated, "invalid HTTP signature", fmt.Errorf("signature of %s: %w", sender.Idp, err))
		return
	}

	protocols, err := h.getAndResolveProtocols(req.Protocols, req.ResourceType, disco)
	if err != nil || len(protocols) == 0 {
		rejectShare(w, r, err)
		return
	}

	if dav := protocols[0].GetWebdavOptions(); req.ResourceType == "file" && len(dav.GetRequirements()) == 0 &&
		strings.HasSuffix(dav.GetUri(), "/public.php/webdav/") {
		// Nextcloud sends "file" even if the resource is a folder, so we have to PROPFIND the remote resource to
		// check the type. With requirements the secret alone doesn't open it. A CERNBox would refuse the question,
		// there the share exists only after our answer.
		c := gowebdav.NewAuthClient(dav.Uri, gowebdav.NewPreemptiveAuth(&gowebdav.BasicAuth{}))
		c.SetInterceptor(func(_ string, rq *http.Request) {
			rq.SetBasicAuth(dav.SharedSecret, "")
			rq.Header.Set(gowebdav.XInhibitRedirect, "1")
		})
		c.SetTransport(h.webdavTransport)
		c.SetTimeout(3 * time.Second) // Nextcloud waits 5 seconds for our answer
		target, err := c.Stat("")
		if err != nil {
			log.Info().Err(err).Str("endpoint", dav.Uri).Msg("error stating remote resource, assuming file")
		} else if f, _ := target.(*gowebdav.File); f != nil && f.IsDir() { // nil if the answer was cut off
			req.ResourceType = "folder"
		}
	}

	createShareReq := &ocmincoming.CreateOCMIncomingShareRequest{
		Description:        req.Description,
		Name:               req.Name,
		ResourceId:         req.ProviderID,
		Owner:              owner,
		Sender:             sender,
		ShareWith:          userRes.User.Id,
		SharedResourceType: ParseResourceType(req.ResourceType),
		RecipientType:      getOCMShareType(req.ShareType),
		Protocols:          protocols,
	}

	if req.Expiration != 0 {
		createShareReq.Expiration = &types.Timestamp{
			Seconds: req.Expiration,
		}
	}

	log.Info().Str("payload", maskNewShareSecrets(req, string(body))).Msg("CreateOCMIncomingShare payload")
	createShareResp, err := gatewayClient.CreateOCMIncomingShare(ctx, createShareReq)
	if err != nil {
		reqres.WriteError(w, r, reqres.APIErrorServerError, "error creating ocm share", err)
		return
	}

	if createShareResp.Status.Code != rpc.Code_CODE_OK {
		// TODO: define errors in the cs3apis
		reqres.WriteError(w, r, reqres.APIErrorServerError, "could not create ocm share", errors.New(createShareResp.Status.Message))
		return
	}

	// Shares from a whitelisted provider may arrive without a prior invitation flow, so
	// their remote sender/owner are not yet known as accepted users and a later
	// resolution of them would fail. Register them locally now, while the payload still
	// carries their display names. This is auxiliary: any failure is logged but does
	// not fail the share creation.
	if !wasAccepted {
		// We leave the email blank since it's not available in the ocm share payload.
		h.registerAcceptedUser(ctx, userRes.User, &userpb.User{
			Id:          sender,
			DisplayName: req.SenderDisplayName,
		})
	}

	response := map[string]any{}
	if h.exposeRecipientDisplayName {
		response["recipientDisplayName"] = userRes.User.DisplayName
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(response)
}

// registerAcceptedUser adds remoteUser to the recipient's accepted users, unless it is
// already known. It reuses the existing invite API: a local invite token is minted on
// behalf of the recipient (via machine-auth impersonation) and immediately accepted,
// which inserts the (recipient, remoteUser) relation. The token is never sent remotely
// and simply expires. All failures are logged and swallowed.
func (h *sharesHandler) registerAcceptedUser(ctx context.Context, recipient *userpb.User, remoteUser *userpb.User) {
	log := appctx.GetLogger(ctx)

	gatewayClient, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("auto-register: error getting gateway client")
		return
	}

	// impersonate the recipient so the minted invite token is owned by them
	recipientCtx, err := h.impersonate(ctx, recipient)
	if err != nil {
		log.Error().Err(err).Str("recipient", recipient.Id.OpaqueId).Msg("auto-register: error impersonating recipient")
		return
	}

	tokenRes, err := gatewayClient.GenerateInviteToken(recipientCtx, &invitepb.GenerateInviteTokenRequest{
		Description: "auto-accept for received OCM share",
	})
	if err != nil || tokenRes.Status.Code != rpc.Code_CODE_OK {
		log.Error().Err(err).Interface("status", tokenRes.GetStatus()).Msg("auto-register: error generating invite token")
		return
	}

	acceptRes, err := gatewayClient.AcceptInvite(ctx, &invitepb.AcceptInviteRequest{
		InviteToken: tokenRes.InviteToken,
		RemoteUser:  remoteUser,
	})
	if err != nil {
		log.Error().Err(err).Msg("auto-register: error accepting invite")
		return
	}
	if acceptRes.Status.Code != rpc.Code_CODE_OK && acceptRes.Status.Code != rpc.Code_CODE_ALREADY_EXISTS {
		log.Error().Interface("status", acceptRes.Status).Msg("auto-register: error accepting invite")
		return
	}
	log.Info().Str("recipient", recipient.Id.OpaqueId).Str("remote_user", remoteUser.Id.OpaqueId).Msg("auto-registered remote user as accepted user")
}

// impersonate returns a context authenticated as the given user via machine auth,
// for invoking protected calls (e.g. GenerateInviteToken) on their behalf.
func (h *sharesHandler) impersonate(ctx context.Context, user *userpb.User) (context.Context, error) {
	gatewayClient, err := service.Gateway(ctx)
	if err != nil {
		return nil, err
	}
	authRes, err := gatewayClient.Authenticate(ctx, &gateway.AuthenticateRequest{
		Type:         "machine",
		ClientId:     user.Username,
		ClientSecret: h.machineSecret,
	})
	if err != nil {
		return nil, err
	}
	if authRes.Status.Code != rpc.Code_CODE_OK {
		return nil, errors.New("error impersonating user: " + authRes.Status.Message)
	}

	userCtx := appctx.ContextSetToken(ctx, authRes.Token)
	userCtx = appctx.ContextSetUser(userCtx, authRes.User)
	userCtx = metadata.AppendToOutgoingContext(userCtx, appctx.TokenHeader, authRes.Token)
	return userCtx, nil
}

// ocmUser parses an OCM address and puts the host in lower case. The address is
// checked first, then a host repeated in the ID is removed: oCIS and OpenCloud
// send "id@host@host", but invitations store the bare ID.
func ocmUser(addr string) (*userpb.UserId, error) {
	id, host, err := providerdomain.ParseOCMAddress(addr)
	if err != nil {
		return nil, err
	}
	return &userpb.UserId{
		OpaqueId: NormalizeRemoteUserID(id, host),
		Idp:      host,
		Type:     userpb.UserType_USER_TYPE_FEDERATED,
	}, nil
}

func (h *sharesHandler) getCreateShareRequest(r *http.Request) (*NewShareRequest, error) {
	var req NewShareRequest
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err == nil && contentType == "application/json" {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
	} else {
		return nil, errInvalidShareRequest
	}
	// validate the request
	if err := validate.Struct(req); err != nil {
		return nil, err
	}
	// Protocols are interface-backed, so validate the decoded protocol payloads
	// explicitly before we create or persist a received share.
	if err := req.Protocols.Validate(); err != nil {
		return nil, err
	}
	if err := ScreenIncomingWebapps(req.Protocols, h.receiverWebappTargets(), h.receiverAdmitMFA()); err != nil {
		return nil, err
	}
	return &req, nil
}

// ParseResourceType returns the CS3 type of an OCM resourceType.
func ParseResourceType(t string) ocm.SharedResourceType {
	switch t {
	case "file":
		return ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE
	case "folder":
		return ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER
	case "ro-crate":
		// RO-Crate resources are processed as embedded payloads
		return ocm.SharedResourceType_SHARE_RESOURCE_TYPE_EMBEDDED
	// Similarly, JSON resources could be processed as embedded payloads, should we need them
	//case "json":
	//	return ocm.SharedResourceType_SHARE_RESOURCE_TYPE_EMBEDDED
	default:
		return ocm.SharedResourceType_SHARE_RESOURCE_TYPE_INVALID
	}
}

// ResourceTypeName is the inverse of ParseResourceType. It returns
// an empty string for an unknown type.
func ResourceTypeName(t ocm.SharedResourceType) string {
	switch t {
	case ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE:
		return "file"
	case ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER:
		return "folder"
	case ocm.SharedResourceType_SHARE_RESOURCE_TYPE_EMBEDDED:
		return "ro-crate"
	default:
		return ""
	}
}

func getOCMShareType(st string) ocm.RecipientType {
	switch st {
	case "user":
		return ocm.RecipientType_RECIPIENT_TYPE_USER
	case "group":
		return ocm.RecipientType_RECIPIENT_TYPE_GROUP
	default:
		// legacy OCM endpoints used to not send the recipient type, so default to `user` if not provided
		return ocm.RecipientType_RECIPIENT_TYPE_USER
	}
}

func (h *sharesHandler) getAndResolveProtocols(p Protocols, resType string, disco *wellknown.OcmDiscoveryData) ([]*ocm.Protocol, error) {
	protos := make([]*ocm.Protocol, 0, len(p))

	if err := ScreenIncomingWebapps(p, h.receiverWebappTargets(), h.receiverAdmitMFA()); err != nil {
		return nil, err
	}

	for _, data := range p {
		var uri string
		var protoInfo any
		var ok bool
		ocmProto := data.ToOCMProtocol()
		protocolName := GetProtocolName(data)
		for _, rt := range disco.ResourceTypes {
			if rt.Name == resType {
				if protoInfo, ok = rt.Protocols[protocolName]; ok {
					break
				}
			}
		}
		if protoInfo == nil {
			return nil, fmt.Errorf("the remote OCM server does not advertise the %s OCM protocol for %s", protocolName, resType)
		}

		switch protocolName {
		case "webdav":
			uri = ocmProto.GetWebdavOptions().Uri
		case "webapp":
			opts := ocmProto.GetWebappOptions()
			if opts == nil {
				return nil, errors.New("protocol webapp missing options")
			}
			if _, tokenErr := WebappTokenEndpoint(disco); tokenErr != nil {
				return nil, tokenErr
			}
			if _, uriErr := ValidateAbsoluteWebappURI(opts.Uri); uriErr != nil {
				return nil, uriErr
			}
			protos = append(protos, ocmProto)
			continue
		case "embedded":
			protos = append(protos, ocmProto)
			continue
		default:
			return nil, fmt.Errorf("unsupported OCM protocol: %s", protocolName)
		}

		// Absolute URIs should already be clean sender-owned endpoints. Validate
		// again here so malformed values fail before any discovery-based rewriting.
		if err := validateProtocolURI(protocolName, uri); err != nil {
			return nil, err
		}

		// If the `uri` contains a hostname, use it as is
		u, err := url.Parse(uri)
		if err != nil {
			return nil, errors.Wrapf(err, "error parsing protocol URI '%s'", uri)
		}
		if u.Host != "" {
			protos = append(protos, ocmProto)
			continue
		}

		// otherwise use as endpoint the owner's server from the payload, if found:
		// this can be accepted for `webdav` shares where the `uri` is actually a (relative) path
		if protocolName != "webdav" {
			return nil, fmt.Errorf("invalid protocol URI: missing host for protocol '%s'", protocolName)
		}
		protoRoot, ok := protoInfo.(string)
		if !ok {
			return nil, fmt.Errorf("missing host in URI '%s' and root webdav path not advertised by the remote OCM server", uri)
		}

		u, err = url.Parse(disco.Endpoint)
		if err != nil {
			return nil, errors.Wrapf(err, "error parsing remote OCM endpoint '%s'", disco.Endpoint)
		}
		if strings.HasPrefix(uri, "/") {
			u.Path = uri
		} else if uri == "" {
			return nil, errors.New("protocol webdav missing uri")
		} else {
			// relative uri: prepend the found protocol root
			u.Path = filepath.Join(protoRoot, uri)
		}
		ocmProto.GetWebdavOptions().Uri = u.String()
		protos = append(protos, ocmProto)
	}

	return protos, nil
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func rejectShare(w http.ResponseWriter, r *http.Request, err error) {
	code, message := incomingShareError(err)
	reqres.WriteError(w, r, code, message, nil)
}

func incomingShareError(err error) (reqres.APIErrorCode, string) {
	if errors.Is(err, ErrWebappMFAUnproven) {
		return reqres.APIErrorInvalidParameter, ErrWebappMFAUnproven.Error()
	}
	// Every other ingest failure uses one fixed reason. Do not echo err.Error().
	return reqres.APIErrorInvalidParameter, errInvalidShareRequest.Error()
}
