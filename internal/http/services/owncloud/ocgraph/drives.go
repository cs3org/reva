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

// This package implements the APIs defined in https://owncloud.dev/apis/http/graph/spaces/

package ocgraph

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/CiscoM31/godata"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	labelsv1beta1 "github.com/cs3org/go-cs3apis/cs3/labels/v1beta1"
	rpcv1beta1 "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	collaborationv1beta1 "github.com/cs3org/go-cs3apis/cs3/sharing/collaboration/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typesv1beta1 "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	gomime "github.com/glpatcern/go-mime"
	libregraph "github.com/owncloud/libre-graph-api-go"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/labels"
	"github.com/cs3org/reva/v3/pkg/rhttp/router"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/spaces"
	"github.com/cs3org/reva/v3/pkg/utils/list"

	"github.com/pkg/errors"
)

func (s *svc) listMySpaces(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	gw, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		handleError(ctx, err, w)
		return
	}

	odataReq, err := godata.ParseRequest(r.Context(), r.URL.Path, r.URL.Query())
	if err != nil {
		log.Debug().Err(err).Interface("query", r.URL.Query()).Msg("could not get drives: query error")
		handleBadRequest(ctx, err, w)
		return
	}

	var (
		drives     []*LabeledDrive
		incomplete bool
	)
	if isMountpointRequest(odataReq) {
		drives, incomplete, err = s.getDrivesForShares(ctx, gw)
		if err != nil {
			log.Error().Err(err).Msg("error getting share spaces")
			handleError(ctx, err, w)
			return
		}
	} else {
		filters, err := generateCs3StorageSpaceFilters(odataReq)
		if err != nil {
			log.Debug().Err(err).Interface("query", r.URL.Query()).Msg("could not get drives: error parsing filters")
			handleError(ctx, err, w)
			return
		}

		res, err := gw.ListStorageSpaces(ctx, &provider.ListStorageSpacesRequest{
			Filters: filters,
		})
		if err != nil {
			log.Error().Err(err).Msg("error listing storage spaces")
			handleError(ctx, err, w)
			return
		}
		if res.Status.Code != rpcv1beta1.Code_CODE_OK {
			handleRpcStatus(ctx, res.Status, fmt.Sprintf("ocgraph: Failed to list storage spaces with filters: '%+v", filters), w)
			return
		}

		_, incomplete = res.GetOpaque().GetMap()[spaces.OpaqueIncomplete]
		labelsByRoot := resourceLabels(ctx, gw, list.Map(res.StorageSpaces, (*provider.StorageSpace).GetRoot))
		me := appctx.ContextMustGetUser(ctx)
		drives = list.Map(res.StorageSpaces, func(space *provider.StorageSpace) *LabeledDrive {
			drive := s.cs3StorageSpaceToDrive(ctx, me, space)
			return &LabeledDrive{
				Drive: *drive,
				Root:  &LabeledDriveItem{DriveItem: *drive.Root, Labels: labelsByRoot[space.GetRoot()]},
			}
		})
	}

	body := map[string]any{"value": drives}
	if incomplete {
		body["error"] = "some drives are not available at the moment"
	}
	if err := json.NewEncoder(w).Encode(body); err != nil {
		log.Error().Err(err).Msg("error marshalling spaces as json")
		handleError(ctx, err, w)
		return
	}
}

func isMountpointRequest(request *godata.GoDataRequest) bool {
	if request.Query.Filter == nil {
		return false
	}
	if request.Query.Filter.Tree.Token.Value != "eq" {
		return false
	}
	return request.Query.Filter.Tree.Children[0].Token.Value == "driveType" && strings.Trim(request.Query.Filter.Tree.Children[1].Token.Value, "'") == "mountpoint"
}

const ShareJailID = "a0ca6a90-a365-4782-871e-d44447bbc668"

// LabeledDriveItem adds the labels of the current user on a resource. Our
// libregraph.DriveItem does not have the @libre.graph.me.labels field yet.
type LabeledDriveItem struct {
	libregraph.DriveItem
	// Labels is nil when the labels could not be read. Then the field is not sent.
	Labels []string
}

