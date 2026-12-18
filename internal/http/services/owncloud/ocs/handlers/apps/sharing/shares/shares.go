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

package shares

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/ReneKroon/ttlcache/v2"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	grouppb "github.com/cs3org/go-cs3apis/cs3/identity/group/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	collaboration "github.com/cs3org/go-cs3apis/cs3/sharing/collaboration/v1beta1"
	link "github.com/cs3org/go-cs3apis/cs3/sharing/link/v1beta1"
	ocmv1beta1 "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"

	"github.com/cs3org/reva/v3/internal/http/services/owncloud/ocdav"
	"github.com/cs3org/reva/v3/internal/http/services/owncloud/ocs/config"
	"github.com/cs3org/reva/v3/internal/http/services/owncloud/ocs/conversions"
	"github.com/cs3org/reva/v3/internal/http/services/owncloud/ocs/response"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/notifications"
	"github.com/cs3org/reva/v3/pkg/notifications/model"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/spaces"

	"github.com/cs3org/reva/v3/pkg/publicshare"
	"github.com/cs3org/reva/v3/pkg/rhttp/router"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/share"
	"github.com/cs3org/reva/v3/pkg/share/cache"
	cachereg "github.com/cs3org/reva/v3/pkg/share/cache/registry"
	warmupreg "github.com/cs3org/reva/v3/pkg/share/cache/warmup/registry"
	"github.com/cs3org/reva/v3/pkg/sharehierarchy"
	"github.com/cs3org/reva/v3/pkg/utils"
	"github.com/cs3org/reva/v3/pkg/utils/resourceid"
	"github.com/pkg/errors"
	"github.com/rs/zerolog"
)

const (
	storageIDPrefix string = "shared::"
)

// Handler implements the shares part of the ownCloud sharing API.
type Handler struct {
	sharePrefix                string
	homeNamespace              string
	ocmMountPoint              string
	additionalInfoTemplate     *template.Template
	userIdentifierCache        *ttlcache.Cache
	resourceInfoCache          cache.ResourceInfoCache
	resourceInfoCacheTTL       time.Duration
	listOCMShares              bool
	Log                        *zerolog.Logger
	EnableSpaces               bool
	pubRWLinkMaxExpiration     time.Duration
	pubRWLinkDefaultExpiration time.Duration
}

// we only cache the minimal set of data instead of the full user metadata.
type userIdentifiers struct {
	DisplayName string
	Username    string
	Mail        string
}

func getCacheWarmupManager(c *config.Config) (cache.WarmupResourceInfo, error) {
	if f, ok := warmupreg.NewFuncs[c.CacheWarmupDriver]; ok {
		return f(c.CacheWarmupDrivers[c.CacheWarmupDriver])
	}
	return nil, fmt.Errorf("driver not found: %s", c.CacheWarmupDriver)
}

func getCacheManager(c *config.Config) (cache.ResourceInfoCache, error) {
	factory, err := cachereg.GetCacheFunc[cache.ResourceInfoCache]("memory")
	if err != nil {
		return nil, err
	}
	return factory(c.ResourceInfoCacheDrivers[c.ResourceInfoCacheDriver])
}

// Init initializes this and any contained handlers.
func (h *Handler) Init(c *config.Config, l *zerolog.Logger) {
	h.sharePrefix = c.SharePrefix
	h.homeNamespace = c.HomeNamespace
	h.ocmMountPoint = c.OCMMountPoint
	h.listOCMShares = c.ListOCMShares
	h.EnableSpaces = c.EnableSpaces
	h.Log = l
	h.additionalInfoTemplate, _ = template.New("additionalInfo").Parse(c.AdditionalInfoAttribute)
	h.resourceInfoCacheTTL = time.Second * time.Duration(c.ResourceInfoCacheTTL)
	h.pubRWLinkMaxExpiration = time.Second * time.Duration(c.PubRWLinkMaxExpiration)
	h.pubRWLinkDefaultExpiration = time.Second * time.Duration(c.PubRWLinkDefaultExpiration)
	h.userIdentifierCache = ttlcache.NewCache()
	_ = h.userIdentifierCache.SetTTL(time.Second * time.Duration(c.UserIdentifierCacheTTL))

	cache, err := getCacheManager(c)
	if err == nil {
		h.resourceInfoCache = cache
	}

	if h.resourceInfoCacheTTL > 0 {
		cwm, err := getCacheWarmupManager(c)
		if err == nil {
			go h.startCacheWarmup(cwm)
		}
	}
}

func (h *Handler) startCacheWarmup(c cache.WarmupResourceInfo) {
	time.Sleep(2 * time.Second)
	infos, err := c.GetInfos()
	if err != nil {
		return
	}
	for _, r := range infos {
		key := resourceid.OwnCloudResourceIDWrap(r.Id)
		_ = h.resourceInfoCache.SetWithExpire(key, r, h.resourceInfoCacheTTL)
	}
}

// fullPath maps a client path to a CS3 path. As in ocdav, a leading "home"
// segment is the user's home, which is sharded per user and has no registry mount.
func (h *Handler) fullPath(ctx context.Context, p string) (string, error) {
	root, rest := router.ShiftPath(p)
	if root != "home" {
		return path.Join(h.homeNamespace, p), nil
	}
	client, err := service.Gateway(ctx)
	if err != nil {
		return "", err
	}
	res, err := client.GetHome(ctx, &provider.GetHomeRequest{})
	if err != nil {
		return "", err
	}
	if res.Status.Code != rpc.Code_CODE_OK {
		return "", errors.New(res.Status.Message)
	}
	return path.Join(res.Path, rest), nil
}

func (h *Handler) extractReference(r *http.Request) (*provider.Reference, error) {
	var ref provider.Reference
	if h.EnableSpaces {
		if spaceID := r.FormValue("space_ref"); spaceID != "" {
			_, base, _, ok := spaces.DecodeToResourceID(spaceID)
			if !ok {
				return nil, errors.New("bad space id format")
			}

			ref.Path = base
		}
		if p := r.FormValue("path"); p != "" {
			if ref.Path == "" {
				fp, err := h.fullPath(r.Context(), p)
				if err != nil {
					return nil, err
				}
				ref.Path = fp
			} else {
				ref.Path = path.Join(ref.Path, p)
			}
		}
	} else {
		if p := r.FormValue("path"); p != "" {
			fp, err := h.fullPath(r.Context(), p)
			if err != nil {
				return nil, err
			}
			ref = provider.Reference{Path: fp}
		} else if spaceRef := r.FormValue("space_ref"); spaceRef != "" {
			var err error
			ref, err = utils.ParseStorageSpaceReference(spaceRef)
			if err != nil {
				return nil, err
			}
		}
	}

	return &ref, nil
}

