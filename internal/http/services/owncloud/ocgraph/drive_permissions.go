package ocgraph

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	gatewayv1beta1 "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	rpcv1beta1 "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	collaborationv1beta1 "github.com/cs3org/go-cs3apis/cs3/sharing/collaboration/v1beta1"
	linkv1beta1 "github.com/cs3org/go-cs3apis/cs3/sharing/link/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"

	libregraph "github.com/owncloud/libre-graph-api-go"
	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	rpcstatus "google.golang.org/grpc/status"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/sharehierarchy"
	"github.com/cs3org/reva/v3/pkg/spaces"
)

// Enum for sharetype in GenericShare
type ShareType int

const (
	ShareTypeShare ShareType = iota
	ShareTypeLink
	ShareTypeOCMShare
)

// GenericShare is a struct that can hold either a link or a share or an ocm share

type GenericShare struct {
	shareType ShareType
	ID        string
	link      *linkv1beta1.PublicShare
	share     *collaborationv1beta1.Share
	ocmshare  *ocm.Share
}

func (s *svc) getDrivePermissions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	resourceID, err := s.parseResourceID(r)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	actions, roles, perms, err := s.getPermissionsByCs3Reference(ctx, &provider.Reference{
		ResourceId: resourceID,
	})

	if err != nil {
		log.Error().Err(err).Msg("error getting permissions by cs3 reference")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	s.writePermissions(ctx, w, actions, roles, perms)
}

func (s *svc) getGenericShare(ctx context.Context, shareID string, resourceId *provider.ResourceId) (*GenericShare, error) {
	log := appctx.GetLogger(ctx)
	// Next, we need to determine if it is a link or a permission update request
	// we try to get a share, if this succeeds, it's a share, otherwise we assume it's a link
	gw, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		return nil, err
	}

	share, shareErr := gw.GetShare(ctx, &collaborationv1beta1.GetShareRequest{
		Ref: &collaborationv1beta1.ShareReference{
			Spec: &collaborationv1beta1.ShareReference_Id{
				Id: &collaborationv1beta1.ShareId{
					OpaqueId: shareID,
				},
			},
		},
	})

	if shareErr == nil && share != nil && share.Status.Code == rpcv1beta1.Code_CODE_OK {
		if share.Share.ResourceId.StorageId != resourceId.StorageId || share.Share.ResourceId.OpaqueId != resourceId.OpaqueId {
			log.Error().Str("share-id", shareID).Str("resource-id", resourceId.String()).Msg("share does not match resource id")
			return nil, errtypes.BadRequest("share id does not match resource id")
		}
		return &GenericShare{
			shareType: ShareTypeShare,
			ID:        shareID,
			share:     share.Share,
		}, nil
	}

	link, linkErr := gw.GetPublicShare(ctx, &linkv1beta1.GetPublicShareRequest{
		Ref: &linkv1beta1.PublicShareReference{
			Spec: &linkv1beta1.PublicShareReference_Id{
				Id: &linkv1beta1.PublicShareId{
					OpaqueId: shareID,
				},
			},
		},
	})

	if linkErr == nil && link != nil && link.Status.Code == rpcv1beta1.Code_CODE_OK {
		if link.Share.ResourceId.StorageId != resourceId.StorageId || link.Share.ResourceId.OpaqueId != resourceId.OpaqueId {
			log.Error().Str("share-id", shareID).Str("resource-id", resourceId.String()).Msg("link does not match resource id")
			return nil, errtypes.BadRequest("share id does not match resource id")

		}
		return &GenericShare{
			shareType: ShareTypeLink,
			ID:        shareID,
			link:      link.Share,
		}, nil
	}

	if s.c.OCMEnabled {
		ocmShare, err := gw.GetOCMShare(ctx, &ocm.GetOCMShareRequest{
			Ref: &ocm.ShareReference{
				Spec: &ocm.ShareReference_Id{
					Id: &ocm.ShareId{
						OpaqueId: shareID,
					},
				},
			},
		})
		if err != nil {
			if rpcstatus.Code(err) != codes.NotFound {
				log.Error().Err(err).Msg("failed to look up OCM share")
				return nil, err
			}
		} else if status := ocmShare.GetStatus(); status.GetCode() == rpcv1beta1.Code_CODE_OK {
			if ocmShare.Share.ResourceId.StorageId != resourceId.StorageId || ocmShare.Share.ResourceId.OpaqueId != resourceId.OpaqueId {
				log.Error().Str("share-id", shareID).Str("resource-id", resourceId.String()).Msg("ocm share does not match resource id")
				return nil, errtypes.BadRequest("share id does not match resource id")
			}
			return &GenericShare{
				shareType: ShareTypeOCMShare,
				ID:        shareID,
				ocmshare:  ocmShare.Share,
			}, nil
		} else if status.GetCode() != rpcv1beta1.Code_CODE_NOT_FOUND {
			log.Error().Str("code", status.GetCode().String()).Str("detail", status.GetMessage()).Msg("failed to look up OCM share")
			return nil, rpcstatus.Error(rpcCodeToGRPCCode(status.GetCode()), "failed to look up share")
		}
	}

	for _, lookup := range []struct {
		err    error
		status *rpcv1beta1.Status
	}{{shareErr, share.GetStatus()}, {linkErr, link.GetStatus()}} {
		code, msg := rpcCodeToGRPCCode(lookup.status.GetCode()), lookup.status.GetMessage()
		if lookup.err != nil {
			code, msg = rpcstatus.Code(lookup.err), lookup.err.Error()
			// The user share provider returns a missing share as an error without a gRPC code, only its text tells.
			if code == codes.Unknown && strings.Contains(msg, errtypes.NotFound("").Error()) {
				code = codes.NotFound
			}
		}
		if code != codes.NotFound {
			log.Error().Str("code", code.String()).Str("detail", msg).Msg("failed to look up share")
			return nil, rpcstatus.Error(code, "failed to look up share")
		}
	}
	return nil, rpcstatus.Error(codes.NotFound, "share not found")
}