// libregraph.DriveItem has its own MarshalJSON. Go promotes it to this type, and it drops Labels.
func (d LabeledDriveItem) MarshalJSON() ([]byte, error) {
	m, err := d.DriveItem.ToMap()
	if err != nil {
		return nil, err
	}
	if d.Labels != nil {
		m["@libre.graph.me.labels"] = d.Labels
	}
	return json.Marshal(m)
}

// LabeledDrive is a libregraph.Drive with a labeled root.
type LabeledDrive struct {
	libregraph.Drive
	// Root replaces Drive.Root in the JSON output.
	Root *LabeledDriveItem
}

// libregraph.Drive has its own MarshalJSON. Go promotes it to this type, and it drops Root.
func (d LabeledDrive) MarshalJSON() ([]byte, error) {
	m, err := d.Drive.ToMap()
	if err != nil {
		return nil, err
	}
	if d.Root != nil {
		m["root"] = d.Root
	}
	return json.Marshal(m)
}

// resourceLabels reads the labels from the labels database, because the stats
// of the resources come from caches that are local to each host.
// The result is keyed on the given pointers. It is nil when the labels cannot be read.
func resourceLabels(ctx context.Context, gw gateway.GatewayAPIClient, ids []*provider.ResourceId) map[*provider.ResourceId][]string {
	log := appctx.GetLogger(ctx)

	ids = slices.DeleteFunc(ids, func(id *provider.ResourceId) bool { return id == nil })
	if len(ids) == 0 {
		return nil
	}
	value, err := json.Marshal(list.Map(ids, spaces.ResourceIdToString))
	if err != nil {
		log.Error().Err(err).Msg("error encoding resource IDs for labels")
		return nil
	}

	res, err := gw.ListLabels(ctx, &labelsv1beta1.ListLabelsRequest{
		Opaque: &typesv1beta1.Opaque{
			Map: map[string]*typesv1beta1.OpaqueEntry{
				labels.OpaqueResources: {Decoder: "json", Value: value},
			},
		},
	})
	if err != nil {
		log.Error().Err(err).Msg("error listing labels")
		return nil
	}
	if res.Status.Code != rpcv1beta1.Code_CODE_OK {
		log.Error().Any("status", res.Status).Msg("error listing labels")
		return nil
	}
	var labelsByKey map[string][]string
	if err := json.Unmarshal(res.GetOpaque().GetMap()[labels.OpaqueLabels].GetValue(), &labelsByKey); err != nil {
		log.Error().Err(err).Msg("error decoding labels")
		return nil
	}

	labelsByID := make(map[*provider.ResourceId][]string, len(ids))
	for _, id := range ids {
		labelsByID[id] = labelsByKey[spaces.ResourceIdToString(id)]
		if labelsByID[id] == nil {
			labelsByID[id] = []string{}
		}
	}
	return labelsByID
}

// getDrivesForShares returns a drive for each received share.
// incomplete is true when some shares are left out, because their storage did not answer in time.
func (s *svc) getDrivesForShares(ctx context.Context, gw gateway.GatewayAPIClient) ([]*LabeledDrive, bool, error) {
	res, err := gw.ListExistingReceivedShares(ctx, &collaborationv1beta1.ListReceivedSharesRequest{})
	if err != nil {
		return nil, false, err
	}
	if res.Status.Code != rpcv1beta1.Code_CODE_OK {
		return nil, false, errors.New(res.Status.Message)
	}
	_, incomplete := res.GetOpaque().GetMap()[spaces.OpaqueIncomplete]

	labelsByID := resourceLabels(ctx, gw, list.Map(res.ShareInfos, func(share *gateway.ReceivedShareResourceInfo) *provider.ResourceId {
		return share.ResourceInfo.GetId()
	}))
	spacesRes := make([]*LabeledDrive, 0, len(res.ShareInfos))
	for _, share := range res.ShareInfos {
		drive := s.convertShareToSpace(share)
		spacesRes = append(spacesRes, &LabeledDrive{
			Drive: *drive,
			Root:  &LabeledDriveItem{DriveItem: *drive.Root, Labels: labelsByID[share.ResourceInfo.GetId()]},
		})
	}
	return spacesRes, incomplete, nil
}