// CreateShare handles POST requests on /apps/files_sharing/api/v1/shares.
func (h *Handler) CreateShare(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	shareType, err := strconv.Atoi(r.FormValue("shareType"))
	if err != nil {
		response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, "shareType must be an integer", nil)
		return
	}
	// get user permissions on the shared file

	client, err := service.Gateway(ctx)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error getting grpc gateway client", err)
		return
	}

	ref, err := h.extractReference(r)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, "could not parse the reference", fmt.Errorf("could not parse the reference"))
		return
	}

	statReq := provider.StatRequest{
		Ref: ref,
	}

	log := appctx.GetLogger(ctx).With().Interface("ref", ref).Logger()

	statRes, err := client.Stat(ctx, &statReq)
	if err != nil {
		log.Debug().Err(err).Str("createShare", "shares").Msg("error on stat call")
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "missing resource information", fmt.Errorf("error getting resource information"))
		return
	}

	if statRes.Status.Code != rpc.Code_CODE_OK {
		ocdav.HandleErrorStatus(&log, w, statRes.Status)
		return
	}

	// check user has share permissions
	if !permissions.RoleFromResourcePermissions(statRes.Info.PermissionSet).OCSPermissions().Contain(permissions.PermissionShare) {
		response.WriteOCSError(w, r, http.StatusNotFound, "No share permission", nil)
		return
	}

	switch shareType {
	case int(conversions.ShareTypeUser):
		// user collaborations default to collab
		if role, val, err := h.extractPermissions(w, r, statRes.Info, shareType, permissions.NewManagerRole()); err == nil {
			h.createUserShare(w, r, statRes.Info, role, val)
		}
	case int(conversions.ShareTypeGroup):
		// group collaborations default to collab
		if role, val, err := h.extractPermissions(w, r, statRes.Info, shareType, permissions.NewManagerRole()); err == nil {
			h.createGroupShare(w, r, statRes.Info, role, val)
		}
	case int(conversions.ShareTypePublicLink):
		// public links default to read only
		if _, _, err := h.extractPermissions(w, r, statRes.Info, shareType, permissions.NewViewerRole()); err == nil {
			h.createPublicLinkShare(w, r, statRes.Info)
		}
	case int(conversions.ShareTypeFederatedCloudShare):
		// federated shares default to read only
		if role, val, err := h.extractPermissions(w, r, statRes.Info, shareType, permissions.NewViewerRole()); err == nil {
			h.createFederatedCloudShare(w, r, statRes.Info, role, val)
		}
	case int(conversions.ShareTypeSpaceMembership):
		if role, val, err := h.extractPermissions(w, r, statRes.Info, shareType, permissions.NewViewerRole()); err == nil {
			switch role.Name {
			case permissions.RoleManager, permissions.RoleEditor, permissions.RoleViewer:
				h.addSpaceMember(w, r, statRes.Info, role, val)
			default:
				response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, "invalid role for space member", nil)
				return
			}
		}
	default:
		response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, "unknown share type", nil)
	}
}

// NotifyShare handles POST requests on /apps/files_sharing/api/v1/shares/(shareid)/notify.
func (h *Handler) NotifyShare(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	opaqueID := strings.TrimSpace(r.PathValue("shareid"))
	if opaqueID == "" {
		opaqueID = strings.TrimSpace(r.FormValue("share_id"))
	}
	if opaqueID == "" {
		response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, "missing share id", nil)
		return
	}

	c, err := service.Gateway(ctx)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error getting grpc gateway client", err)
		return
	}

	shareRes, err := c.GetShare(ctx, &collaboration.GetShareRequest{
		Ref: &collaboration.ShareReference{
			Spec: &collaboration.ShareReference_Id{
				Id: &collaboration.ShareId{
					OpaqueId: opaqueID,
				},
			},
		},
	})
	if err != nil || shareRes.Status.Code == rpc.Code_CODE_NOT_FOUND {
		h.Log.Error().Err(err).Msg("error getting share")
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error getting share", err)
		return
	}

	granter, ok := appctx.ContextGetUser(ctx)
	if !ok || granter == nil {
		h.Log.Error().Err(err).Msgf("error getting granter data")
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error getting granter data", err)
		return
	}

	resourceID := shareRes.Share.ResourceId
	statInfo, status, err := h.getResourceInfoByID(ctx, c, resourceID)
	if err != nil {
		h.Log.Error().Err(err).Msg("error mapping share data")
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error mapping share data", err)
		return
	}
	if status.Code != rpc.Code_CODE_OK {
		if status.Code == rpc.Code_CODE_PERMISSION_DENIED {
			response.WriteOCSError(w, r, http.StatusForbidden, "AddGrant permission is required to send a reminder", nil)
			return
		}
		h.Log.Error().Str("code", status.Code.String()).Str("message", status.Message).Msg("error mapping share data")
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error mapping share data", nil)
		return
	}
	if !statInfo.GetPermissionSet().GetAddGrant() {
		response.WriteOCSError(w, r, http.StatusForbidden, "AddGrant permission is required to send a reminder", nil)
		return
	}

	var recipient string

	granteeType := shareRes.Share.Grantee.Type
	if granteeType == provider.GranteeType_GRANTEE_TYPE_USER {
		granteeID := shareRes.Share.Grantee.GetUserId().OpaqueId
		granteeRes, err := c.GetUserByClaim(ctx, &userpb.GetUserByClaimRequest{
			Claim:                  "username",
			Value:                  granteeID,
			SkipFetchingUserGroups: true,
		})
		if err != nil {
			response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error getting grantee data", err)
			return
		}

		recipient, err = h.SendShareNotification(ctx, c, model.EventShareCreation, opaqueID, granter, granteeRes.User, statInfo)
		if err != nil {
			response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error sending share notification", err)
			return
		}
	} else if granteeType == provider.GranteeType_GRANTEE_TYPE_GROUP {
		granteeID := shareRes.Share.Grantee.GetGroupId().OpaqueId
		granteeRes, err := c.GetGroupByClaim(ctx, &grouppb.GetGroupByClaimRequest{
			Claim:               "group_name",
			Value:               granteeID,
			SkipFetchingMembers: true,
		})
		if err != nil {
			response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error getting grantee data", err)
			return
		}

		recipient, err = h.SendShareNotification(ctx, c, model.EventShareCreation, opaqueID, granter, granteeRes.Group, statInfo)
		if err != nil {
			response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error sending share notification", err)
			return
		}
	}

	w.WriteHeader(http.StatusOK)
	w.Header().Add("Content-Type", "application/json")
	rb, _ := json.Marshal(map[string]any{"recipients": []string{recipient}})
	_, err = w.Write(rb)
	if err != nil {
		h.Log.Error().Err(err).Msg("error writing response")
	}
}

