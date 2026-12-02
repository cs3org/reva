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

package ocdav

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"google.golang.org/grpc/codes"
	gstatus "google.golang.org/grpc/status"
)

const (
	// lockTokenPrefix is the URI scheme of a WebDAV lock token, see
	// https://www.rfc-editor.org/rfc/rfc4918#section-6.4
	lockTokenPrefix = "opaquelocktoken:"

	// defaultLockTimeout is the lock lifetime when the client does not ask for
	// one. A finite default keeps the locks of crashed clients from piling up:
	// storages treat a lock without an expiration as one that never expires.
	defaultLockTimeout = time.Hour

	// maxLockInfoSize bounds the body a LOCK reads, see
	// https://www.rfc-editor.org/rfc/rfc4918#section-14.11
	maxLockInfoSize = 64 << 10
)

// lockInfoXML is the DAV:lockinfo body of a LOCK request.
type lockInfoXML struct {
	XMLName   xml.Name `xml:"DAV: lockinfo"`
	Lockscope struct {
		Exclusive *struct{} `xml:"DAV: exclusive"`
		Shared    *struct{} `xml:"DAV: shared"`
	} `xml:"DAV: lockscope"`
	Locktype struct {
		Write *struct{} `xml:"DAV: write"`
	} `xml:"DAV: locktype"`
}