func (s *svc) updateDrivePermissions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	resourceID, err := s.parseResourceID(r)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	shareID := r.PathValue("shareID")
	shareID, _ = url.QueryUnescape(shareID)
	if shareID == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	genericShare, err := s.getGenericShare(ctx, shareID, resourceID)
	if err != nil {
		w.WriteHeader(GrpcCodeToHTTPStatus(rpcstatus.Code(err)))
		return
	}

	permission := &libregraph.Permission{}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(permission); err != nil {
		log.Error().Err(err).Interface("Body", r.Body).Msg("failed unmarshalling request body")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte("Failed unmarshalling request body"))
		return
	}

	permission.Id = libregraph.PtrString(shareID)

	switch genericShare.shareType {
	case ShareTypeShare, ShareTypeOCMShare:
		s.updateSharePermissions(ctx, w, *genericShare, permission, resourceID, r.Header.Get("Force") == "true")
	default:
		s.updateLinkPermissions(ctx, w, genericShare.link, permission, resourceID)
	}
}

func (s *svc) parseResourceID(r *http.Request) (*provider.ResourceId, error) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	resourceID := r.PathValue("resourceID")
	resourceID, _ = url.QueryUnescape(resourceID)
	storageID, _, itemID, ok := spaces.DecodeToResourceID(resourceID)
	if !ok {
		log.Error().Str("resource-id", resourceID).Msg("resource id cannot be decoded")
		return nil, errtypes.BadRequest("resource id cannot be decoded")
	}
	return &provider.ResourceId{
		StorageId: storageID,
		OpaqueId:  itemID,
	}, nil
}

func (s *svc) deleteDrivePermissions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	resourceID, err := s.parseResourceID(r)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	shareID := r.PathValue("shareID")
	shareID, _ = url.QueryUnescape(shareID)
	if shareID == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	genericShare, err := s.getGenericShare(ctx, shareID, resourceID)
	if err != nil {
		w.WriteHeader(GrpcCodeToHTTPStatus(rpcstatus.Code(err)))
		return
	}

	switch genericShare.shareType {
	case ShareTypeShare, ShareTypeOCMShare:
		s.deleteSharePermissions(ctx, w, r, genericShare)
	default:
		s.deleteLinkPermissions(ctx, w, r, &linkv1beta1.PublicShareId{OpaqueId: genericShare.ID})
	}
}