// SendShareNotification sends a notification with information from a Share. It
// returns the resolved recipient and an error when publishing the event fails,
// so the caller can surface it rather than silently returning success.
func (h *Handler) SendShareNotification(ctx context.Context, client gateway.GatewayAPIClient, eventType, opaqueID string, granter *userpb.User, grantee any, statInfo *provider.ResourceInfo) (string, error) {
	var recipient *userpb.User
	var recipientName string
	var recipientUsername string
	recipientIsGroup := false

	if u, ok := grantee.(*userpb.User); ok {
		recipient = u
		recipientUsername = u.GetUsername()
		recipientName = u.GetDisplayName()
		if recipientName == "" {
			recipientName = recipientUsername
		}
	} else if g, ok := grantee.(*grouppb.Group); ok {
		recipientUsername = g.GetGroupName()
		recipientName = g.GetDisplayName()
		if recipientName == "" {
			recipientName = recipientUsername
		}
		// A group has no account of its own, the notification goes to its
		// mailing list address.
		recipient = &userpb.User{
			Username:    recipientUsername,
			DisplayName: recipientName,
			Mail:        g.GetMail(),
		}
		recipientIsGroup = true
	}

	recipientMail := strings.TrimSpace(recipient.GetMail())
	if recipientMail == "" {
		h.Log.Debug().Msgf("notification trigger %s skipped because recipient is empty", opaqueID)
		return recipientMail, nil
	}

	templateData := map[string]any{
		"share_id":               opaqueID,
		"recipient":              recipientMail,
		"recipient_display_name": recipientName,
		"recipient_username":     recipientUsername,
		"recipient_is_group":     recipientIsGroup,
		"sender_display_name":    granter.GetDisplayName(),
		"sender_username":        granter.GetUsername(),
		"sender_mail":            granter.GetMail(),
		"resource_id":            spaces.EncodeToStringifiedResourceID(statInfo.GetId()),
		"resource_name":          statInfo.GetName(),
		"resource_path":          statInfo.GetPath(),
		"resource_type":          statInfo.GetType().String(),
	}

	// PublishEvent is restricted to reva daemons. Re-sign this request's token with
	// the machine scope, keeping the acting user (the granter) unchanged.
	publishCtx, err := scope.ContextWithMachineScope(ctx)
	if err != nil {
		return recipientMail, fmt.Errorf("failed to elevate context for share notification: %w", err)
	}

	event := notifications.EncodeEvent(eventType, []*userpb.User{recipient}, templateData)
	res, err := client.PublishEvent(publishCtx, &gateway.PublishEventRequest{Event: event})
	if err != nil {
		return recipientMail, fmt.Errorf("failed to send share notification event: %w", err)
	}
	if code := res.GetStatus().GetCode(); code != rpc.Code_CODE_OK {
		return recipientMail, fmt.Errorf("gateway rejected share notification event %q for share %s: %s (%s)", eventType, opaqueID, code.String(), res.GetStatus().GetMessage())
	}

	return recipientMail, nil
}

const folderOnlyPermissions = permissions.PermissionCreate | permissions.PermissionDelete

// A file editor can be requested directly or result from removing create and delete.
func roleFor(p permissions.OcsPermissions, federatedFile bool) *permissions.Role {
	if federatedFile && p&^permissions.PermissionCreate == permissions.PermissionRead|permissions.PermissionWrite {
		return permissions.NewFileEditorRole()
	}
	return permissions.RoleFromOCSPermissions(p)
}

func (h *Handler) extractPermissions(w http.ResponseWriter, r *http.Request, ri *provider.ResourceInfo, shareType int, defaultPermissions *permissions.Role) (*permissions.Role, []byte, error) {
	reqRole, reqPermissions := r.FormValue("role"), r.FormValue("permissions")
	var role *permissions.Role

	isFile := ri.GetType() == provider.ResourceType_RESOURCE_TYPE_FILE
	federatedFile := isFile && shareType == int(conversions.ShareTypeFederatedCloudShare)

	// the share role overrides the requested permissions
	if reqRole != "" {
		role = permissions.RoleFromName(reqRole)
	} else {
		// map requested permissions
		if reqPermissions == "" {
			// TODO default link vs user share
			role = defaultPermissions
		} else {
			pint, err := strconv.Atoi(reqPermissions)
			if err != nil {
				response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, "permissions must be an integer", nil)
				return nil, nil, err
			}
			perm, err := permissions.NewPermissions(pint)
			if err != nil {
				if err == permissions.ErrPermissionNotInRange {
					response.WriteOCSError(w, r, http.StatusNotFound, err.Error(), nil)
				} else {
					response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, err.Error(), nil)
				}
				return nil, nil, err
			}
			role = roleFor(perm, federatedFile)
		}
	}

	perms := role.OCSPermissions()
	if isFile {
		// Single file shares should never have delete or create permissions
		perms &^= folderOnlyPermissions
		if perms == permissions.PermissionInvalid {
			response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, "Cannot set the requested share permissions", nil)
			return nil, nil, errors.New("cannot set the requested share permissions")
		}
	}

	// add a deny permission only if the user has the grant to deny (ResourcePermissions.DenyGrant == true)
	if perms == permissions.PermissionNone {
		if !ri.PermissionSet.DenyGrant {
			response.WriteOCSError(w, r, http.StatusNotFound, "Cannot set the requested share permissions: no deny grant on resource", nil)
			return nil, nil, errors.New("cannot set the requested share permissions")
		}
	} else {
		existingPermissions := permissions.RoleFromResourcePermissions(ri.PermissionSet).OCSPermissions()
		if perms == permissions.PermissionInvalid || !existingPermissions.Contain(perms) {
			response.WriteOCSError(w, r, http.StatusNotFound, "Cannot set the requested share permissions", nil)
			return nil, nil, errors.New("cannot set the requested share permissions")
		}
	}

	role = roleFor(perms, federatedFile)
	roleMap := map[string]string{"name": role.Name}
	val, err := json.Marshal(roleMap)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "could not encode role", err)
		return nil, nil, err
	}

	return role, val, nil
}

// PublicShareContextName represent cross boundaries context for the name of the public share.
type PublicShareContextName string