// handleLock implements the LOCK method, see
// https://www.rfc-editor.org/rfc/rfc4918#section-9.10. It creates a lock on the
// resource and answers with its token, or refreshes the lock the If header
// names. Shared locks are not offered: the CS3 lock API holds one lock per
// resource, which is an exclusive lock.
//
// The lock covers the requested resource only: a lock on a collection does not
// extend to its members.
func (s *svc) handleLock(w http.ResponseWriter, r *http.Request, ns string) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	client, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxLockInfoSize))
	if err != nil {
		log.Debug().Err(err).Msg("error reading lockinfo")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	info := lockInfoXML{}
	hasLockinfo := len(strings.TrimSpace(string(body))) > 0
	if hasLockinfo {
		if err := xml.Unmarshal(body, &info); err != nil {
			log.Debug().Err(err).Msg("error parsing lockinfo")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if info.Lockscope.Shared != nil {
			log.Debug().Msg("shared lock requested")
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		if info.Lockscope.Exclusive == nil || info.Locktype.Write == nil {
			log.Debug().Msg("lockinfo does not request an exclusive write lock")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}

	refreshTokens := ifHeaderLockTokens(r.Header.Get(HeaderIf))
	if !hasLockinfo && len(refreshTokens) == 0 {
		log.Debug().Msg("LOCK without lockinfo and without an If header")
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	expiration, err := lockExpiration(r.Header.Get(HeaderTimeout))
	if err != nil {
		log.Debug().Err(err).Msg("error parsing the Timeout header")
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	ref := &provider.Reference{Path: path.Join(ns, r.URL.Path)}
	sRes, err := client.Stat(ctx, &provider.StatRequest{Ref: ref})
	if err != nil {
		log.Error().Err(err).Msg("error sending grpc stat request")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	switch sRes.Status.Code {
	case rpc.Code_CODE_OK:
	case rpc.Code_CODE_NOT_FOUND:
		w.WriteHeader(http.StatusNotFound)
		return
	default:
		HandleErrorStatus(log, w, sRes.Status)
		return
	}

	lock := &provider.Lock{
		Type:       provider.LockType_LOCK_TYPE_WRITE,
		Expiration: expiration,
	}
	held := sRes.Info.GetLock()
	if len(refreshTokens) > 0 && held == nil {
		// storages need not report the lock as part of the resource metadata
		if res, err := client.GetLock(ctx, &provider.GetLockRequest{Ref: ref}); err == nil && res.Status.Code == rpc.Code_CODE_OK {
			held = res.Lock
		}
	}
	switch {
	case slices.Contains(refreshTokens, held.GetLockId()):
		lock.LockId = held.GetLockId()
		res, err := client.RefreshLock(ctx, &provider.RefreshLockRequest{
			Ref:            ref,
			Lock:           lock,
			ExistingLockId: held.GetLockId(),
		})
		if err != nil {
			log.Error().Err(err).Msg("error sending grpc refresh lock request")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if res.Status.Code != rpc.Code_CODE_OK {
			writeLockStatus(log, w, res.Status, http.StatusPreconditionFailed)
			return
		}
	case len(refreshTokens) > 0:
		// the If header names tokens, so the request must not replace the lock
		// the resource holds with another one
		log.Debug().Strs("lockids", refreshTokens).Msg("If header does not match the lock of the resource")
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	default:
		lock.LockId = lockTokenPrefix + uuid.New().String()
		res, err := client.SetLock(ctx, &provider.SetLockRequest{Ref: ref, Lock: lock})
		if err != nil {
			log.Error().Err(err).Msg("error sending grpc set lock request")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if res.Status.Code != rpc.Code_CODE_OK {
			writeLockStatus(log, w, res.Status, http.StatusLocked)
			return
		}
	}

	// report the lock the storage holds, so the client sees the holder and the
	// time the lock was taken, not only what it asked for
	if res, err := client.GetLock(ctx, &provider.GetLockRequest{Ref: ref}); err == nil && res.Status.Code == rpc.Code_CODE_OK && res.Lock != nil {
		lock = res.Lock
	}

	w.Header().Set(HeaderLockToken, "<"+lock.GetLockId()+">")
	s.writeLockDiscovery(w, lock, lockHref(ctx, r), log)
}

// lockHref returns the path the client used, for the lockroot of the
// response. The router may have rewritten the path of the request.
func lockHref(ctx context.Context, r *http.Request) string {
	if p, ok := ctx.Value(ctxKeyIncomingURL).(string); ok && p != "" {
		return p
	}
	return r.URL.Path
}

// writeLockDiscovery answers with the lock rendered as the body of a LOCK
// response, see https://www.rfc-editor.org/rfc/rfc4918#section-9.10.1
func (s *svc) writeLockDiscovery(w http.ResponseWriter, lock *provider.Lock, href string, log *zerolog.Logger) {
	w.Header().Set(HeaderContentType, "application/xml; charset=\"utf-8\"")
	w.WriteHeader(http.StatusOK)
	body := `<?xml version="1.0" encoding="utf-8"?><d:prop xmlns:d="DAV:" xmlns:oc="` + _nsOwncloud + `"><d:lockdiscovery>` +
		s.activeLock(lock, href) + `</d:lockdiscovery></d:prop>`
	if _, err := w.Write([]byte(body)); err != nil {
		log.Err(err).Msg("error writing response")
	}
}

// writeLockStatus maps the status of a failed lock operation to the HTTP status
// a WebDAV client expects, see
// https://www.rfc-editor.org/rfc/rfc4918#section-9.10.1 and
// https://www.rfc-editor.org/rfc/rfc4918#section-9.11.1
func writeLockStatus(log *zerolog.Logger, w http.ResponseWriter, st *rpc.Status, conflictStatus int) {
	switch st.Code {
	case rpc.Code_CODE_FAILED_PRECONDITION, rpc.Code_CODE_ABORTED:
		w.WriteHeader(conflictStatus)
	case rpc.Code_CODE_NOT_FOUND:
		w.WriteHeader(http.StatusNotFound)
	case rpc.Code_CODE_PERMISSION_DENIED:
		w.WriteHeader(http.StatusForbidden)
	case rpc.Code_CODE_UNIMPLEMENTED:
		w.WriteHeader(http.StatusNotImplemented)
	case rpc.Code_CODE_INVALID_ARGUMENT:
		w.WriteHeader(http.StatusBadRequest)
	default:
		HandleErrorStatus(log, w, st)
	}
}

// lockExpiration returns the time a lock taken now expires, from a Timeout
// header such as "Infinite" or "Second-3600", see
// https://www.rfc-editor.org/rfc/rfc4918#section-10.7. A client may offer a list
// of values; the first one the server understands wins, and a header without
// one the server understands falls back to defaultLockTimeout.
func lockExpiration(header string) (*types.Timestamp, error) {
	for _, value := range strings.Split(header, ",") {
		value = strings.TrimSpace(value)
		switch {
		case value == "":
			continue
		case strings.EqualFold(value, "Infinite"):
			return nil, nil
		case strings.HasPrefix(strings.ToLower(value), "second-"):
			seconds, err := strconv.ParseUint(value[len("Second-"):], 10, 64)
			if err != nil {
				return nil, err
			}
			return &types.Timestamp{Seconds: uint64(time.Now().Unix()) + seconds}, nil
		}
	}
	return &types.Timestamp{Seconds: uint64(time.Now().Unix()) + uint64(defaultLockTimeout.Seconds())}, nil
}

// ifHeaderLockTokens returns the lock tokens the If header presents. A client
// can list several, see https://www.rfc-editor.org/rfc/rfc4918#section-10.4;
// the lock operations look for the one that belongs to the resource.
func ifHeaderLockTokens(header string) []string {
	var tokens []string
	for _, token := range ifHeaderTokens(header) {
		if strings.HasPrefix(token, lockTokenPrefix) {
			tokens = append(tokens, token)
		}
	}
	return tokens
}

// ifHeaderTokens returns the tokens the If header lists and does not negate. The
// full grammar of RFC 4918 section 10.4 is not needed here: a token is a URI
// between angle brackets, and the word Not negates the list that follows it.
func ifHeaderTokens(header string) []string {
	var tokens []string
	for {
		start := strings.Index(header, "<")
		if start < 0 {
			return tokens
		}
		rest := header[start+1:]
		end := strings.Index(rest, ">")
		if end < 0 {
			return tokens
		}
		if !strings.HasSuffix(strings.TrimSpace(header[:start]), "Not") {
			if token := strings.TrimSpace(rest[:end]); token != "" {
				tokens = append(tokens, token)
			}
		}
		header = rest[end+1:]
	}
}

// lockIsExpired tells whether a storage has to treat the lock as gone. Storages
// drop expired locks lazily, so a lock that is read back can be past its time.
func lockIsExpired(lock *provider.Lock) bool {
	if lock == nil || lock.Expiration == nil {
		return false
	}
	return lock.Expiration.Seconds <= uint64(time.Now().Unix())
}

// enforceLock writes 423 Locked and returns false when the resource holds a lock
// whose token the request does not present in its If header, see
// https://www.rfc-editor.org/rfc/rfc4918#section-7.1
//
// info is the metadata of the resource when the caller already has it; when it
// is nil the lock is read from the storage.
func (s *svc) enforceLock(ctx context.Context, client gateway.GatewayAPIClient, w http.ResponseWriter, r *http.Request, ref *provider.Reference, info *provider.ResourceInfo, log zerolog.Logger) bool {
	lock := info.GetLock()
	if lock == nil {
		res, err := client.GetLock(ctx, &provider.GetLockRequest{Ref: ref})
		switch {
		case err != nil:
			if gstatus.Code(err) == codes.Unimplemented {
				return true
			}
			// the provider could not be asked at all, so the state of the lock is
			// unknown; a write must not slip past a lock that may be held
			log.Error().Err(err).Msg("error reading the lock of the resource")
			w.WriteHeader(http.StatusServiceUnavailable)
			return false
		case res.Status.Code != rpc.Code_CODE_OK:
			// a storage that does not implement locking answers not found or
			// unimplemented, but a share provider reports the missing support of
			// the storage behind it as an internal error. A status other than ok is
			// therefore taken as "no lock": refusing the write would break every
			// upload through a share. The storage enforces its own locks.
			if res.Status.Code != rpc.Code_CODE_NOT_FOUND && res.Status.Code != rpc.Code_CODE_UNIMPLEMENTED {
				log.Warn().Str("status", res.Status.Code.String()).Msg("could not read the lock of the resource, not enforcing it")
			}
			return true
		}
		lock = res.Lock
	}
	if lockIsExpired(lock) {
		return true
	}
	for _, token := range ifHeaderTokens(r.Header.Get(HeaderIf)) {
		if token == lock.GetLockId() {
			return true
		}
	}
	log.Debug().Str("lockid", lock.GetLockId()).Msg("request does not present the lock token")
	w.WriteHeader(http.StatusLocked)
	return false
}
