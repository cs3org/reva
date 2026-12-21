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

package ocdav

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/rs/zerolog"
	gstatus "google.golang.org/grpc/status"

	"github.com/cs3org/reva/v3/internal/http/services/owncloud/ocgraph"
	"github.com/cs3org/reva/v3/internal/http/services/owncloud/ocs/conversions"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/spaces"

	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/storage"
	"github.com/cs3org/reva/v3/pkg/utils"
	"github.com/cs3org/reva/v3/pkg/utils/resourceid"
)

// TrashbinHandler handles trashbin requests.
type TrashbinHandler struct {
	gatewaySvc string
}

const (
	DateFromHeader = "X-Trashbin-From"
	DateToHeader   = "X-Trashbin-To"
)

func (h *TrashbinHandler) init(c *Config) error {
	h.gatewaySvc = c.GatewaySvc
	return nil
}

// HandlerSpaces serves the trash bin of a space, which the route addresses by
// space id.
func (h *TrashbinHandler) HandlerSpaces(s *svc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			s.handleOptions(w, r)
			return
		}
		h.handleTrashbinSpaces(s, w, r)
	})
}

func (h *TrashbinHandler) handleTrashbinSpaces(s *svc, w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	var storageSpaceID string
	storageSpaceID, r.URL.Path = segment(r.URL.Path)

	_, base, ok := spaces.DecodeStorageSpaceIDToPath(storageSpaceID)
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	log.Debug().Str("path", base).Msg("decoded space base path")

	u := appctx.ContextMustGetUser(ctx)

	// A key can have more than one segment, so the rest of the path is the item path.
	var key string
	key, r.URL.Path = segment(r.URL.Path)

	if r.Method == MethodPropfind {
		h.listTrashbin(w, r, s, path.Join(ctx.Value(ctxKeyBaseURI).(string), "trash-bin", storageSpaceID), base, key, r.URL.Path)
		return
	}

	if key != "" && r.Method == MethodMove {
		// find path in url relative to trash base
		// TODO make request.php optional in destination header
		dst, err := extractDestination(r, "")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		dst = path.Clean(dst)

		log.Debug().Str("key", key).Str("dst", dst).Msg("restore")

		h.restore(w, r, s, u, base, dst, key, r.URL.Path)
		return
	}

	if r.Method == http.MethodDelete {
		h.delete(w, r, s, u, base, key, r.URL.Path)
		return
	}

	http.Error(w, "501 Not implemented", http.StatusNotImplemented)
}