// GetShare handles GET requests on /apps/files_sharing/api/v1/shares/(shareid).
func (h *Handler) GetShare(w http.ResponseWriter, r *http.Request) {
	var share *conversions.ShareData
	var resourceID *provider.ResourceId
	shareID := r.PathValue("shareid")
	ctx := r.Context()
	log := appctx.GetLogger(r.Context())
	log.Debug().Str("shareID", shareID).Msg("get share by id")
	client, err := service.Gateway(ctx)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error getting grpc gateway client", err)
		return
	}

	log.Debug().Str("shareID", shareID).Msg("get public share by id")
	psRes, err := client.GetPublicShare(r.Context(), &link.GetPublicShareRequest{
		Ref: &link.PublicShareReference{
			Spec: &link.PublicShareReference_Id{
				Id: &link.PublicShareId{
					OpaqueId: shareID,
				},
			},
		},
	})

	// FIXME: the backend is returning an err when the public share is not found
	// the below code can be uncommented once error handling is normalized
	// to return Code_CODE_NOT_FOUND when a public share was not found
	/*
		if err != nil {
			response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error making GetPublicShare grpc request", err)
			return
		}

		if psRes.Status.Code != rpc.Code_CODE_OK && psRes.Status.Code != rpc.Code_CODE_NOT_FOUND {
			logger.Error().Err(err).Msgf("grpc get public share request failed, code: %v", psRes.Status.Code.String)
			response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "grpc get public share request failed", err)
			return
		}

	*/

	if err == nil && psRes.GetShare() != nil {
		share = conversions.PublicShare2ShareData(psRes.Share, r)
		resourceID = psRes.Share.ResourceId
	}

	if share == nil {
		// check if we have a user share
		log.Debug().Str("shareID", shareID).Msg("get user share by id")
		uRes, err := client.GetShare(r.Context(), &collaboration.GetShareRequest{
			Ref: &collaboration.ShareReference{
				Spec: &collaboration.ShareReference_Id{
					Id: &collaboration.ShareId{
						OpaqueId: shareID,
					},
				},
			},
		})

		// FIXME: the backend is returning an err when the public share is not found
		// the below code can be uncommented once error handling is normalized
		// to return Code_CODE_NOT_FOUND when a public share was not found
		/*
			if err != nil {
				response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error making GetShare grpc request", err)
				return
			}

			if uRes.Status.Code != rpc.Code_CODE_OK && uRes.Status.Code != rpc.Code_CODE_NOT_FOUND {
				log.Error().Err(err).Msgf("grpc get user share request failed, code: %v", uRes.Status.Code)
				response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "grpc get user share request failed", err)
				return
			}
		*/

		if err == nil && uRes.GetShare() != nil {
			resourceID = uRes.Share.ResourceId
			share, err = conversions.CS3Share2ShareData(ctx, uRes.Share)
			if err != nil {
				response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error mapping share data", err)
				return
			}
		}
	}

	if share == nil {
		log.Debug().Str("shareID", shareID).Msg("no share found with this id")
		response.WriteOCSError(w, r, response.MetaNotFound.StatusCode, "share not found", nil)
		return
	}

	info, status, err := h.getResourceInfoByID(ctx, client, resourceID)
	if err != nil {
		log.Error().Err(err).Msg("error mapping share data")
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error mapping share data", err)
		return
	}

	if status.Code != rpc.Code_CODE_OK {
		log.Error().Err(err).Str("status", status.Code.String()).Msg("error mapping share data")
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error mapping share data", err)
		return
	}

	err = h.addFileInfo(ctx, share, info)
	if err != nil {
		log.Error().Err(err).Msg("error mapping share data")
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error mapping share data", err)
	}
	h.mapUserIds(ctx, client, share)

	response.WriteOCSSuccess(w, r, []*conversions.ShareData{share})
}

// UpdateShare handles PUT requests on /apps/files_sharing/api/v1/shares/(shareid).
func (h *Handler) UpdateShare(w http.ResponseWriter, r *http.Request) {
	shareID := r.PathValue("shareid")
	// FIXME: isPublicShare is already doing a GetShare and GetPublicShare,
	// we should just reuse that object when doing updates
	if h.isPublicShare(r, shareID) {
		h.updatePublicShare(w, r, shareID)
		return
	}
	if federated := h.lookupFederatedShare(r, shareID); federated != nil {
		h.updateFederatedShare(w, r, shareID, federated.GetResourceId())
		return
	}
	h.updateShare(w, r, shareID) // TODO PUT is used with incomplete data to update a share}
}

func (h *Handler) updateShare(w http.ResponseWriter, r *http.Request, shareID string) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	pval := r.FormValue("permissions")
	if pval == "" {
		response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, "permissions missing", nil)
		return
	}

	pint, err := strconv.Atoi(pval)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, "permissions must be an integer", nil)
		return
	}
	perms, err := permissions.NewPermissions(pint)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, err.Error(), nil)
		return
	}

	client, err := service.Gateway(ctx)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error getting grpc gateway client", err)
		return
	}

	uReq := &collaboration.UpdateShareRequest{
		Ref: &collaboration.ShareReference{
			Spec: &collaboration.ShareReference_Id{
				Id: &collaboration.ShareId{
					OpaqueId: shareID,
				},
			},
		},
		Field: &collaboration.UpdateShareRequest_UpdateField{
			Field: &collaboration.UpdateShareRequest_UpdateField_Permissions{
				Permissions: &collaboration.SharePermissions{
					// this completely overwrites the permissions for this user
					Permissions: permissions.RoleFromOCSPermissions(perms).CS3ResourcePermissions(),
				},
			},
		},
	}
	uRes, err := client.UpdateShare(ctx, uReq)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error sending a grpc update share request", err)
		return
	}

	if uRes.Status.Code != rpc.Code_CODE_OK {
		if uRes.Status.Code == rpc.Code_CODE_NOT_FOUND {
			response.WriteOCSError(w, r, response.MetaNotFound.StatusCode, "not found", nil)
			return
		}
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "grpc update share request failed", err)
		return
	}

	share, err := conversions.CS3Share2ShareData(ctx, uRes.Share)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error mapping share data", err)
		return
	}

	statReq := provider.StatRequest{Ref: &provider.Reference{
		ResourceId: uRes.Share.ResourceId,
	}}

	statRes, err := client.Stat(r.Context(), &statReq)
	if err != nil {
		log.Debug().Err(err).Str("shares", "update user share").Msg("error during stat")
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "missing resource information", fmt.Errorf("error getting resource information"))
		return
	}

	if statRes.Status.Code != rpc.Code_CODE_OK {
		if statRes.Status.Code == rpc.Code_CODE_NOT_FOUND {
			response.WriteOCSError(w, r, response.MetaNotFound.StatusCode, "update user share: resource not found", err)
			return
		}

		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "grpc stat request failed for stat after updating user share", err)
		return
	}

	err = h.addFileInfo(r.Context(), share, statRes.Info)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, err.Error(), err)
		return
	}
	h.mapUserIds(ctx, client, share)

	response.WriteOCSSuccess(w, r, share)
}

func (h *Handler) updateFederatedShare(w http.ResponseWriter, r *http.Request, shareID string, resourceID *provider.ResourceId) {
	ctx := r.Context()

	pval := r.FormValue("permissions")
	if pval == "" {
		response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, "permissions missing", nil)
		return
	}

	pint, err := strconv.Atoi(pval)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, "permissions must be an integer", nil)
		return
	}
	perms, err := permissions.NewPermissions(pint)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, err.Error(), nil)
		return
	}

	client, err := service.Gateway(ctx)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error getting grpc gateway client", err)
		return
	}

	role := permissions.RoleFromOCSPermissions(perms)
	// OCS replies include create for a file editor's upload right.
	// Only strip delete from a recognized editor role.
	filePerms := perms &^ permissions.PermissionCreate
	if role.Name == permissions.RoleEditor {
		filePerms = role.OCSPermissions() &^ folderOnlyPermissions
	}
	if fileRole := roleFor(filePerms, true); fileRole.Name == permissions.RoleFileEditor {
		if resourceID == nil {
			response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "missing shared resource ID", nil)
			return
		}
		info, status, err := h.getResourceInfoByID(ctx, client, resourceID)
		if err != nil || status.GetCode() != rpc.Code_CODE_OK || info == nil {
			response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error getting shared resource information", err)
			return
		}
		if info.GetType() == provider.ResourceType_RESOURCE_TYPE_FILE {
			role = fileRole
		}
	}

	updateRes, err := client.UpdateOCMShare(ctx, &ocmv1beta1.UpdateOCMShareRequest{
		Ref: &ocmv1beta1.ShareReference{
			Spec: &ocmv1beta1.ShareReference_Id{
				Id: &ocmv1beta1.ShareId{
					OpaqueId: shareID,
				},
			},
		},
		Field: []*ocmv1beta1.UpdateOCMShareRequest_UpdateField{
			{
				Field: &ocmv1beta1.UpdateOCMShareRequest_UpdateField_AccessMethods{
					AccessMethods: &ocmv1beta1.AccessMethod{
						Term: &ocmv1beta1.AccessMethod_WebdavOptions{
							WebdavOptions: &ocmv1beta1.WebDAVAccessMethod{
								Permissions: role.CS3ResourcePermissions(),
							},
						},
					},
				},
			},
			{
				Field: &ocmv1beta1.UpdateOCMShareRequest_UpdateField_AccessMethods{
					AccessMethods: &ocmv1beta1.AccessMethod{
						Term: &ocmv1beta1.AccessMethod_WebappOptions{
							WebappOptions: &ocmv1beta1.WebappAccessMethod{
								Permissions: role.CS3ResourcePermissions(),
							},
						},
					},
				},
			},
		},
	})
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error sending a grpc update share request", err)
		return
	}

	if updateRes.Status.Code != rpc.Code_CODE_OK {
		if updateRes.Status.Code == rpc.Code_CODE_NOT_FOUND {
			response.WriteOCSError(w, r, response.MetaNotFound.StatusCode, "not found", nil)
			return
		}
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "grpc update share request failed", err)
		return
	}

	response.WriteOCSSuccess(w, r, []*conversions.ShareData{})
}

