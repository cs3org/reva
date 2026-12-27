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
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/rs/zerolog"
	gstatus "google.golang.org/grpc/status"

	"github.com/cs3org/reva/v3/internal/grpc/services/storageprovider"
	"github.com/cs3org/reva/v3/internal/http/services/datagateway"
	"github.com/cs3org/reva/v3/internal/http/services/owncloud/ocgraph"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/rhttp/datatx/utils/download"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/spaces"
	"github.com/cs3org/reva/v3/pkg/utils"
)

func (s *svc) handlePathGet(w http.ResponseWriter, r *http.Request, ns string) {
	ctx := r.Context()
	fn := path.Join(ns, r.URL.Path)

	sublog := appctx.GetLogger(ctx).With().Str("path", fn).Str("svc", "ocdav").Str("handler", "get").Logger()

	ref := &provider.Reference{Path: fn}
	dlProtocol := "simple"
	if idRef, ok := requestWasMadeToResourceId(ctx, fn); ok {
		// The storage provider serves a relative reference only with the spaces protocol.
		ref, dlProtocol = idRef, "spaces"
	}
	s.handleGet(ctx, w, r, ref, dlProtocol, sublog)
}

func (s *svc) handleGet(ctx context.Context, w http.ResponseWriter, r *http.Request, ref *provider.Reference, dlProtocol string, log zerolog.Logger) {
	client, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	sReq := &provider.StatRequest{Ref: ref}
	sRes, err := client.Stat(ctx, sReq)
	switch {
	case err != nil:
		log.Error().Err(err).Msg("error sending grpc stat request")
		w.WriteHeader(http.StatusInternalServerError)
		return
	case sRes.Status.Code != rpc.Code_CODE_OK:
		HandleErrorStatus(&log, w, sRes.Status)
		return
	case sRes.Info.Type == provider.ResourceType_RESOURCE_TYPE_CONTAINER:
		log.Warn().Msg("resource is a folder and cannot be downloaded")
		w.WriteHeader(http.StatusNotImplemented)
		return
	}

	logResourceAccess(ctx, &log, sRes.Info)

	dReq := &provider.InitiateFileDownloadRequest{Ref: ref}
	dRes, err := client.InitiateFileDownload(ctx, dReq)
	if err != nil {
		log.Error().Err(err).Msg("error initiating file download")
		w.WriteHeader(ocgraph.GrpcCodeToHTTPStatus(gstatus.Code(err)))
		return
	} else if dRes.Status.Code != rpc.Code_CODE_OK {
		HandleErrorStatus(&log, w, dRes.Status)
		return
	}

	var ep, token string
	for _, p := range dRes.Protocols {
		if p.Protocol == dlProtocol {
			ep, token = p.DownloadEndpoint, p.Token
		}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, ep, nil)
	if err != nil {
		log.Error().Err(err).Msg("error creating http request")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	httpReq.Header.Set(datagateway.TokenTransportHeader, token)

	if r.Header.Get(HeaderRange) != "" {
		httpReq.Header.Set(HeaderRange, r.Header.Get(HeaderRange))
	}

	httpClient := s.client

	httpRes, err := httpClient.Do(httpReq)
	if err != nil {
		log.Error().Err(err).Msg("error performing http request")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	defer httpRes.Body.Close()

	if httpRes.StatusCode != http.StatusOK && httpRes.StatusCode != http.StatusPartialContent {
		values := httpRes.Header.Values(HeaderContentRange)
		if httpRes.StatusCode == http.StatusRequestedRangeNotSatisfiable && len(values) > 0 {
			if len(values) != 1 || !validUnsatisfiedRange(r.Header.Get(HeaderRange), values[0]) {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Header().Set(HeaderContentRange, values[0])
		}
		w.WriteHeader(httpRes.StatusCode)
		return
	}

	info := sRes.Info

	name := path.Base(r.URL.Path)
	// A URL with only a resource id has no file name in its path.
	if ref.ResourceId != nil {
		name = path.Base(info.Path)
	}

	w.Header().Set(HeaderContentType, info.MimeType)
	w.Header().Set(HeaderContentDisposistion, "attachment; filename*=UTF-8''"+
		url.PathEscape(name)+"; filename=\""+name+"\"")
	w.Header().Set(HeaderETag, info.Etag)
	w.Header().Set(HeaderOCFileID, spaces.EncodeToStringifiedResourceID(info.Id))
	w.Header().Set(HeaderOCETag, info.Etag)
	t := utils.TSToTime(info.Mtime).UTC()
	lastModifiedString := t.Format(time.RFC1123Z)
	w.Header().Set(HeaderLastModified, lastModifiedString)

	if httpRes.StatusCode == http.StatusPartialContent {
		contentType := httpRes.Header.Get(HeaderContentType)
		if mediaType, _, err := mime.ParseMediaType(contentType); err == nil && mediaType == "multipart/byteranges" {
			w.Header().Set(HeaderContentType, contentType)
		} else {
			w.Header().Set(HeaderContentRange, httpRes.Header.Get(HeaderContentRange))
		}
		w.Header().Set(HeaderContentLength, httpRes.Header.Get(HeaderContentLength))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set(HeaderContentLength, strconv.FormatUint(info.Size, 10))
	}
	if info.Checksum != nil && info.Checksum.Type != provider.ResourceChecksumType_RESOURCE_CHECKSUM_TYPE_INVALID && info.Checksum.Type != provider.ResourceChecksumType_RESOURCE_CHECKSUM_TYPE_UNSET {
		// the Nextcloud client only accepts "Adler32", the ownCloud client accepts any case
		checksumType := strings.ToUpper(string(storageprovider.GRPC2PKGXS(info.Checksum.Type)))
		if info.Checksum.Type == provider.ResourceChecksumType_RESOURCE_CHECKSUM_TYPE_ADLER32 {
			checksumType = "Adler32"
		}
		w.Header().Set(HeaderOCChecksum, fmt.Sprintf("%s:%s", checksumType, info.Checksum.Sum))
	}
	var c int64
	if c, err = io.Copy(w, httpRes.Body); err != nil {
		log.Error().Err(err).Msg("error finishing copying data to response")
	}
	if httpRes.Header.Get(HeaderContentLength) != "" {
		i, err := strconv.ParseInt(httpRes.Header.Get(HeaderContentLength), 10, 64)
		if err != nil {
			log.Error().Err(err).Str("content-length", httpRes.Header.Get(HeaderContentLength)).Msg("invalid content length in datagateway response")
		}
		if i != c {
			log.Error().Int64("content-length", i).Int64("transferred-bytes", c).Msg("content length vs transferred bytes mismatch")
		}
	}
	// TODO we need to send the If-Match etag in the GET to the datagateway to prevent race conditions between stating and reading the file
}

func validUnsatisfiedRange(header, contentRange string) bool {
	unit, length, ok := strings.Cut(contentRange, " */")
	if !ok || !strings.EqualFold(unit, "bytes") {
		return false
	}
	size, err := strconv.ParseUint(length, 10, 63)
	if err != nil {
		return false
	}
	_, err = download.ParseRange(header, int64(size))
	return err == download.ErrNoOverlap
}