func libregraphShareID(shareID *collaborationv1beta1.ShareId) string {
	return fmt.Sprintf("%s$%s!%s", ShareJailID, ShareJailID, shareID.OpaqueId)
}

func generateCs3StorageSpaceFilters(request *godata.GoDataRequest) ([]*provider.ListStorageSpacesRequest_Filter, error) {
	var filters spaces.ListStorageSpaceFilter
	if request.Query.Filter != nil {
		if request.Query.Filter.Tree.Token.Value == "eq" {
			switch request.Query.Filter.Tree.Children[0].Token.Value {
			case "driveType":
				spaceType := spaces.SpaceType(strings.Trim(request.Query.Filter.Tree.Children[1].Token.Value, "'"))
				filters = filters.BySpaceType(spaceType)
			case "id":
				id := strings.Trim(request.Query.Filter.Tree.Children[1].Token.Value, "'")
				filters = filters.ByID(&provider.StorageSpaceId{OpaqueId: id})
			}
		} else {
			err := errors.Errorf("unsupported filter operand: %s", request.Query.Filter.Tree.Token.Value)
			return nil, err
		}
	}
	return filters.List(), nil
}

func (s *svc) cs3StorageSpaceToDrive(ctx context.Context, user *userpb.User, space *provider.StorageSpace) *libregraph.Drive {
	log := appctx.GetLogger(ctx)
	if space == nil {
		return nil
	}

	drive := &libregraph.Drive{
		Id:        libregraph.PtrString(space.Id.OpaqueId),
		Name:      space.Name,
		DriveType: libregraph.PtrString(space.SpaceType),
		Special:   []libregraph.DriveItem{},
	}

	if space.RootInfo != nil {
		drive.DriveAlias = libregraph.PtrString(space.RootInfo.Path[1:])
	}

	drive.Root = &libregraph.DriveItem{}

	// the root drive item is identified by the space id, like oCIS does
	if space.Id != nil {
		drive.Root.Id = libregraph.PtrString(space.Id.OpaqueId)
	}
	if space.RootInfo != nil && space.RootInfo.Etag != "" {
		drive.Root.ETag = libregraph.PtrString(space.RootInfo.Etag)
	}
	if space.RootInfo != nil && space.RootInfo.Mtime != nil {
		drive.Root.LastModifiedDateTime = libregraph.PtrTime(time.Unix(int64(space.RootInfo.Mtime.Seconds), int64(space.RootInfo.Mtime.Nanos)))
	}

	if space.ReadmeId != "" || space.ThumbnailId != "" {
		gw, err := service.Gateway(ctx)
		// If an error occurs, we just don't set the readme / thumbnail
		if err == nil {
			if space.ReadmeId != "" {
				res, err := gw.Stat(ctx, &provider.StatRequest{
					Ref: &provider.Reference{
						Path: space.ReadmeId,
					},
				})
				if err == nil && res.Status.Code == rpcv1beta1.Code_CODE_OK {
					item := s.ResourceInfoToDriveItem(res.Info, "readme")
					drive.Special = append(drive.Special, item)
				} else if err != nil {
					log.Error().Err(err).Any("spaceid", space.Id).Msg("Failed to stat space README")
				} else {
					log.Error().Any("status", res.Status).Msg("Failed to stat space README")
				}
			}
			if space.ThumbnailId != "" {
				res, err := gw.Stat(ctx, &provider.StatRequest{
					Ref: &provider.Reference{
						Path: space.ThumbnailId,
					},
				})
				if err == nil && res.Status.Code == rpcv1beta1.Code_CODE_OK {
					drive.Special = append(drive.Special, s.ResourceInfoToDriveItem(res.Info, "image"))
				} else if err != nil {
					log.Error().Err(err).Any("spaceid", space.Id).Msg("Failed to stat space thumbnail")
				} else {
					log.Error().Any("status", res.Status).Msg("Failed to stat space thumbnail")
				}
			}
		} else {
			log.Error().Err(err).Any("spaceID", space.Id).Msg("Failed to get gateway client")
		}
	}

	if space.Description != "" {
		drive.Description = libregraph.PtrString(space.Description)
	}

	if space.SpaceType != "personal" {
		// share/project spaces identify the root by the storage space id, keep the
		// id/eTag already derived from RootInfo and only add the permission set
		drive.Root.Permissions = cs3PermissionsToLibreGraph(user, space.RootInfo.PermissionSet)
	}

	// space DAV URLs are keyed by the space id, not the space path (see ocdav
	// davHandler); the id contains '$'/'=' which url.JoinPath leaves untouched,
	// matching the URLs the desktop client expects
	spaceDavID := space.RootInfo.Path
	if space.Id != nil {
		spaceDavID = space.Id.OpaqueId
	}
	drive.Root.WebDavUrl = libregraph.PtrString(fullURL(s.c.WebDavBase, spaceDavID))
	drive.WebUrl = libregraph.PtrString(fullURL(s.c.WebBase, spaceDavID))

	if space.Owner != nil && space.Owner.Id != nil {
		drive.Owner = &libregraph.IdentitySet{
			User: &libregraph.Identity{
				Id: &space.Owner.Id.OpaqueId,
			},
		}
	}

	if space.Quota != nil {
		drive.Quota = &libregraph.Quota{
			Total:     libregraph.PtrInt64(int64(space.Quota.QuotaMaxBytes)),
			Remaining: libregraph.PtrInt64(int64(space.Quota.RemainingBytes)),
			Used:      libregraph.PtrInt64(int64(space.Quota.QuotaMaxBytes - space.Quota.RemainingBytes)),
		}
	}

	if space.Mtime != nil {
		drive.LastModifiedDateTime = libregraph.PtrTime(time.Unix(int64(space.Mtime.Seconds), int64(space.Mtime.Nanos)))
	}
	return drive
}