// RemoveShare handles DELETE requests on /apps/files_sharing/api/v1/shares/(shareid).
func (h *Handler) RemoveShare(w http.ResponseWriter, r *http.Request) {
	shareID := r.PathValue("shareid")
	switch {
	case h.isPublicShare(r, shareID):
		h.removePublicShare(w, r, shareID)
	case h.isUserShare(r, shareID):
		h.removeUserShare(w, r, shareID)
	case h.lookupFederatedShare(r, shareID) != nil:
		h.removeFederatedShare(w, r, shareID)
	default:
		// The request is a remove space member request.
		h.removeSpaceMember(w, r, shareID)
	}
}

// ListShares handles GET requests on /apps/files_sharing/api/v1/shares.
func (h *Handler) ListShares(w http.ResponseWriter, r *http.Request) {
	if r.FormValue("shared_with_me") != "" {
		var err error
		listSharedWithMe, err := strconv.ParseBool(r.FormValue("shared_with_me"))
		if err != nil {
			response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error mapping share data", err)
		}
		if listSharedWithMe {
			h.listSharesWithMe(w, r)
			return
		}
	}
	h.listSharesWithOthers(w, r)
}

const (
	ocsStateUnknown  = -1
	ocsStateAccepted = 0
	ocsStatePending  = 1
	ocsStateRejected = 2
)

func (h *Handler) listSharesWithMe(w http.ResponseWriter, r *http.Request) {
	// which pending state to list
	state := r.FormValue("state")
	stateFilter := getStateFilter(state)

	log := appctx.GetLogger(r.Context())
	ctx := r.Context()
	client, err := service.Gateway(ctx)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error getting grpc gateway client", err)
		return
	}

	var pinfo *provider.ResourceInfo
	p := r.URL.Query().Get("path")
	// we need to lookup the resource id so we can filter the list of shares later
	if p != "" {
		// prefix the path with the owners home, because ocs share requests are relative to the home dir
		target, err := h.fullPath(ctx, r.FormValue("path"))
		if err != nil {
			response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error resolving path", err)
			return
		}

		var status *rpc.Status
		pinfo, status, err = h.getResourceInfoByPath(ctx, client, target)
		if err != nil {
			response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error sending a grpc stat request", err)
			return
		}
		if status.Code != rpc.Code_CODE_OK {
			switch status.Code {
			case rpc.Code_CODE_NOT_FOUND:
				response.WriteOCSError(w, r, response.MetaNotFound.StatusCode, "path not found", nil)
			case rpc.Code_CODE_PERMISSION_DENIED:
				response.WriteOCSError(w, r, response.MetaUnauthorized.StatusCode, "permission denied", nil)
			default:
				response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "grpc stat request failed", nil)
			}
			return
		}
	}

	filters := []*collaboration.Filter{}
	var shareTypes []string
	shareTypesParam := r.URL.Query().Get("share_types")
	if shareTypesParam != "" {
		shareTypes = strings.Split(shareTypesParam, ",")
	}
	for _, s := range shareTypes {
		if s == "" {
			continue
		}
		shareType, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, "invalid share type", err)
			return
		}
		switch shareType {
		case int(conversions.ShareTypeUser):
			filters = append(filters, share.UserGranteeFilter())
		case int(conversions.ShareTypeGroup):
			filters = append(filters, share.GroupGranteeFilter())
		}
	}

	if len(shareTypes) != 0 && len(filters) == 0 {
		// If a share_types filter was set for anything other than user or group shares just return an empty response
		response.WriteOCSSuccess(w, r, []*conversions.ShareData{})
		return
	}

	lrsRes, err := client.ListReceivedShares(ctx, &collaboration.ListReceivedSharesRequest{Filters: filters})
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error sending a grpc ListReceivedShares request", err)
		return
	}

	if lrsRes.Status.Code != rpc.Code_CODE_OK {
		if lrsRes.Status.Code == rpc.Code_CODE_NOT_FOUND {
			response.WriteOCSError(w, r, response.MetaNotFound.StatusCode, "not found", nil)
			return
		}
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "grpc ListReceivedShares request failed", err)
		return
	}

	// in a jailed namespace we have to point to the mount point in the users /Shares jail
	// to do that we have to list the /Shares jail and use those paths instead of stating the shared resources
	// The stat results would start with a path outside the jail and thus be inaccessible

	var shareJailInfos []*provider.ResourceInfo

	if h.sharePrefix != "/" {
		// we only need the path from the share jail for accepted shares
		if stateFilter == collaboration.ShareState_SHARE_STATE_ACCEPTED || stateFilter == ocsStateUnknown {
			// only log errors. They may happen but we can continue trying to at least list the shares
			lcRes, err := client.ListContainer(ctx, &provider.ListContainerRequest{
				Ref: &provider.Reference{Path: path.Join(h.homeNamespace, h.sharePrefix)},
			})
			if err != nil || lcRes.Status.Code != rpc.Code_CODE_OK {
				h.logProblems(lcRes.GetStatus(), err, "could not list container, continuing without share jail path info", log)
			} else {
				shareJailInfos = lcRes.Infos
			}
		}
	}

	shares := make([]*conversions.ShareData, 0, len(lrsRes.GetShares()))

	var wg sync.WaitGroup
	workers := 50
	input := make(chan *collaboration.ReceivedShare, len(lrsRes.GetShares()))
	output := make(chan *conversions.ShareData, len(lrsRes.GetShares()))
	timeoutContext, cancel := context.WithTimeout(ctx, time.Duration(time.Millisecond*20000))
	defer cancel()

	for range workers {
		wg.Add(1)
		go func(ctx context.Context, client gateway.GatewayAPIClient, input chan *collaboration.ReceivedShare, output chan *conversions.ShareData, wg *sync.WaitGroup) {
			defer wg.Done()

			for rs := range input {
				if stateFilter != ocsStateUnknown && rs.GetState() != stateFilter {
					return
				}
				var info *provider.ResourceInfo
				if pinfo != nil {
					// check if the shared resource matches the path resource
					if !utils.ResourceIDEqual(rs.Share.ResourceId, pinfo.Id) {
						// try next share
						return
					}
					// we can reuse the stat info
					info = pinfo
				} else {
					var status *rpc.Status
					info, status, err = h.getResourceInfoByID(ctx, client, rs.Share.ResourceId)
					if err != nil || status.Code != rpc.Code_CODE_OK {
						h.logProblems(status, err, "could not stat, skipping", log)
						output <- nil
						return
					}
				}

				data, err := conversions.CS3Share2ShareData(r.Context(), rs.Share)
				if err != nil {
					log.Debug().Interface("share", rs.Share.Id).Err(err).Msg("CS3Share2ShareData call failes, skipping")
					output <- nil
					return
				}

				data.State = mapState(rs.GetState())

				if err := h.addFileInfo(ctx, data, info); err != nil {
					log.Debug().Interface("received_share", rs.Share.Id).Err(err).Msg("could not add file info, skipping")
					output <- nil
					return
				}
				h.mapUserIds(r.Context(), client, data)

				if data.State == ocsStateAccepted {
					// only accepted shares can be accessed when jailing users into their home.
					// in this case we cannot stat shared resources that are outside the users home (/home),
					// the path (/users/u-u-i-d/foo) will not be accessible

					// in a global namespace we can access the share using the full path
					// in a jailed namespace we have to point to the mount point in the users /Shares jail
					// - needed for oc10 hot migration
					// or use the /dav/spaces/<space id> endpoint?

					// list /Shares and match fileids with list of received shares
					// - only works for a /Shares folder jail
					// - does not work for freely mountable shares as in oc10 because we would need to iterate over the whole tree, there is no listing of mountpoints, yet

					// can we return the mountpoint when the gateway resolves the listing of shares?
					// - no, the gateway only sees the same list any has the same options as the ocs service
					// - we would need to have a list of mountpoints for the shares -> owncloudstorageprovider for hot migration

					// best we can do for now is stat the /Shares jail if it is set and return those paths

					// if we are in a jail and the current share has been accepted use the stat from the share jail
					// Needed because received shares can be jailed in a folder in the users home

					if h.sharePrefix != "/" {
						// if we have share jail infos use them to build the path
						if sji := findMatch(shareJailInfos, rs.Share.ResourceId); sji != nil {
							// override path with info from share jail
							data.FileTarget = path.Join(h.sharePrefix, path.Base(sji.Path))
							data.Path = path.Join(h.sharePrefix, path.Base(sji.Path))
						} else {
							data.FileTarget = path.Join(h.sharePrefix, path.Base(info.Path))
							data.Path = path.Join(h.sharePrefix, path.Base(info.Path))
						}
					} else {
						data.FileTarget = info.Path
						data.Path = info.Path
					}
				}

				output <- data
			}
		}(timeoutContext, client, input, output, &wg)
	}

	for _, share := range lrsRes.GetShares() {
		input <- share
	}
	close(input)
	wg.Wait()
	close(output)

	for s := range output {
		if s != nil {
			shares = append(shares, s)
		}
	}

	if h.listOCMShares {
		// include ocm shares in the response
		stateFilter := getOCMStateFilter(state)
		lst, err := h.listReceivedFederatedShares(ctx, client, stateFilter)
		if err != nil {
			log.Err(err).Msg("error listing received ocm shares")
			response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error listing received ocm shares", err)
			return
		}
		shares = append(shares, lst...)
	}

	response.WriteOCSSuccess(w, r, shares)
}

