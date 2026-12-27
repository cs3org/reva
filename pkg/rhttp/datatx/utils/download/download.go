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

// Package download provides a library to handle file download requests.
package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"path"
	"strconv"
	"sync"

	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/storage"
	"github.com/cs3org/reva/v3/pkg/utils"
	"github.com/rs/zerolog"
)

// GetOrHeadFile returns the requested file content.
func GetOrHeadFile(w http.ResponseWriter, r *http.Request, fs storage.FS, spaceID string) {
	ctx := r.Context()
	sublog := appctx.GetLogger(ctx).With().Str("svc", "datatx").Str("handler", "download").Logger()

	var fn string
	files, ok := r.URL.Query()["filename"]
	if !ok || len(files[0]) < 1 {
		fn = r.URL.Path
	} else {
		fn = files[0]
	}

	var ref *provider.Reference
	if spaceID == "" {
		// ensure the absolute path starts with '/'
		ref = &provider.Reference{Path: path.Join("/", fn)}
	} else {
		// build a storage space reference
		storageid, opaqeid, err := utils.SplitStorageSpaceID(spaceID)
		if err != nil {
			sublog.Error().Str("space_id", spaceID).Str("path", fn).Msg("invalid reference")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		ref = &provider.Reference{
			ResourceId: &provider.ResourceId{StorageId: storageid, OpaqueId: opaqeid},
			// ensure the relative path starts with '.'
			Path: utils.MakeRelativePath(fn),
		}
	}
	// TODO check preconditions like If-Range, If-Match ...

	md, err := fs.GetMD(ctx, ref, nil)
	if err != nil {
		handleError(w, &sublog, err, "stat")
		return
	}
	if md.PermissionSet != nil && !md.PermissionSet.InitiateFileDownload {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	versionKey := r.URL.Query().Get("version_key")
	size := int64(md.Size)
	header := r.Header.Get("Range")
	var ranges []storage.Range

	// No byte range is satisfiable on an empty file, not even "bytes=0-". RFC 9110 section 14.2
	// lets a server ignore the Range header, which is friendlier to clients than a 416.
	if r.Method == http.MethodGet && versionKey == "" && header != "" && size > 0 {
		ranges, err = ParseRange(header, size)
		if err != nil {
			if err == ErrNoOverlap {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			}
			sublog.Error().Err(err).Interface("md", md).Interface("ranges", ranges).Msg("range request not satisfiable")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)

			return
		}
		if SumRangesSize(ranges) > size {
			// The total number of bytes in all the ranges
			// is larger than the size of the file by
			// itself, so this is probably an attack, or a
			// dumb client. Ignore the range request.
			ranges = nil
		}
	}

	if versionKey != "" {
		stat, err := statRevision(ctx, fs, ref, versionKey)
		if err != nil {
			handleError(w, &sublog, err, "stat revision")
			return
		}
		size = int64(stat.Size)
	}

	if r.Method == http.MethodHead {
		if w.Header().Get("Content-Encoding") == "" {
			w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	var content io.ReadCloser
	if versionKey != "" {
		content, err = fs.DownloadRevision(ctx, ref, versionKey)
		if err != nil {
			handleError(w, &sublog, err, "download revision")
			return
		}
	} else {
		content, err = fs.Download(ctx, ref, ranges)
		if err != nil {
			var unsatisfied interface{ UnsatisfiedRangeSize() int64 }
			var refused interface{ IsRangeNotSatisfiable() }
			var unsupported errtypes.IsNotSupported
			if len(ranges) > 0 && (errors.As(err, &unsatisfied) || errors.As(err, &refused) || errors.As(err, &unsupported)) {
				if unsatisfied != nil {
					current := unsatisfied.UnsatisfiedRangeSize()
					// Suffix ranges move when the file shrinks after stat.
					if _, rangeErr := ParseRange(header, current); current < 0 || rangeErr != ErrNoOverlap {
						handleError(w, &sublog, err, "download")
						return
					}
					w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", current))
				}
				sublog.Error().Err(err).Any("ranges", ranges).Msg("range request not satisfiable")
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			handleError(w, &sublog, err, "download")
			return
		}
	}

	code, sendSize := http.StatusOK, size
	var mw *multipart.Writer
	if len(ranges) > 0 {
		code = http.StatusPartialContent
		w.Header().Set("Accept-Ranges", "bytes")
	}
	if len(ranges) > 1 {
		// Cancellation must also release a blocked storage read.
		closeSource := sync.OnceFunc(func() { _ = content.Close() })
		defer closeSource()
		stop := context.AfterFunc(ctx, closeSource)
		defer stop()

		sendSize = RangesMIMESize(ranges, md.MimeType, size)
		mw = multipart.NewWriter(w)
		w.Header().Set("Content-Type", "multipart/byteranges; boundary="+mw.Boundary())
	} else {
		defer content.Close()
		if len(ranges) == 1 {
			sendSize = ranges[0].Length
			w.Header().Set("Content-Range", ranges[0].ContentRange(size))
		}
	}

	if w.Header().Get("Content-Encoding") == "" {
		w.Header().Set("Content-Length", strconv.FormatInt(sendSize, 10))
	}
	w.WriteHeader(code)

	if mw == nil {
		_, err = io.CopyN(w, content, sendSize)
	} else {
		for _, ra := range ranges {
			if ctx.Err() != nil {
				return
			}
			part, err := mw.CreatePart(ra.MimeHeader(md.MimeType, size))
			if err != nil {
				sublog.Error().Err(err).Msg("error creating multipart response")
				return
			}
			if _, err := io.CopyN(part, content, ra.Length); err != nil {
				sublog.Error().Err(err).Msg("error copying range to response")
				return
			}
		}
		err = mw.Close()
	}
	if err != nil {
		sublog.Error().Err(err).Msg("error copying data to response")
	}
}

func statRevision(ctx context.Context, fs storage.FS, ref *provider.Reference, revisionKey string) (*provider.FileVersion, error) {
	versions, err := fs.ListRevisions(ctx, ref)
	if err != nil {
		return nil, err
	}
	for _, v := range versions {
		if v.Key == revisionKey {
			return v, nil
		}
	}
	return nil, errtypes.NotFound("version not found")
}

func handleError(w http.ResponseWriter, log *zerolog.Logger, err error, action string) {
	var notFound errtypes.IsNotFound
	var denied errtypes.IsPermissionDenied
	switch {
	case errors.As(err, &notFound):
		log.Debug().Err(err).Str("action", action).Msg("file not found")
		w.WriteHeader(http.StatusNotFound)
	case errors.As(err, &denied):
		log.Debug().Err(err).Str("action", action).Msg("permission denied")
		w.WriteHeader(http.StatusForbidden)
	default:
		log.Error().Err(err).Str("action", action).Msg("unexpected error")
		w.WriteHeader(http.StatusInternalServerError)
	}
}