func (s *svc) getSpace(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	gw, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		handleError(ctx, err, w)
		return
	}

	spaceID, _ := router.GetIdFromPath(r.URL.Path)
	if isShareJail(spaceID) {
		// For now we never go through this branch
		// (code will be only for sync clients, which do not yet go through Reva)
		shareRes, err := gw.GetReceivedShare(ctx, &collaborationv1beta1.GetReceivedShareRequest{
			Ref: &collaborationv1beta1.ShareReference{
				Spec: &collaborationv1beta1.ShareReference_Id{
					Id: &collaborationv1beta1.ShareId{
						OpaqueId: shareID(spaceID),
					},
				},
			},
		})
		if err != nil {
			log.Error().Err(err).Msg("error getting received share")
			handleError(ctx, err, w)
			return
		}
		if shareRes.Status.Code != rpcv1beta1.Code_CODE_OK {
			handleRpcStatus(ctx, shareRes.Status, fmt.Sprintf("ocgraph: Failed to get received share with ID '%s'", shareID(spaceID)), w)
			return
		}

		stat, err := gw.Stat(ctx, &provider.StatRequest{
			Ref: &provider.Reference{
				ResourceId: shareRes.Share.Share.ResourceId,
			},
		})
		if err != nil {
			log.Error().Err(err).Msg("error statting received share")
			handleError(ctx, err, w)
			return
		}
		if stat.Status.Code != rpcv1beta1.Code_CODE_OK {
			handleRpcStatus(ctx, shareRes.Status, fmt.Sprintf("ocgraph: Failed to stat received share with ID '%s' and resourceID '%v'", shareID(spaceID), shareRes.Share.Share.ResourceId), w)
			return
		}

		space := s.convertShareToSpace(&gateway.ReceivedShareResourceInfo{
			ResourceInfo:  stat.Info,
			ReceivedShare: shareRes.Share,
		})
		id := stat.Info.GetId()
		_ = json.NewEncoder(w).Encode(&LabeledDrive{
			Drive: *space,
			Root:  &LabeledDriveItem{DriveItem: *space.Root, Labels: resourceLabels(ctx, gw, []*provider.ResourceId{id})[id]},
		})
		return
	} else {
		listRes, err := gw.ListStorageSpaces(ctx, &provider.ListStorageSpacesRequest{
			Filters: []*provider.ListStorageSpacesRequest_Filter{
				{
					Type: provider.ListStorageSpacesRequest_Filter_TYPE_ID,
					Term: &provider.ListStorageSpacesRequest_Filter_Id{
						Id: &provider.StorageSpaceId{
							OpaqueId: spaceID,
						},
					},
				},
			},
		})

		if err != nil {
			log.Error().Err(err).Msg("error getting space by id")
			handleError(ctx, err, w)
			return
		}
		if listRes.Status.Code != rpcv1beta1.Code_CODE_OK {
			handleRpcStatus(ctx, listRes.Status, fmt.Sprintf("ocgraph: failed to fetch storage space with id %s", spaceID), w)
			return
		}

		spaces := listRes.StorageSpaces
		if len(spaces) == 1 {
			user := appctx.ContextMustGetUser(ctx)
			root := spaces[0].GetRoot()
			drive := s.cs3StorageSpaceToDrive(ctx, user, spaces[0])
			_ = json.NewEncoder(w).Encode(&LabeledDrive{
				Drive: *drive,
				Root:  &LabeledDriveItem{DriveItem: *drive.Root, Labels: resourceLabels(ctx, gw, []*provider.ResourceId{root})[root]},
			})
			return
		}
	}

	handleCustomError(ctx, errors.New("space not found"), http.StatusNotFound, w)
}