func findMatch(shareJailInfos []*provider.ResourceInfo, id *provider.ResourceId) *provider.ResourceInfo {
	for i := range shareJailInfos {
		if shareJailInfos[i].Id != nil && shareJailInfos[i].Id.StorageId == id.StorageId && shareJailInfos[i].Id.OpaqueId == id.OpaqueId {
			return shareJailInfos[i]
		}
	}
	return nil
}

func (h *Handler) listSharesWithOthers(w http.ResponseWriter, r *http.Request) {
	shares := make([]*conversions.ShareData, 0)

	ctx := r.Context()
	log := appctx.GetLogger(ctx)
	user, ok := appctx.ContextGetUser(ctx)

	if !ok {
		return
	}

	filters := []*collaboration.Filter{
		&collaboration.Filter{
			Type: collaboration.Filter_TYPE_CREATOR,
			Term: &collaboration.Filter_Creator{
				Creator: user.Id,
			},
		},
	}
	linkFilters := []*link.ListPublicSharesRequest_Filter{
		&link.ListPublicSharesRequest_Filter{
			Type: link.ListPublicSharesRequest_Filter_TYPE_CREATOR,
			Term: &link.ListPublicSharesRequest_Filter_Creator{
				Creator: user.Id,
			},
		},
	}
	var e error

	// shared with others
	p := r.URL.Query().Get("path")
	if p != "" {
		// prefix the path with the owners home, because ocs share requests are relative to the home dir
		filters, linkFilters, e = h.addFilters(w, r, h.homeNamespace)
		if e != nil {
			// result has been written as part of addFilters
			return
		}
	}

	var shareTypes []string
	shareTypesParam := r.URL.Query().Get("share_types")
	if shareTypesParam != "" {
		shareTypes = strings.Split(shareTypesParam, ",")
	}

	listPublicShares := len(shareTypes) == 0 // if no share_types filter was set we want to list all share by default
	listUserShares := len(shareTypes) == 0   // if no share_types filter was set we want to list all share by default
	for _, s := range shareTypes {
		if s == "" {
			continue
		}
		shareType, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			response.WriteOCSError(w, r, response.MetaBadRequest.StatusCode, "invalid share type", err)
			return
		}

		switch shareType {
		case int(conversions.ShareTypeUser):
			listUserShares = true
			filters = append(filters, share.UserGranteeFilter())
		case int(conversions.ShareTypeGroup):
			listUserShares = true
			filters = append(filters, share.GroupGranteeFilter())
		case int(conversions.ShareTypePublicLink):
			listPublicShares = true
		}
	}

	if listPublicShares {
		publicShares, status, err := h.listPublicShares(r, linkFilters)
		h.logProblems(status, err, "could not listPublicShares", log)
		shares = append(shares, publicShares...)
	}
	if listUserShares {
		userShares, status, err := h.listUserShares(r, filters, p)
		h.logProblems(status, err, "could not listUserShares", log)
		shares = append(shares, userShares...)
	}

	response.WriteOCSSuccess(w, r, shares)
}

