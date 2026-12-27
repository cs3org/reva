// Copyright 2018-2026 CERN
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

package byterange

import (
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/storage"
)

func Validate(ranges []storage.Range) error {
	if len(ranges) > 1 {
		return errtypes.NotSupported("Download with multiple ranges is not supported with this storage driver")
	}
	if len(ranges) == 1 {
		r := ranges[0]
		if r.Start < 0 || r.Length <= 0 || r.Start > math.MaxInt64-r.Length {
			return errtypes.BadRequest("invalid byte range")
		}
	}
	return nil
}

var contentRange = regexp.MustCompile(`(?i)^bytes ([0-9]+)-([0-9]+)/([0-9]+|\*)$`)
var unsatisfiedRange = regexp.MustCompile(`(?i)^bytes \*/([0-9]+)$`)

// Unsatisfiable carries the upstream length, which can change after stat.
type Unsatisfiable int64

func (e Unsatisfiable) Error() string { return "HTTP 416: range not satisfiable" }

func (e Unsatisfiable) UnsatisfiedRangeSize() int64 { return int64(e) }

type unsizedRefusal struct{}

func (unsizedRefusal) Error() string          { return "HTTP 416: range not satisfiable" }
func (unsizedRefusal) IsRangeNotSatisfiable() {}

func checkUnsatisfied(fields []string, r storage.Range) error {
	switch len(fields) {
	case 0:
		return unsizedRefusal{}
	case 1:
		if m := unsatisfiedRange.FindStringSubmatch(fields[0]); m != nil {
			if total, err := strconv.ParseInt(m[1], 10, 64); err == nil && r.Start >= total {
				return Unsatisfiable(total)
			}
		}
	}
	return errors.New("invalid Content-Range for HTTP 416")
}

// CheckResponse takes ownership of the response body on failure.
func CheckResponse(res *http.Response, r storage.Range, size *uint64) error {
	fields := res.Header.Values("Content-Range")
	mediaType, _, _ := strings.Cut(res.Header.Get("Content-Type"), ";")
	var err error
	switch {
	case res.StatusCode == http.StatusOK:
		err = errors.New("server did not honor the byte range")
	case res.StatusCode == http.StatusForbidden:
		err = errtypes.PermissionDenied(res.Status)
	case res.StatusCode == http.StatusNotFound:
		err = errtypes.NotFound(res.Status)
	case res.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		err = checkUnsatisfied(fields, r)
	case res.StatusCode != http.StatusPartialContent:
		err = errors.New(res.Status)
	case strings.EqualFold(strings.TrimSpace(mediaType), "multipart/byteranges"):
		err = errors.New("unexpected multipart response to single byte range")
	case len(fields) != 1 || !matches(fields[0], r, size):
		err = errors.New("invalid Content-Range")
	case res.ContentLength < 0:
		res.Body = &exactBody{ReadCloser: res.Body, remaining: r.Length}
	case res.ContentLength != r.Length:
		err = errors.New("unexpected partial content length")
	}
	if err != nil {
		res.Body.Close()
	}
	return err
}

func matches(field string, r storage.Range, size *uint64) bool {
	m := contentRange.FindStringSubmatch(field)
	if m == nil {
		return false
	}
	start, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || start != r.Start {
		return false
	}
	end, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil || end != r.Start+r.Length-1 || size != nil && uint64(end) >= *size {
		return false
	}
	if m[3] == "*" {
		return true
	}
	total, err := strconv.ParseInt(m[3], 10, 64)
	return err == nil && total > end && (size == nil || uint64(total) == *size)
}

type exactBody struct {
	io.ReadCloser
	remaining int64
	err       error
}

func (b *exactBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	n, err := b.ReadCloser.Read(p[:min(int64(len(p)), b.remaining)])
	b.remaining -= int64(n)
	if b.remaining > 0 {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		b.err = err
		return n, err
	}

	// CopyN ignores errors returned with the last byte. Release it only after EOF.
	if err == nil {
		var extra [1]byte
		if _, err = io.ReadFull(b.ReadCloser, extra[:]); err == nil {
			err = errors.New("partial content exceeds requested length")
		}
	}
	b.err = err
	if err != io.EOF {
		return n - 1, err
	}
	return n, io.EOF
}