func (s *svc) patchSpace(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	update := &libregraph.DriveUpdate{}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(update); err != nil {
		log.Error().Err(err).Interface("Body", r.Body).Msg("failed unmarshalling request body")
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	if update.Name == nil {
		handleBadRequest(ctx, errors.New("patching a space requires the space name"), w)
		return
	}

	gw, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		handleError(ctx, err, w)
		return
	}

	spaceId := r.PathValue("spaceID")
	updateRequest := &provider.UpdateStorageSpaceRequest{
		StorageSpace: &provider.StorageSpace{
			Id: &provider.StorageSpaceId{
				OpaqueId: spaceId,
			},
			Name: *update.Name,
		}}

	if len(update.Special) > 0 {
		updateData := update.Special[0]
		if updateData.Id == nil || updateData.SpecialFolder == nil {
			handleBadRequest(ctx, errors.New("Unsupported update type"), w)
			return
		}

		storage, _, id, ok := spaces.DecodeToResourceID(*updateData.Id)
		if !ok {
			handleBadRequest(ctx, errors.New("ID not in an understandable format"), w)
			return
		}

		statRes, err := gw.Stat(ctx, &provider.StatRequest{
			Ref: &provider.Reference{
				ResourceId: &provider.ResourceId{
					StorageId: storage,
					OpaqueId:  id,
				},
			},
		})

		if err != nil || statRes.Status == nil || statRes.Status.Code != rpcv1beta1.Code_CODE_OK {
			log.Error().Err(err).Any("res", statRes.Status).Msg("error statting provided special resource")
			handleError(ctx, err, w)
			return
		}

		switch *updateData.SpecialFolder.Name {
		case "readme":
			updateRequest.Field = &provider.UpdateStorageSpaceRequest_UpdateField{
				Field: &provider.UpdateStorageSpaceRequest_UpdateField_Metadata{
					Metadata: &provider.SpaceMetadata{
						Type: provider.SpaceMetadata_TYPE_README,
						Id:   statRes.Info.Path,
					},
				},
			}
		case "image":
			updateRequest.Field = &provider.UpdateStorageSpaceRequest_UpdateField{
				Field: &provider.UpdateStorageSpaceRequest_UpdateField_Metadata{
					Metadata: &provider.SpaceMetadata{
						Type: provider.SpaceMetadata_TYPE_THUMBNAIL,
						Id:   statRes.Info.Path,
					},
				},
			}
		default:
			handleBadRequest(ctx, errors.New("Unsupported update type"), w)
			return
		}
	} else if update.Description != nil {
		updateRequest.Field = &provider.UpdateStorageSpaceRequest_UpdateField{
			Field: &provider.UpdateStorageSpaceRequest_UpdateField_Description{
				Description: *update.Description,
			},
		}
	} else {
		handleBadRequest(ctx, errors.New("Unsupported update type"), w)
		return
	}

	res, err := gw.UpdateStorageSpace(ctx, updateRequest)

	if err != nil {
		log.Error().Err(err).Msg("Failed to call gateway UpdateStorageSpace")
		handleError(ctx, err, w)
		return
	}

	if res.Status.Code != rpcv1beta1.Code_CODE_OK {
		log.Error().Interface("response", res).Msg("error updating public share")
		handleError(ctx, err, w)
		return
	}

	user := appctx.ContextMustGetUser(ctx)
	space := s.cs3StorageSpaceToDrive(ctx, user, res.StorageSpace)
	_ = json.NewEncoder(w).Encode(space)
}