func (h *Handler) logProblems(s *rpc.Status, e error, msg string, log *zerolog.Logger) {
	if e != nil {
		// errors need to be taken care of
		log.Error().Err(e).Msg(msg)
	}
	if s != nil && s.Code != rpc.Code_CODE_OK {
		switch s.Code {
		// not found and permission denied can happen during normal operations
		case rpc.Code_CODE_NOT_FOUND:
			log.Debug().Interface("status", s).Msg(msg)
		case rpc.Code_CODE_PERMISSION_DENIED:
			log.Debug().Interface("status", s).Msg(msg)
		default:
			// anything else should not happen, someone needs to dig into it
			log.Error().Interface("status", s).Msg(msg)
		}
	}
}

func (h *Handler) addFilters(w http.ResponseWriter, r *http.Request, prefix string) ([]*collaboration.Filter, []*link.ListPublicSharesRequest_Filter, error) {
	collaborationFilters := []*collaboration.Filter{}
	linkFilters := []*link.ListPublicSharesRequest_Filter{}
	ctx := r.Context()

	// first check if the file exists
	client, err := service.Gateway(ctx)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error getting grpc gateway client", err)
		return nil, nil, err
	}

	target, err := h.extractReference(r)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error extracting reference from request", err)
		return nil, nil, err
	}
	info, status, err := h.getResourceInfoByPath(ctx, client, target.Path)
	if err != nil {
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "error sending a grpc stat request", err)
		return nil, nil, err
	}

	if status.Code != rpc.Code_CODE_OK {
		err = errors.New(status.Message)
		if status.Code == rpc.Code_CODE_NOT_FOUND {
			response.WriteOCSError(w, r, response.MetaNotFound.StatusCode, "not found", err)
			return nil, nil, err
		}
		response.WriteOCSError(w, r, response.MetaServerError.StatusCode, "grpc stat request failed", err)
		return nil, nil, err
	}

	collaborationFilters = append(collaborationFilters, share.ResourceIDFilter(info.Id))

	linkFilters = append(linkFilters, publicshare.ResourceIDFilter(info.Id))

	return collaborationFilters, linkFilters, nil
}

func (h *Handler) addFileInfo(ctx context.Context, s *conversions.ShareData, info *provider.ResourceInfo) error {
	log := appctx.GetLogger(ctx)
	if info != nil {
		// TODO The owner is not set in the storage stat metadata ...
		parsedMt, _, err := mime.ParseMediaType(info.MimeType)
		if err != nil {
			// Should never happen. We log anyways so that we know if it happens.
			log.Warn().Err(err).Msg("failed to parse mimetype")
		}
		s.MimeType = parsedMt
		// TODO STime:     &types.Timestamp{Seconds: info.Mtime.Seconds, Nanos: info.Mtime.Nanos},
		// TODO Storage: int
		var itemID string
		if h.EnableSpaces {
			itemID = spaces.EncodeToStringifiedResourceID(info.Id)
		} else {
			itemID = spaces.ResourceIdToString(info.Id)
		}

		s.ItemSource = itemID
		s.FileSource = s.ItemSource
		switch {
		case h.sharePrefix == "/":
			if h.EnableSpaces {
				relativePath, err := spaces.PathRelativeToSpaceRoot(info)
				if err != nil {
					return err
				}
				s.FileTarget = relativePath
				s.Path = relativePath
			} else {
				s.FileTarget = info.Id.StorageId
				s.Path = info.Path
			}
		case s.ShareType == conversions.ShareTypePublicLink:
			s.FileTarget = path.Join("/", path.Base(info.Path))
			s.Path = path.Join("/", path.Base(info.Path))
		default:
			s.FileTarget = path.Join(h.sharePrefix, path.Base(info.Path))
			s.Path = path.Join("/", path.Base(info.Path))
		}
		s.StorageID = storageIDPrefix + s.FileTarget
		// TODO FileParent:
		// item type
		s.ItemType = conversions.ResourceType(info.GetType()).String()

		// file owner might not yet be set. Use file info
		if s.UIDFileOwner == "" {
			s.UIDFileOwner = info.GetOwner().GetOpaqueId()
		}
		// share owner might not yet be set. Use file info
		if s.UIDOwner == "" {
			s.UIDOwner = info.GetOwner().GetOpaqueId()
		}
	}
	return nil
}

// mustGetIdentifiers always returns a struct with identifiers, if the user or group could not be found they will all be empty.
func (h *Handler) mustGetIdentifiers(ctx context.Context, client gateway.GatewayAPIClient, id string, isGroup bool) *userIdentifiers {
	log := appctx.GetLogger(ctx).With().Str("id", id).Logger()
	if id == "" {
		return &userIdentifiers{}
	}

	if idIf, err := h.userIdentifierCache.Get(id); err == nil {
		return idIf.(*userIdentifiers)
	}

	log.Trace().Msg("cache miss")
	var ui *userIdentifiers

	if isGroup {
		res, err := client.GetGroup(ctx, &grouppb.GetGroupRequest{
			GroupId: &grouppb.GroupId{
				OpaqueId: id,
			},
			SkipFetchingMembers: true,
		})
		if err != nil {
			log.Err(err).Msg("could not look up group")
			return &userIdentifiers{}
		}
		if res.GetStatus().GetCode() != rpc.Code_CODE_OK {
			log.Err(err).
				Int32("code", int32(res.GetStatus().GetCode())).
				Str("message", res.GetStatus().GetMessage()).
				Msg("get group call failed")
			return &userIdentifiers{}
		}
		if res.Group == nil {
			log.Debug().
				Int32("code", int32(res.GetStatus().GetCode())).
				Str("message", res.GetStatus().GetMessage()).
				Msg("group not found")
			return &userIdentifiers{}
		}
		ui = &userIdentifiers{
			DisplayName: res.Group.DisplayName,
			Username:    res.Group.GroupName,
			Mail:        res.Group.Mail,
		}
	} else {
		res, err := client.GetUser(ctx, &userpb.GetUserRequest{
			UserId: &userpb.UserId{
				OpaqueId: id,
			},
			SkipFetchingUserGroups: true,
		})
		if err != nil {
			log.Err(err).Msg("could not look up user")
			return &userIdentifiers{}
		}
		if res.GetStatus().GetCode() != rpc.Code_CODE_OK {
			log.Err(err).
				Int32("code", int32(res.GetStatus().GetCode())).
				Str("message", res.GetStatus().GetMessage()).
				Msg("get user call failed")
			return &userIdentifiers{}
		}
		if res.User == nil {
			log.Debug().
				Int32("code", int32(res.GetStatus().GetCode())).
				Str("message", res.GetStatus().GetMessage()).
				Msg("user not found")
			return &userIdentifiers{}
		}
		ui = &userIdentifiers{
			DisplayName: res.User.DisplayName,
			Username:    res.User.Username,
			Mail:        res.User.Mail,
		}
	}
	_ = h.userIdentifierCache.Set(id, ui)
	log.Trace().Str("id", id).Msg("cache update")
	return ui
}