func (s *svc) updateLinkPermissions(ctx context.Context, w http.ResponseWriter, link *linkv1beta1.PublicShare, permission *libregraph.Permission, resourceId *provider.ResourceId) {
	log := appctx.GetLogger(ctx)

	gw, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	statRes, err := gw.Stat(ctx, &provider.StatRequest{
		Ref: &provider.Reference{
			ResourceId: resourceId,
		},
	})
	if err != nil || statRes.Status.Code != rpcv1beta1.Code_CODE_OK {
		log.Error().Err(err).Msg("Failed to stat resource")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	updates, err := s.getLinkUpdates(ctx, link, permission, statRes.Info.Type)
	if err != nil {
		log.Error().Err(err).Msg("nothing provided to update")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte("Nothing provided to udpate"))
		return
	}

	uRes := &linkv1beta1.UpdatePublicShareResponse{}
	lgPerm := &libregraph.Permission{}

	for _, update := range updates {
		uRes, err = gw.UpdatePublicShare(ctx, &linkv1beta1.UpdatePublicShareRequest{
			Ref: &linkv1beta1.PublicShareReference{
				Spec: &linkv1beta1.PublicShareReference_Id{
					Id: link.Id,
				},
			},
			Update: update,
		})
		if err != nil {
			log.Error().Err(err).Msg("error updating public share")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if uRes.Status.Code != rpcv1beta1.Code_CODE_OK {
			handleRpcStatus(ctx, uRes.Status, "ocgraph: failed to update public share", w)
			return
		}
		lgPerm, err = s.shareToLibregraphPerm(ctx, &GenericShare{
			shareType: ShareTypeLink,
			ID:        uRes.GetShare().GetId().GetOpaqueId(),
			link:      uRes.GetShare(),
		})
		if err != nil || lgPerm == nil {
			log.Error().Err(err).Any("link", uRes.GetShare()).Err(err).Any("lgPerm", lgPerm).Msg("error converting created link to permissions")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
	_ = json.NewEncoder(w).Encode(lgPerm)
}

func (s *svc) updateSharePermissions(ctx context.Context, w http.ResponseWriter, genericShare GenericShare, lgPerm *libregraph.Permission, resourceId *provider.ResourceId, force bool) {
	log := appctx.GetLogger(ctx)

	gw, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	statRes, err := gw.Stat(ctx, &provider.StatRequest{
		Ref: &provider.Reference{
			ResourceId: resourceId,
		},
	})
	if err != nil || statRes.Status.Code != rpcv1beta1.Code_CODE_OK {
		log.Error().Err(err).Msg("Failed to stat resource")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	switch genericShare.shareType {
	case ShareTypeOCMShare:
		OCMShareRequest, err := s.getOCMShareUpdateRequest(ctx, lgPerm, statRes.Info.Type, genericShare.ocmshare.Id.OpaqueId)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		res, err := gw.UpdateOCMShare(ctx, OCMShareRequest)
		if err != nil {
			log.Error().Err(err).Msg("error updating ocm share")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		if res.Status.Code != rpcv1beta1.Code_CODE_OK {
			handleRpcStatus(ctx, res.Status, "ocgraph: failed to update ocm share", w)
			return
		}

		resp, err := gw.GetOCMShare(ctx, &ocm.GetOCMShareRequest{
			Ref: &ocm.ShareReference{
				Spec: &ocm.ShareReference_Id{
					Id: &ocm.ShareId{
						OpaqueId: genericShare.ocmshare.Id.OpaqueId,
					},
				},
			},
		})
		if err != nil || resp.Status.Code != rpcv1beta1.Code_CODE_OK {
			log.Error().Err(err).Interface("response", resp).Msg("error getting updated ocm share")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		genericShare.ocmshare = resp.GetShare()
	case ShareTypeShare:

		update, err := s.getShareUpdate(ctx, lgPerm, statRes.Info.Type)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		var updateOpaque *types.Opaque
		if force {
			updateOpaque = &types.Opaque{
				Map: map[string]*types.OpaqueEntry{
					"force": {Decoder: "plain", Value: []byte("true")},
				},
			}
		}

		res, err := gw.UpdateShare(ctx, &collaborationv1beta1.UpdateShareRequest{
			Opaque: updateOpaque,
			Ref: &collaborationv1beta1.ShareReference{
				Spec: &collaborationv1beta1.ShareReference_Id{
					Id: genericShare.share.Id,
				},
			},
			Field: update,
		})
		if err != nil {
			log.Error().Err(err).Msg("error updating public share")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		if res.Status.Code != rpcv1beta1.Code_CODE_OK {
			if res.Status.Code == rpcv1beta1.Code_CODE_ABORTED {
				if conflictErr := sharehierarchy.UnmarshalHierarchyConflictError(res.Status.Message); conflictErr != nil {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusConflict)
					json.NewEncoder(w).Encode(conflictErr)
					return
				}
			}
			log.Error().Interface("response", res).Msg("error updating public share")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		genericShare.share = res.GetShare()
	}

	lgPerm, err = s.shareToLibregraphPerm(ctx, &genericShare)
	if err != nil || lgPerm == nil {
		switch genericShare.shareType {
		case ShareTypeShare:
			log.Error().Err(err).Any("share", genericShare.share).Err(err).Any("lgPerm", lgPerm).Msg("error converting created share to permissions")
		case ShareTypeOCMShare:
			log.Error().Err(err).Str("shareId", genericShare.ocmshare.GetId().GetOpaqueId()).Err(err).Any("lgPerm", lgPerm).Msg("error converting created ocm share to permissions")
		}
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(lgPerm)
}

func (s *svc) updateLinkPassword(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	resourceID, err := s.parseResourceID(r)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	shareID := r.PathValue("shareID")
	shareID, _ = url.QueryUnescape(shareID)
	if shareID == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	shareOrLink, err := s.getGenericShare(ctx, shareID, resourceID)
	if err != nil {
		// A share of another resource is not a link of this one.
		if _, ok := err.(errtypes.IsBadRequest); ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(GrpcCodeToHTTPStatus(rpcstatus.Code(err)))
		return
	}
	if shareOrLink.shareType != ShareTypeLink {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	password := &libregraph.SharingLinkPassword{}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(password); err != nil {
		log.Error().Err(err).Interface("Body", r.Body).Msg("failed unmarshalling request body")
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	gw, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	res, err := gw.UpdatePublicShare(ctx, &linkv1beta1.UpdatePublicShareRequest{
		Ref: &linkv1beta1.PublicShareReference{
			Spec: &linkv1beta1.PublicShareReference_Id{
				Id: &linkv1beta1.PublicShareId{
					OpaqueId: shareOrLink.ID,
				},
			},
		},
		Update: &linkv1beta1.UpdatePublicShareRequest_Update{
			Type: linkv1beta1.UpdatePublicShareRequest_Update_TYPE_PASSWORD,
			Grant: &linkv1beta1.Grant{
				Password: password.GetPassword(),
			},
		},
	})

	if err != nil {
		log.Error().Err(err).Msg("error updating public share password")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if res.Status.Code != rpcv1beta1.Code_CODE_OK {
		handleRpcStatus(ctx, res.Status, "ocgraph: failed to update public share password", w)
		return
	}
	lgPerm, err := s.shareToLibregraphPerm(ctx, &GenericShare{
		shareType: ShareTypeLink,
		ID:        res.GetShare().GetId().GetOpaqueId(),
		link:      res.GetShare(),
	})
	if err != nil || lgPerm == nil {
		log.Error().Err(err).Any("link", res.GetShare()).Err(err).Any("lgPerm", lgPerm).Msg("error converting created link to permissions")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(lgPerm)
}

func (s *svc) deleteLinkPermissions(ctx context.Context, w http.ResponseWriter, r *http.Request, linkId *linkv1beta1.PublicShareId) {
	log := appctx.GetLogger(ctx)

	gw, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	res, err := gw.RemovePublicShare(ctx, &linkv1beta1.RemovePublicShareRequest{
		Ref: &linkv1beta1.PublicShareReference{
			Spec: &linkv1beta1.PublicShareReference_Id{
				Id: linkId,
			},
		},
	})
	if err != nil {
		log.Error().Err(err).Msg("error removing public share")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	if res.Status.Code != rpcv1beta1.Code_CODE_OK {
		handleRpcStatus(ctx, res.Status, "ocgraph: failed to remove public share", w)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *svc) deleteSharePermissions(ctx context.Context, w http.ResponseWriter, r *http.Request, genericShare *GenericShare) {
	log := appctx.GetLogger(ctx)

	gw, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	var res_ocm *ocm.RemoveOCMShareResponse
	var res *collaborationv1beta1.RemoveShareResponse
	err = nil
	switch genericShare.shareType {
	case ShareTypeShare:
		res, err = gw.RemoveShare(ctx, &collaborationv1beta1.RemoveShareRequest{
			Ref: &collaborationv1beta1.ShareReference{
				Spec: &collaborationv1beta1.ShareReference_Id{
					Id: &collaborationv1beta1.ShareId{
						OpaqueId: genericShare.ID,
					},
				},
			},
		})
	case ShareTypeOCMShare:
		res_ocm, err = gw.RemoveOCMShare(ctx, &ocm.RemoveOCMShareRequest{
			Ref: &ocm.ShareReference{
				Spec: &ocm.ShareReference_Id{
					Id: &ocm.ShareId{
						OpaqueId: genericShare.ID,
					},
				},
			},
		})
	}

	if err != nil {
		log.Error().Err(err).Msg("error removing share")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	if genericShare.shareType == ShareTypeShare && res.Status.Code != rpcv1beta1.Code_CODE_OK {
		log.Error().Interface("response", res).Msg("error removing share")
		w.WriteHeader(http.StatusInternalServerError)
		return
	} else if genericShare.shareType == ShareTypeOCMShare && res_ocm.Status.Code != rpcv1beta1.Code_CODE_OK {
		handleRpcStatus(ctx, res_ocm.Status, "ocgraph: failed to remove ocm share", w)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *svc) getRootDrivePermissions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	spaceID := r.PathValue("spaceID")
	spaceID, _ = url.QueryUnescape(spaceID)
	_, path, ok := spaces.DecodeStorageSpaceIDToPath(spaceID)
	if !ok {
		log.Error().Str("space-id", spaceID).Msg("space id cannot be decoded")
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	actions, roles, perms, err := s.getPermissionsByCs3Reference(ctx, &provider.Reference{
		Path: path,
	})
	if err != nil {
		log.Error().Err(err).Msg("error getting permissions by cs3 reference")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	s.writePermissions(ctx, w, actions, roles, perms)
}

func (s *svc) getPermissionsByCs3Reference(ctx context.Context, ref *provider.Reference) (actions []string, roles []*libregraph.UnifiedRoleDefinition, perms []*libregraph.Permission, err error) {
	log := appctx.GetLogger(ctx)

	gw, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		return nil, nil, nil, err
	}

	statRes, err := gw.Stat(ctx, &provider.StatRequest{
		Ref: ref,
	})
	if err != nil {
		log.Error().Err(err).Interface("ref", ref).Msg("error statting resource")
		return nil, nil, nil, err
	} else if statRes.Status.Code != rpcv1beta1.Code_CODE_OK {
		log.Error().Interface("ref", ref).Int("code", int(statRes.Status.Code)).Str("message", statRes.Status.Message).Msg("error statting resource")
		return nil, nil, nil, fmt.Errorf("failed to stat: code %d with message %s", statRes.Status.Code, statRes.Status.Message)
	}

	var shares, ocmShares, links []*GenericShare

	g := new(errgroup.Group)
	g.Go(func() (err error) { shares, err = s.getSharesForResource(ctx, gw, statRes.Info); return })
	g.Go(func() (err error) { ocmShares, err = s.getOCMSharesForResource(ctx, gw, statRes.Info); return })
	g.Go(func() (err error) { links, err = s.getPublicSharesForResource(ctx, gw, statRes.Info); return })
	if err := g.Wait(); err != nil {
		return nil, nil, nil, err
	}

	allShares := make([]*GenericShare, 0, len(shares)+len(ocmShares)+len(links))
	allShares = append(allShares, shares...)
	allShares = append(allShares, ocmShares...)
	allShares = append(allShares, links...)

	perms = make([]*libregraph.Permission, len(allShares))
	g = new(errgroup.Group)
	for i, genericShare := range allShares {
		g.Go(func() error {
			perm, err := s.shareToLibregraphPerm(ctx, genericShare)
			if err != nil {
				log.Warn().Err(err).Any("share", genericShare).Msg("error converting share to libregraph permission, skipping")
				return nil
			}
			perms[i] = perm
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, nil, nil, err
	}
	perms = slices.DeleteFunc(perms, func(p *libregraph.Permission) bool { return p == nil })

	actions = CS3ResourcePermissionsToLibregraphActions(statRes.Info.PermissionSet)
	roles = GetApplicableRoleDefinitionsForActions(actions, statRes.Info)

	return actions, roles, perms, nil
}

func (s *svc) getSharesForResource(ctx context.Context, gw gatewayv1beta1.GatewayAPIClient, ri *provider.ResourceInfo) ([]*GenericShare, error) {
	log := appctx.GetLogger(ctx)
	user, ok := appctx.ContextGetUser(ctx)
	if !ok {
		return nil, errors.New("no user provided")
	}

	req := &collaborationv1beta1.ListSharesRequest{
		Filters: []*collaborationv1beta1.Filter{
			{
				Type: collaborationv1beta1.Filter_TYPE_RESOURCE_ID,
				Term: &collaborationv1beta1.Filter_ResourceId{
					ResourceId: ri.Id,
				},
			},
		},
	}

	// If we are not in a project, or a project where
	// the user is not an admin, we filter for shares belonging to the user
	if !s.userHasAdminAccessToProject(ctx, ri) {
		req.Filters = append(req.Filters, &collaborationv1beta1.Filter{
			Type: collaborationv1beta1.Filter_TYPE_CREATOR,
			Term: &collaborationv1beta1.Filter_Creator{
				Creator: user.Id,
			},
		})
	}

	shareRes, err := gw.ListShares(ctx, req)
	if err != nil {
		return nil, err
	}
	if shareRes.Status != nil && shareRes.Status.Code != rpcv1beta1.Code_CODE_OK {
		log.Error().Interface("ref", ri.Id).Int("code", int(shareRes.Status.Code)).Str("message", shareRes.Status.Message).Msg("error getting shares for resource")
		return nil, err
	}

	genericShares := make([]*GenericShare, 0, len(shareRes.Shares))
	for _, share := range shareRes.Shares {
		genericShares = append(genericShares, &GenericShare{
			shareType: ShareTypeShare,
			ID:        share.GetId().GetOpaqueId(),
			share:     share,
		})
	}
	return genericShares, nil
}

func (s *svc) getOCMSharesForResource(ctx context.Context, gw gatewayv1beta1.GatewayAPIClient, ri *provider.ResourceInfo) ([]*GenericShare, error) {
	if !s.c.OCMEnabled {
		return nil, nil
	}

	log := appctx.GetLogger(ctx)
	ocmShares, err := gw.ListOCMShares(ctx, &ocm.ListOCMSharesRequest{
		Filters: []*ocm.ListOCMSharesRequest_Filter{
			{
				Type: ocm.ListOCMSharesRequest_Filter_TYPE_RESOURCE_ID,
				Term: &ocm.ListOCMSharesRequest_Filter_ResourceId{
					ResourceId: ri.GetId(),
				},
			},
		},
	})
	if err != nil {
		return nil, err
	}
	if ocmShares.Status != nil && ocmShares.Status.Code != rpcv1beta1.Code_CODE_OK {
		log.Error().Interface("resource_id", ri.GetId()).Int("code", int(ocmShares.Status.Code)).Str("message", ocmShares.Status.Message).Msg("error getting ocm shares for resource")
		return nil, fmt.Errorf("failed to list OCM shares: code %d", ocmShares.Status.Code)
	}

	genericShares := make([]*GenericShare, 0, len(ocmShares.GetShares()))
	for _, ocmShare := range ocmShares.GetShares() {
		genericShares = append(genericShares, &GenericShare{
			shareType: ShareTypeOCMShare,
			ID:        ocmShare.GetId().GetOpaqueId(),
			ocmshare:  ocmShare,
		})
	}
	return genericShares, nil
}

func (s *svc) getPublicSharesForResource(ctx context.Context, gw gatewayv1beta1.GatewayAPIClient, ri *provider.ResourceInfo) ([]*GenericShare, error) {
	log := appctx.GetLogger(ctx)
	user, ok := appctx.ContextGetUser(ctx)
	if !ok {
		return nil, errors.New("no user provided")
	}

	req := &linkv1beta1.ListPublicSharesRequest{
		Filters: []*linkv1beta1.ListPublicSharesRequest_Filter{
			{
				Type: linkv1beta1.ListPublicSharesRequest_Filter_TYPE_RESOURCE_ID,
				Term: &linkv1beta1.ListPublicSharesRequest_Filter_ResourceId{
					ResourceId: ri.Id,
				},
			},
		},
	}

	// If we are not in a project, or a project where
	// the user does not have ListGrant rights
	if !s.userHasAdminAccessToProject(ctx, ri) {
		req.Filters = append(req.Filters, &linkv1beta1.ListPublicSharesRequest_Filter{
			Type: linkv1beta1.ListPublicSharesRequest_Filter_TYPE_CREATOR,
			Term: &linkv1beta1.ListPublicSharesRequest_Filter_Creator{
				Creator: user.Id,
			},
		})
	}

	linksRes, err := gw.ListPublicShares(ctx, req)
	if err != nil {
		return nil, err
	}
	if linksRes.Status != nil && linksRes.Status.Code != rpcv1beta1.Code_CODE_OK {
		log.Error().Interface("ref", ri.Id).Int("code", int(linksRes.Status.Code)).Str("message", linksRes.Status.Message).Msg("error getting links for resource")
		return nil, err
	}

	genericShares := make([]*GenericShare, 0, len(linksRes.Share))
	for _, link := range linksRes.Share {
		genericShares = append(genericShares, &GenericShare{
			shareType: ShareTypeLink,
			ID:        link.GetId().GetOpaqueId(),
			link:      link,
		})
	}
	return genericShares, nil
}

func (s *svc) userHasAdminAccessToProject(ctx context.Context, ri *provider.ResourceInfo) bool {
	if ri.Space == nil {
		return false
	}
	if ri.Space.SpaceType != spaces.SpaceTypeProject.AsString() {
		return false
	}
	return ri.PermissionSet != nil && ri.PermissionSet.ListGrants
}

func (s *svc) writePermissions(ctx context.Context, w http.ResponseWriter, actions []string, roles []*libregraph.UnifiedRoleDefinition, perms []*libregraph.Permission) {
	if err := json.NewEncoder(w).Encode(map[string]any{
		"@libre.graph.permissions.actions.allowedValues": actions,
		"@libre.graph.permissions.roles.allowedValues":   roles,
		"value": perms,
	}); err != nil {
		log := appctx.GetLogger(ctx)
		log.Error().Err(err).Msg("error marshalling permissions as json")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
}

func (s *svc) getLinkUpdates(ctx context.Context, link *linkv1beta1.PublicShare, permission *libregraph.Permission, resourceType provider.ResourceType) ([]*linkv1beta1.UpdatePublicShareRequest_Update, error) {
	updates := []*linkv1beta1.UpdatePublicShareRequest_Update{}

	defaultExpirationDefined := time.Second * time.Duration(s.c.PubRWLinkDefaultExpiration)
	maxExpirationDefined := time.Second * time.Duration(s.c.PubRWLinkMaxExpiration)
	endOfDay := time.Date(time.Now().Year(), time.Now().Month(), time.Now().Day(), 23, 59, 59, 0, time.Now().Location())
	defaultExpiration := endOfDay.Add(defaultExpirationDefined)
	maxExpiration := endOfDay.Add(maxExpirationDefined)

	isExpirationEnforced := maxExpirationDefined > 0
	isEditorLink := false
	if permission.Link != nil && permission.Link.Type != nil {
		isEditorLink = permission.Link.GetType() == libregraph.EDIT
	} else if link.Permissions != nil {
		role := permissions.RoleFromResourcePermissions(link.Permissions.Permissions).Name
		isEditorLink = role == permissions.RoleEditor || role == permissions.RoleFileEditor
	}

	// Check for update of expiration
	if permission.ExpirationDateTime.IsSet() {
		// If the expiration is before yesterday, it is invalid
		if exp := permission.ExpirationDateTime.Get(); exp != nil && exp.Before(time.Now().AddDate(0, 0, -1)) {
			return nil, errtypes.BadRequest("links cannot expire in the past")
		}
		// For editor links, a default expiration is set
		finalExpiration := permission.ExpirationDateTime
		if isEditorLink && isExpirationEnforced {
			if permission.ExpirationDateTime.Get() == nil {
				finalExpiration.Set(&defaultExpiration)
			} else if permission.ExpirationDateTime.Get().After(maxExpiration) {
				finalExpiration.Set(&maxExpiration)
			}
		}
		updates = append(updates, &linkv1beta1.UpdatePublicShareRequest_Update{
			Type: linkv1beta1.UpdatePublicShareRequest_Update_TYPE_EXPIRATION,
			Grant: &linkv1beta1.Grant{
				Expiration: nullableTimeToCs3Timestamp(finalExpiration),
			},
		})
	}
	// Check for update of link name
	if permission.Link != nil && permission.Link.LibreGraphDisplayName != nil {
		if permission.Link.LibreGraphDisplayName == nil || *permission.Link.LibreGraphDisplayName == "" {
			return nil, errtypes.BadRequest("Link name cannot be empty")
		}
		updates = append(updates, &linkv1beta1.UpdatePublicShareRequest_Update{
			Type:        linkv1beta1.UpdatePublicShareRequest_Update_TYPE_DISPLAYNAME,
			DisplayName: *permission.Link.LibreGraphDisplayName,
		})
	}

	// Check for update of link type
	// For specific link types, this also implies setting an expiration
	if permission.Link != nil && permission.Link.Type != nil {
		permissions, err := CS3ResourcePermissionsFromSharingLink(permission.Link.GetType(), resourceType)
		if err != nil {
			return nil, errors.Wrap(err, "error converting link type to permissions")
		}

		finalExpiration := libregraph.NullableTime{}
		if isEditorLink && isExpirationEnforced {
			if !permission.ExpirationDateTime.IsSet() && link.Expiration == nil {
				finalExpiration.Set(&defaultExpiration)
			} else if permission.ExpirationDateTime.IsSet() {
				if permission.ExpirationDateTime.Get() != nil && permission.ExpirationDateTime.Get().After(maxExpiration) {
					finalExpiration.Set(&maxExpiration)
				}
			} else if link.Expiration != nil {
				if time.Unix(int64(link.Expiration.GetSeconds()), 0).After(maxExpiration) {
					finalExpiration.Set(&maxExpiration)
				}
			}
		}

		updates = append(updates, &linkv1beta1.UpdatePublicShareRequest_Update{
			Type: linkv1beta1.UpdatePublicShareRequest_Update_TYPE_PERMISSIONS,
			Grant: &linkv1beta1.Grant{
				Permissions: &linkv1beta1.PublicSharePermissions{
					Permissions: permissions,
				},
			},
		})
		if finalExpiration.IsSet() {
			updates = append(updates, &linkv1beta1.UpdatePublicShareRequest_Update{
				Type: linkv1beta1.UpdatePublicShareRequest_Update_TYPE_EXPIRATION,
				Grant: &linkv1beta1.Grant{
					Expiration: nullableTimeToCs3Timestamp(finalExpiration),
				},
			})
		}
	}

	// Check for setting NotifyUploads
	if len(permission.LibreGraphPermissionsActions) > 0 {
		if slices.Contains(permission.LibreGraphPermissionsActions, "notifyUploads") {
			// Now we check: for the user itself, or a third party notification?
			if len(permission.GrantedToIdentities) > 0 {
				receivers := []string{}
				for _, identity := range permission.GrantedToIdentities {
					if identity.User != nil && identity.User.Id != nil {
						receivers = append(receivers, *identity.User.Id)
					} else if identity.Group != nil && identity.Group.Id != nil {
						receivers = append(receivers, *identity.Group.Id)
					}
				}
				updates = append(updates, &linkv1beta1.UpdatePublicShareRequest_Update{
					Type:                         linkv1beta1.UpdatePublicShareRequest_Update_TYPE_NOTIFYUPLOADSEXTRARECIPIENTS,
					NotifyUploadsExtraRecipients: strings.Join(receivers, ","),
				})
			} else {
				updates = append(updates, &linkv1beta1.UpdatePublicShareRequest_Update{
					Type:          linkv1beta1.UpdatePublicShareRequest_Update_TYPE_NOTIFYUPLOADS,
					NotifyUploads: true,
				})
			}
		}
	} else {
		if link.NotifyUploads {
			updates = append(updates, &linkv1beta1.UpdatePublicShareRequest_Update{
				Type:          linkv1beta1.UpdatePublicShareRequest_Update_TYPE_NOTIFYUPLOADS,
				NotifyUploads: false,
			})
		}
	}

	if len(updates) == 0 {
		return nil, errors.New("body contained nothing to update")
	}
	return updates, nil
}

func (s *svc) getShareUpdate(ctx context.Context, permission *libregraph.Permission, resourceType provider.ResourceType) (*collaborationv1beta1.UpdateShareRequest_UpdateField, error) {
	if permission.ExpirationDateTime.IsSet() {
		return &collaborationv1beta1.UpdateShareRequest_UpdateField{
			Field: &collaborationv1beta1.UpdateShareRequest_UpdateField_Expiration{
				Expiration: nullableTimeToCs3Timestamp(permission.ExpirationDateTime),
			},
		}, nil
	}
	perms, err := s.lgPermToCS3Perm(ctx, permission, resourceType)
	if err != nil || perms == nil {
		return nil, errors.New("Failed to extract permissions")
	}
	return &collaborationv1beta1.UpdateShareRequest_UpdateField{
		Field: &collaborationv1beta1.UpdateShareRequest_UpdateField_Permissions{
			Permissions: &collaborationv1beta1.SharePermissions{
				Permissions: perms,
			},
		},
	}, nil
}

func (s *svc) getOCMShareUpdateRequest(ctx context.Context, permission *libregraph.Permission, resourceType provider.ResourceType, id string) (*ocm.UpdateOCMShareRequest, error) {

	shareRequest := &ocm.UpdateOCMShareRequest{
		Ref: &ocm.ShareReference{
			Spec: &ocm.ShareReference_Id{
				Id: &ocm.ShareId{
					OpaqueId: id,
				},
			},
		},
	}
	if permission.ExpirationDateTime.IsSet() {
		shareRequest.Field = append(shareRequest.Field, &ocm.UpdateOCMShareRequest_UpdateField{
			Field: &ocm.UpdateOCMShareRequest_UpdateField_Expiration{
				Expiration: nullableTimeToCs3Timestamp(permission.ExpirationDateTime),
			},
		})
		if len(permission.Roles) == 0 {
			if permission.Link == nil {
				return shareRequest, nil
			}
			if permission.Link.Type == nil {
				return nil, errors.New("Link type is missing")
			}
		}
	}

	perms, err := s.lgPermToCS3Perm(ctx, permission, resourceType)
	if err != nil || perms == nil {
		return nil, errors.New("Failed to extract permissions")
	}

	unifiedRole := CS3ResourcePermissionsToUnifiedRole(ctx, perms)
	if unifiedRole == nil {
		return nil, errors.New("Failed to map permissions to role")
	}

	permissions := UnifiedRoleToOCMPermissions(*unifiedRole.Id)
	if permissions == nil {
		return nil, errors.New("Failed to map role to ocm permissions")
	}

	shareRequest.Field = append(shareRequest.Field, &ocm.UpdateOCMShareRequest_UpdateField{
		Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{
			AccessMethods: &ocm.AccessMethod{
				Term: &ocm.AccessMethod_WebdavOptions{
					WebdavOptions: &ocm.WebDAVAccessMethod{
						Permissions:  permissions,
						Requirements: []string{},
					},
				},
			},
		},
	})
	shareRequest.Field = append(shareRequest.Field, &ocm.UpdateOCMShareRequest_UpdateField{
		Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{
			AccessMethods: &ocm.AccessMethod{
				Term: &ocm.AccessMethod_WebappOptions{
					WebappOptions: &ocm.WebappAccessMethod{
						Permissions: permissions,
					},
				},
			},
		},
	})
	return shareRequest, nil
}