func isShareJail(spaceID string) bool {
	return spaceID == ShareJailID
}

func shareID(spaceID string) string {
	// TODO
	return ""
}

func fullURL(base, path string) string {
	// url.JoinPath expects already-escaped elements and fails on raw paths containing '%'
	// so we parse this manually
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	u.Path = filepath.Join(u.Path, path)
	u.RawPath = ""
	// .String() escapes characters in the path
	return u.String()
}

func cs3PermissionsToLibreGraph(user *userpb.User, perms *provider.ResourcePermissions) []libregraph.Permission {
	var p libregraph.Permission
	// we need to map the permissions to the roles
	switch {
	// having RemoveGrant qualifies you as a manager
	case perms.RemoveGrant:
		p.SetRoles([]string{*NewManagerUnifiedRole().Id})
	// InitiateFileUpload means you are an editor
	case perms.InitiateFileUpload:
		p.SetRoles([]string{*NewSpaceEditorUnifiedRole().Id})
	// Stat permission at least makes you a viewer
	case perms.Stat:
		p.SetRoles([]string{*NewSpaceViewerUnifiedRole().Id})
	}

	identity := &libregraph.Identity{
		DisplayName: user.DisplayName,
		Id:          &user.Id.OpaqueId,
	}

	p.GrantedToIdentities = []libregraph.IdentitySet{
		{
			User: identity,
		},
	}

	p.GrantedToV2 = &libregraph.SharePointIdentitySet{
		User: identity,
	}
	return []libregraph.Permission{p}
}

func (s *svc) ResourceInfoToDriveItem(r *provider.ResourceInfo, special string) libregraph.DriveItem {

	item := libregraph.DriveItem{
		Id:        libregraph.PtrString(spaces.EncodeToStringifiedResourceID(r.Id)),
		ETag:      libregraph.PtrString(r.Etag),
		Name:      libregraph.PtrString(r.Name),
		Size:      libregraph.PtrInt64(int64(r.Size)),
		WebDavUrl: libregraph.PtrString(fullURL(s.c.WebDavBase, r.Path)),
	}

	if len(strings.Split(r.Path, ".")) > 1 {
		mimetype := gomime.TypeByExtension(filepath.Ext(r.Path))
		if mimetype != "" {
			item.File = &libregraph.OpenGraphFile{
				MimeType: libregraph.PtrString(mimetype),
			}
		}
	}

	if special != "" {
		item.SpecialFolder = &libregraph.SpecialFolder{
			Name: libregraph.PtrString(special),
		}
	}

	return item
}