func (h *Handler) mapUserIds(ctx context.Context, client gateway.GatewayAPIClient, s *conversions.ShareData) {
	if s.UIDOwner != "" {
		owner := h.mustGetIdentifiers(ctx, client, s.UIDOwner, false)
		s.UIDOwner = owner.Username
		if s.DisplaynameOwner == "" {
			s.DisplaynameOwner = owner.DisplayName
		}
		if s.AdditionalInfoFileOwner == "" {
			s.AdditionalInfoFileOwner = h.getAdditionalInfoAttribute(ctx, owner)
		}
	}

	if s.UIDFileOwner != "" {
		fileOwner := h.mustGetIdentifiers(ctx, client, s.UIDFileOwner, false)
		s.UIDFileOwner = fileOwner.Username
		if s.DisplaynameFileOwner == "" {
			s.DisplaynameFileOwner = fileOwner.DisplayName
		}
		if s.AdditionalInfoOwner == "" {
			s.AdditionalInfoOwner = h.getAdditionalInfoAttribute(ctx, fileOwner)
		}
	}

	if s.ShareWith != "" && s.ShareWith != "***redacted***" {
		shareWith := h.mustGetIdentifiers(ctx, client, s.ShareWith, s.ShareType == conversions.ShareTypeGroup)
		s.ShareWith = shareWith.Username
		if s.ShareWithDisplayname == "" {
			s.ShareWithDisplayname = shareWith.DisplayName
		}
		if s.ShareWithAdditionalInfo == "" {
			s.ShareWithAdditionalInfo = h.getAdditionalInfoAttribute(ctx, shareWith)
		}
	}
}

func (h *Handler) getAdditionalInfoAttribute(ctx context.Context, u *userIdentifiers) string {
	var buf bytes.Buffer
	if err := h.additionalInfoTemplate.Execute(&buf, u); err != nil {
		log := appctx.GetLogger(ctx)
		log.Warn().Err(err).Msg("failed to parse additional info template")
		return ""
	}
	return buf.String()
}

func (h *Handler) getResourceInfoByPath(ctx context.Context, client gateway.GatewayAPIClient, path string) (*provider.ResourceInfo, *rpc.Status, error) {
	return h.getResourceInfo(ctx, client, path, &provider.Reference{
		Path: path,
	})
}

func (h *Handler) getResourceInfoByID(ctx context.Context, client gateway.GatewayAPIClient, id *provider.ResourceId) (*provider.ResourceInfo, *rpc.Status, error) {
	return h.getResourceInfo(ctx, client, resourceid.OwnCloudResourceIDWrap(id), &provider.Reference{ResourceId: id})
}

// getResourceInfo retrieves the resource info to a target.
// This method utilizes caching if it is enabled.
func (h *Handler) getResourceInfo(ctx context.Context, client gateway.GatewayAPIClient, key string, ref *provider.Reference) (*provider.ResourceInfo, *rpc.Status, error) {
	var pinfo *provider.ResourceInfo
	var status *rpc.Status
	var err error
	var foundInCache bool
	if h.resourceInfoCacheTTL > 0 && h.resourceInfoCache != nil {
		if pinfo, err = h.resourceInfoCache.Get(key); err == nil {
			status = &rpc.Status{Code: rpc.Code_CODE_OK}
			foundInCache = true
		}
	}
	if !foundInCache {
		statReq := &provider.StatRequest{
			Ref: ref,
		}

		statRes, err := client.Stat(ctx, statReq)
		if err != nil {
			return nil, nil, err
		}

		if statRes.GetStatus() == nil {
			return nil, nil, errors.New("missing status in stat response")
		}
		if statRes.Status.Code != rpc.Code_CODE_OK {
			return nil, statRes.Status, nil
		}

		pinfo = statRes.GetInfo()
		status = statRes.Status
		if h.resourceInfoCacheTTL > 0 {
			_ = h.resourceInfoCache.SetWithExpire(key, pinfo, h.resourceInfoCacheTTL)
		}
	}

	return pinfo, status, nil
}

func (h *Handler) createCs3Share(ctx context.Context, r *http.Request, client gateway.GatewayAPIClient, req *collaboration.CreateShareRequest, info *provider.ResourceInfo) (*conversions.ShareData, error) {
	createShareResponse, err := client.CreateShare(ctx, req)
	if err != nil {
		return nil, err
	}
	if createShareResponse.Status.Code != rpc.Code_CODE_OK {
		if createShareResponse.Status.Code == rpc.Code_CODE_NOT_FOUND {
			return nil, nil
		}
		if createShareResponse.Status.Code == rpc.Code_CODE_ABORTED {
			if conflictErr := sharehierarchy.UnmarshalHierarchyConflictError(createShareResponse.Status.Message); conflictErr != nil {
				return nil, conflictErr
			}
		}
		return nil, errors.New(createShareResponse.Status.Message)
	}
	s, err := conversions.CS3Share2ShareData(ctx, createShareResponse.Share)
	if err != nil {
		return nil, err
	}
	err = h.addFileInfo(ctx, s, info)
	if err != nil {
		return nil, err
	}
	h.mapUserIds(ctx, client, s)

	return s, nil
}

func mapState(state collaboration.ShareState) int {
	var mapped int
	switch state {
	case collaboration.ShareState_SHARE_STATE_PENDING:
		mapped = ocsStateAccepted
		// mapped = ocsStatePending
	case collaboration.ShareState_SHARE_STATE_ACCEPTED:
		mapped = ocsStateAccepted
	case collaboration.ShareState_SHARE_STATE_REJECTED:
		mapped = ocsStateRejected
	default:
		mapped = ocsStateUnknown
	}
	return mapped
}

func mapOCMState(state ocmv1beta1.ShareState) int {
	switch state {
	case ocmv1beta1.ShareState_SHARE_STATE_PENDING:
		return ocsStatePending
	case ocmv1beta1.ShareState_SHARE_STATE_ACCEPTED:
		return ocsStateAccepted
	case ocmv1beta1.ShareState_SHARE_STATE_REJECTED:
		return ocsStateRejected
	default:
		return ocsStateUnknown
	}
}

func getStateFilter(s string) collaboration.ShareState {
	var stateFilter collaboration.ShareState
	switch s {
	case "all":
		stateFilter = ocsStateUnknown // no filter
	case "0": // accepted
		stateFilter = collaboration.ShareState_SHARE_STATE_ACCEPTED
	case "1": // pending
		stateFilter = collaboration.ShareState_SHARE_STATE_PENDING
	case "2": // rejected
		stateFilter = collaboration.ShareState_SHARE_STATE_REJECTED
	default:
		stateFilter = collaboration.ShareState_SHARE_STATE_ACCEPTED
	}
	return stateFilter
}

func getOCMStateFilter(s string) ocmv1beta1.ShareState {
	switch s {
	case "all":
		return ocsStateUnknown // no filter
	case "0": // accepted
		return ocmv1beta1.ShareState_SHARE_STATE_ACCEPTED
	case "1": // pending
		return ocmv1beta1.ShareState_SHARE_STATE_PENDING
	case "2": // rejected
		return ocmv1beta1.ShareState_SHARE_STATE_REJECTED
	default:
		return ocmv1beta1.ShareState_SHARE_STATE_ACCEPTED
	}
}