// Handler serves a user's own trash bin, which the route addresses by
// username.
func (h *TrashbinHandler) Handler(s *svc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		log := appctx.GetLogger(ctx)

		if r.Method == http.MethodOptions {
			s.handleOptions(w, r)
			return
		}

		var username string
		username, r.URL.Path = segment(r.URL.Path)

		if username == "" {
			// listing is disabled, no auth will change that
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		u, ok := appctx.ContextGetUser(ctx)
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if u.Username != username {
			log.Debug().Str("username", username).Interface("user", u).Msg("trying to read another users trash")
			// listing other users trash is forbidden, no auth will change that
			b, err := Marshal(exception{
				code: SabredavNotAuthenticated,
			}, "")
			if err != nil {
				log.Error().Msgf("error marshaling xml response: %s", b)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, err = w.Write(b)
			if err != nil {
				log.Error().Msgf("error writing xml response: %s", b)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			return
		}

		// key will be a base64 encoded cs3 path, it uniquely identifies a trash item & storage
		var key string
		key, r.URL.Path = segment(r.URL.Path)

		// If the recycle bin corresponding to a speicific path is requested, use that.
		// If not, we user the user home to route the request
		basePath := r.URL.Query().Get("base_path")
		if basePath == "" {
			gc, err := service.Gateway(ctx)
			if err != nil {
				// TODO(jfd) how do we make the user aware that some storages are not available?
				// opaque response property? Or a list of errors?
				// add a recycle entry with the path to the storage that produced the error?
				log.Error().Err(err).Msg("error getting gateway client")
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			getHomeRes, err := gc.GetHome(ctx, &provider.GetHomeRequest{})
			if err != nil {
				log.Error().Err(err).Msg("error calling GetHome")
				w.WriteHeader(ocgraph.GrpcCodeToHTTPStatus(gstatus.Code(err)))
				return
			}
			if getHomeRes.Status.Code != rpc.Code_CODE_OK {
				HandleErrorStatus(log, w, getHomeRes.Status)
				return
			}
			basePath = getHomeRes.Path
			ctx = context.WithValue(ctx, ctxHomePath, getHomeRes.Path)
		}

		if r.Method == MethodPropfind {
			h.listTrashbin(w, r, s, path.Join(ctx.Value(ctxKeyBaseURI).(string), username), basePath, key, r.URL.Path)
			return
		}
		if key != "" && r.Method == MethodMove {
			// find path in url relative to trash base
			trashBase := ctx.Value(ctxKeyBaseURI).(string)
			baseURI := path.Join(path.Dir(trashBase), "files", username)
			ctx = context.WithValue(ctx, ctxKeyBaseURI, baseURI)
			r = r.WithContext(ctx)

			// TODO make request.php optional in destination header
			dst, err := extractDestination(r, "")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			dst = path.Clean(dst)

			log.Debug().Str("key", key).Str("dst", dst).Msg("restore")

			h.restore(w, r, s, u, basePath, dst, key, r.URL.Path)
			return
		}

		if r.Method == http.MethodDelete {
			h.delete(w, r, s, u, basePath, key, r.URL.Path)
			return
		}

		http.Error(w, "501 Not implemented", http.StatusNotImplemented)
	})
}

// listTrashbin lists the trash bin, or one of its folders. hrefBase is the href of the trash bin root.
func (h *TrashbinHandler) listTrashbin(w http.ResponseWriter, r *http.Request, s *svc, hrefBase, basePath, key, itemPath string) {
	ctx := r.Context()
	href := path.Join(hrefBase, key, itemPath)
	depth := r.Header.Get(HeaderDepth)
	if depth == "" {
		depth = "1"
	}

	sublog := appctx.GetLogger(ctx).With().Logger()

	// Refused for the same reason as in getResourceInfos.
	if depth == "infinity" {
		w.WriteHeader(http.StatusForbidden)
		b, err := Marshal(exception{
			code:    SabredavPermissionDenied,
			message: "PROPFIND with Depth: infinity is not supported",
		}, "")
		HandleWebdavError(&sublog, w, b, err)
		return
	}
	// see https://tools.ietf.org/html/rfc4918#section-9.1
	if depth != "0" && depth != "1" {
		sublog.Debug().Str("depth", depth).Msgf("invalid Depth header value")
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	if depth == "0" {
		propRes, err := h.formatTrashPropfind(s, nil, nil, basePath, hrefBase, href)
		if err != nil {
			sublog.Error().Err(err).Msg("error formatting propfind")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set(HeaderDav, "1, 3, extended-mkcol")
		w.Header().Set(HeaderContentType, "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, err = w.Write([]byte(propRes))
		if err != nil {
			sublog.Error().Err(err).Msg("error writing body")
			return
		}
		return
	}

	pf, status, err := readPropfind(r.Body)
	if err != nil {
		sublog.Debug().Err(err).Msg("error reading propfind request")
		w.WriteHeader(status)
		return
	}

	gc, err := service.Gateway(ctx)
	if err != nil {
		// TODO(jfd) how do we make the user aware that some storages are not available?
		// opaque response property? Or a list of errors?
		// add a recycle entry with the path to the storage that produced the error?
		sublog.Error().Err(err).Msg("error getting gateway client")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	// resolve date boundaries, ignore if invalid/missing
	fromTS, _ := conversions.ParseTimestamp(r.URL.Query().Get("from"))
	toTS, _ := conversions.ParseTimestamp(r.URL.Query().Get("to"))

	if fromTS == nil {
		fromTS, _ = conversions.ParseTimestamp(r.Header.Get(DateFromHeader))
	}

	if toTS == nil {
		toTS, _ = conversions.ParseTimestamp(r.Header.Get(DateToHeader))
	}

	// ask gateway for recycle items
	getRecycleRes, err := gc.ListRecycle(ctx, &provider.ListRecycleRequest{
		Ref:    &provider.Reference{Path: basePath},
		FromTs: fromTS,
		ToTs:   toTS,
		Key:    path.Join(key, itemPath),
	})
	if err != nil {
		sublog.Error().Err(err).Msg("error calling ListRecycle")
		w.WriteHeader(ocgraph.GrpcCodeToHTTPStatus(gstatus.Code(err)))
		return
	}

	if getRecycleRes.Status.Code == rpc.Code_CODE_INVALID_ARGUMENT {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if getRecycleRes.Status.Code != rpc.Code_CODE_OK {
		HandleErrorStatus(&sublog, w, getRecycleRes.Status)
		return
	}

	propRes, err := h.formatTrashPropfind(s, &pf, getRecycleRes.RecycleItems, basePath, hrefBase, href)
	if err != nil {
		sublog.Error().Err(err).Msg("error formatting propfind")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set(HeaderDav, "1, 3, extended-mkcol")
	w.Header().Set(HeaderContentType, "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, err = w.Write([]byte(propRes))
	if err != nil {
		sublog.Error().Err(err).Msg("error writing body")
		return
	}
}

func (h *TrashbinHandler) formatTrashPropfind(s *svc, pf *propfindXML, items []*provider.RecycleItem, basePath, hrefBase, href string) (string, error) {
	responses := make([]*responseXML, 0, len(items)+1)
	// add trashbin dir . entry
	responses = append(responses, &responseXML{
		Href: encodePath(href + "/"), // url encode response.Href TODO
		Propstat: []propstatXML{
			{
				Status: "HTTP/1.1 200 OK",
				Prop: []*propertyXML{
					s.newPropRaw("d:resourcetype", "<d:collection/>"),
				},
			},
			{
				Status: "HTTP/1.1 404 Not Found",
				Prop: []*propertyXML{
					s.newProp("oc:trashbin-original-filename", ""),
					s.newProp("oc:trashbin-original-location", ""),
					s.newProp("oc:trashbin-delete-datetime", ""),
					s.newProp("d:getcontentlength", ""),
				},
			},
		},
	})

	for i := range items {
		res, err := h.itemToPropResponse(s, pf, items[i], basePath, hrefBase)
		if err != nil {
			return "", err
		}
		responses = append(responses, res)
	}
	responsesXML, err := xml.Marshal(&responses)
	if err != nil {
		return "", err
	}

	msg := `<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:" `
	msg += `xmlns:s="http://sabredav.org/ns" xmlns:oc="http://owncloud.org/ns">`
	msg += string(responsesXML) + `</d:multistatus>`
	return msg, nil
}

// itemToPropResponse needs to create a listing that contains a key and destination
// the key is the name of an entry in the trash listing
// for now we need to limit trash to the users home, so we can expect all trash keys to have the home storage as the opaque id.
func (h *TrashbinHandler) itemToPropResponse(s *svc, pf *propfindXML, item *provider.RecycleItem, basePath, hrefBase string) (*responseXML, error) {
	ref := path.Join(hrefBase, item.Key)
	if item.Type == provider.ResourceType_RESOURCE_TYPE_CONTAINER {
		ref += "/"
	}

	response := responseXML{
		Href:     encodePath(ref), // url encode response.Href
		Propstat: []propstatXML{},
	}

	// TODO(jfd): if the path we list here is taken from the ListRecycle request we rely on the gateway to prefix it with the mount point

	t := utils.TSToTime(item.DeletionTime).UTC()
	dTime := t.Format(time.RFC1123Z)
	restorePath := strings.TrimPrefix(strings.TrimPrefix(item.Ref.Path, basePath), "/")
	_, browsable := item.GetOpaque().GetMap()[storage.RecycleItemBrowsable]

	// when allprops has been requested
	if pf.Allprop != nil {
		// return all known properties
		response.Propstat = append(response.Propstat, propstatXML{
			Status: "HTTP/1.1 200 OK",
			Prop:   []*propertyXML{},
		})
		// yes this is redundant, can be derived from oc:trashbin-original-location which contains the full path, clients should not fetch it
		response.Propstat[0].Prop = append(response.Propstat[0].Prop, s.newProp("oc:trashbin-original-filename", path.Base(item.Ref.Path)))
		response.Propstat[0].Prop = append(response.Propstat[0].Prop, s.newProp("oc:trashbin-original-location", restorePath))
		response.Propstat[0].Prop = append(response.Propstat[0].Prop, s.newProp("oc:trashbin-delete-timestamp", strconv.FormatUint(item.DeletionTime.Seconds, 10)))
		response.Propstat[0].Prop = append(response.Propstat[0].Prop, s.newProp("oc:trashbin-delete-datetime", dTime))
		if browsable {
			response.Propstat[0].Prop = append(response.Propstat[0].Prop, s.newProp("oc:trashbin-browsable", "1"))
		}
		if item.Type == provider.ResourceType_RESOURCE_TYPE_CONTAINER {
			response.Propstat[0].Prop = append(response.Propstat[0].Prop, s.newPropRaw("d:resourcetype", "<d:collection/>"))
			// TODO(jfd): decide if we can and want to list oc:size for folders
		} else {
			response.Propstat[0].Prop = append(response.Propstat[0].Prop,
				s.newProp("d:resourcetype", ""),
				s.newProp("d:getcontentlength", fmt.Sprintf("%d", item.Size)),
			)
		}
	} else {
		// otherwise return only the requested properties
		propstatOK := propstatXML{
			Status: "HTTP/1.1 200 OK",
			Prop:   []*propertyXML{},
		}
		propstatNotFound := propstatXML{
			Status: "HTTP/1.1 404 Not Found",
			Prop:   []*propertyXML{},
		}
		size := fmt.Sprintf("%d", item.Size)
		for i := range pf.Prop {
			switch pf.Prop[i].Space {
			case _nsOwncloud:
				switch pf.Prop[i].Local {
				case "oc:size":
					if item.Type == provider.ResourceType_RESOURCE_TYPE_CONTAINER {
						propstatOK.Prop = append(propstatOK.Prop, s.newProp("d:getcontentlength", size))
					} else {
						propstatNotFound.Prop = append(propstatNotFound.Prop, s.newProp("oc:size", ""))
					}
				case "trashbin-original-filename":
					// yes this is redundant, can be derived from oc:trashbin-original-location which contains the full path, clients should not fetch it
					propstatOK.Prop = append(propstatOK.Prop, s.newProp("oc:trashbin-original-filename", path.Base(item.Ref.Path)))
				case "trashbin-original-location":
					// TODO (jfd) double check and clarify the cs3 spec what the Key is about and if Path is only the folder that contains the file or if it includes the filename
					propstatOK.Prop = append(propstatOK.Prop, s.newProp("oc:trashbin-original-location", restorePath))
				case "trashbin-delete-datetime":
					propstatOK.Prop = append(propstatOK.Prop, s.newProp("oc:trashbin-delete-datetime", dTime))
				case "trashbin-delete-timestamp":
					propstatOK.Prop = append(propstatOK.Prop, s.newProp("oc:trashbin-delete-timestamp", strconv.FormatUint(item.DeletionTime.Seconds, 10)))
				case "trashbin-browsable":
					if browsable {
						propstatOK.Prop = append(propstatOK.Prop, s.newProp("oc:trashbin-browsable", "1"))
					} else {
						propstatNotFound.Prop = append(propstatNotFound.Prop, s.newProp("oc:trashbin-browsable", ""))
					}
				default:
					propstatNotFound.Prop = append(propstatNotFound.Prop, s.newProp("oc:"+pf.Prop[i].Local, ""))
				}
			case _nsDav:
				switch pf.Prop[i].Local {
				case "getcontentlength":
					if item.Type == provider.ResourceType_RESOURCE_TYPE_CONTAINER {
						propstatNotFound.Prop = append(propstatNotFound.Prop, s.newProp("d:getcontentlength", ""))
					} else {
						propstatOK.Prop = append(propstatOK.Prop, s.newProp("d:getcontentlength", size))
					}
				case "resourcetype":
					if item.Type == provider.ResourceType_RESOURCE_TYPE_CONTAINER {
						propstatOK.Prop = append(propstatOK.Prop, s.newPropRaw("d:resourcetype", "<d:collection/>"))
					} else {
						propstatOK.Prop = append(propstatOK.Prop, s.newProp("d:resourcetype", ""))
						// redirectref is another option
					}
				case "getcontenttype":
					if item.Type == provider.ResourceType_RESOURCE_TYPE_CONTAINER {
						propstatOK.Prop = append(propstatOK.Prop, s.newProp("d:getcontenttype", "httpd/unix-directory"))
					} else {
						propstatNotFound.Prop = append(propstatNotFound.Prop, s.newProp("d:getcontenttype", ""))
					}
				default:
					propstatNotFound.Prop = append(propstatNotFound.Prop, s.newProp("d:"+pf.Prop[i].Local, ""))
				}
			default:
				// TODO (jfd) lookup shortname for unknown namespaces?
				propstatNotFound.Prop = append(propstatNotFound.Prop, s.newProp(pf.Prop[i].Space+":"+pf.Prop[i].Local, ""))
			}
		}
		response.Propstat = append(response.Propstat, propstatOK, propstatNotFound)
	}

	return &response, nil
}

func (h *TrashbinHandler) restore(w http.ResponseWriter, r *http.Request, s *svc, u *userpb.User, basePath, dst, key, itemPath string) {
	ctx := r.Context()
	sublog := appctx.GetLogger(ctx).With().Logger()

	overwrite := r.Header.Get(HeaderOverwrite)

	overwrite = strings.ToUpper(overwrite)
	if overwrite == "" {
		overwrite = "T"
	}

	if overwrite != "T" && overwrite != "F" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	client, err := service.Gateway(ctx)
	if err != nil {
		sublog.Error().Err(err).Msg("error getting grpc client")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	dstRef := &provider.Reference{
		Path: dst,
	}

	dstStatReq := &provider.StatRequest{
		Ref: dstRef,
	}

	dstStatRes, err := client.Stat(ctx, dstStatReq)
	if err != nil {
		sublog.Error().Err(err).Msg("error sending grpc stat request")
		w.WriteHeader(ocgraph.GrpcCodeToHTTPStatus(gstatus.Code(err)))
		return
	}

	if dstStatRes.Status.Code != rpc.Code_CODE_OK && dstStatRes.Status.Code != rpc.Code_CODE_NOT_FOUND {
		HandleErrorStatus(&sublog, w, dstStatRes.Status)
		return
	}

	// Restoring to a non-existent location is not supported by the WebDAV spec. The following block ensures the target
	// restore location exists, and if it doesn't returns a conflict error code.
	if dstStatRes.Status.Code == rpc.Code_CODE_NOT_FOUND && isNested(dst) {
		parentStatReq := &provider.StatRequest{
			Ref: &provider.Reference{Path: filepath.Dir(dst)},
		}

		parentStatResponse, err := client.Stat(ctx, parentStatReq)
		if err != nil {
			sublog.Error().Err(err).Msg("error sending grpc stat request")
			w.WriteHeader(ocgraph.GrpcCodeToHTTPStatus(gstatus.Code(err)))
			return
		}

		if parentStatResponse.Status.Code == rpc.Code_CODE_NOT_FOUND {
			HandleErrorStatus(&sublog, w, &rpc.Status{Code: rpc.Code_CODE_FAILED_PRECONDITION})
			return
		}
	}

	successCode := http.StatusCreated // 201 if new resource was created, see https://tools.ietf.org/html/rfc4918#section-9.9.4
	if dstStatRes.Status.Code == rpc.Code_CODE_OK {
		successCode = http.StatusNoContent // 204 if target already existed, see https://tools.ietf.org/html/rfc4918#section-9.9.4
	}

	req := &provider.RestoreRecycleItemRequest{
		// use the target path to find the storage provider
		// this means we can only undelete on the same storage, not to a different folder
		// use the key which is prefixed with the StoragePath to lookup the correct storage ...
		// TODO currently limited to the home storage
		Ref: &provider.Reference{
			Path: basePath,
		},
		Key:        path.Join(key, itemPath),
		RestoreRef: &provider.Reference{Path: dst},
	}
	// A restore never overwrites: with force, the storage renames the items that are in the way.
	if overwrite == "T" {
		req.Opaque = &typespb.Opaque{Map: map[string]*typespb.OpaqueEntry{
			storage.RecycleRestoreForce: {Decoder: "plain", Value: []byte("true")},
		}}
	}

	res, err := client.RestoreRecycleItem(ctx, req)
	if err != nil {
		sublog.Error().Err(err).Msg("error sending a grpc restore recycle item request")
		w.WriteHeader(ocgraph.GrpcCodeToHTTPStatus(gstatus.Code(err)))
		return
	}

	if res.Status.Code != rpc.Code_CODE_OK {
		if res.Status.Code == rpc.Code_CODE_PERMISSION_DENIED {
			w.WriteHeader(http.StatusForbidden)
			b, err := Marshal(exception{
				code:    SabredavPermissionDenied,
				message: "Permission denied to restore",
			}, "")
			HandleWebdavError(&sublog, w, b, err)
		}
		if res.Status.Code == rpc.Code_CODE_ALREADY_EXISTS {
			writeRestoreCollisions(w, &sublog, res)
			return
		}
		HandleErrorStatus(&sublog, w, res.Status)
		return
	}

	dstStatRes, err = client.Stat(ctx, dstStatReq)
	if err != nil {
		sublog.Error().Err(err).Msg("error sending grpc stat request")
		w.WriteHeader(ocgraph.GrpcCodeToHTTPStatus(gstatus.Code(err)))
		return
	}
	if dstStatRes.Status.Code != rpc.Code_CODE_OK {
		HandleErrorStatus(&sublog, w, dstStatRes.Status)
		return
	}

	info := dstStatRes.Info
	w.Header().Set(HeaderContentType, info.MimeType)
	w.Header().Set(HeaderETag, info.Etag)
	w.Header().Set(HeaderOCFileID, resourceid.OwnCloudResourceIDWrap(info.Id))
	w.Header().Set(HeaderOCETag, info.Etag)

	w.WriteHeader(successCode)
}

// writeRestoreCollisions answers 412 with the items that the restore did not put back, so that the client can
// restore each of them again with force. A storage that does not report them gives an empty list.
func writeRestoreCollisions(w http.ResponseWriter, log *zerolog.Logger, res *provider.RestoreRecycleItemResponse) {
	var collisions storage.RecycleCollisions
	if e, ok := res.GetOpaque().GetMap()[storage.RecycleRestoreCollisions]; ok {
		if err := json.Unmarshal(e.Value, &collisions); err != nil {
			log.Error().Err(err).Msg("error decoding the restore collisions")
		}
	}
	type collisionXML struct {
		Key  string `xml:"oc:key"`
		Path string `xml:"oc:path"`
	}
	list := struct {
		XMLName    xml.Name       `xml:"oc:collisions"`
		Xmlnsoc    string         `xml:"xmlns:oc,attr"`
		Collisions []collisionXML `xml:"oc:collision"`
	}{Xmlnsoc: _nsOwncloud}
	for _, c := range collisions {
		list.Collisions = append(list.Collisions, collisionXML{Key: c.Key, Path: c.Path})
	}
	inner, err := xml.Marshal(list)
	if err != nil {
		log.Error().Err(err).Msg("error encoding the restore collisions")
	}

	w.WriteHeader(http.StatusPreconditionFailed)
	b, err := Marshal(exception{
		code:     SabredavPreconditionFailed,
		message:  "An item is already at the original path, and the overwrite header is set to false",
		header:   HeaderOverwrite,
		innerXML: inner,
	}, "")
	HandleWebdavError(log, w, b, err)
}

// delete has only a key.
func (h *TrashbinHandler) delete(w http.ResponseWriter, r *http.Request, s *svc, u *userpb.User, basePath, key, itemPath string) {
	ctx := r.Context()
	sublog := appctx.GetLogger(ctx).With().Str("key", key).Logger()

	client, err := service.Gateway(ctx)
	if err != nil {
		sublog.Error().Err(err).Msg("error getting grpc client")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	// set key as opaque id, the storageprovider will use it as the key for the
	// storage drives  PurgeRecycleItem key call

	req := &provider.PurgeRecycleRequest{
		Ref: &provider.Reference{
			Path: basePath,
		},
		Key: path.Join(key, itemPath),
	}

	res, err := client.PurgeRecycle(ctx, req)
	if err != nil {
		sublog.Error().Err(err).Msg("error sending a grpc restore recycle item request")
		w.WriteHeader(ocgraph.GrpcCodeToHTTPStatus(gstatus.Code(err)))
		return
	}
	switch res.Status.Code {
	case rpc.Code_CODE_OK:
		w.WriteHeader(http.StatusNoContent)
	case rpc.Code_CODE_NOT_FOUND:
		sublog.Debug().Str("path", basePath).Str("key", key).Interface("status", res.Status).Msg("resource not found")
		w.WriteHeader(http.StatusConflict)
		m := fmt.Sprintf("path %s not found", basePath)
		b, err := Marshal(exception{
			code:    SabredavConflict,
			message: m,
		}, "")
		HandleWebdavError(&sublog, w, b, err)
	case rpc.Code_CODE_PERMISSION_DENIED:
		w.WriteHeader(http.StatusForbidden)
		var m string
		if key == "" {
			m = "Permission denied to purge recycle"
		} else {
			m = "Permission denied to delete"
		}
		b, err := Marshal(exception{
			code:    SabredavPermissionDenied,
			message: m,
		}, "")
		HandleWebdavError(&sublog, w, b, err)
	default:
		HandleErrorStatus(&sublog, w, res.Status)
	}
}

func isNested(p string) bool {
	dir, _ := path.Split(p)
	return dir != "/"
}
