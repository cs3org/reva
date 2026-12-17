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
	"net/http"
	"path"
	"strings"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/service"
)

// handleUnlock implements the UNLOCK method, see
// https://www.rfc-editor.org/rfc/rfc4918#section-9.11. The client names the
// lock token in the Lock-Token header, and the storage checks that the caller
// holds the lock.
func (s *svc) handleUnlock(w http.ResponseWriter, r *http.Request, ns string) {
	ctx := r.Context()
	log := appctx.GetLogger(ctx)

	client, err := service.Gateway(ctx)
	if err != nil {
		log.Error().Err(err).Msg("error getting grpc client")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	// a token is a URI in angle brackets, see
	// https://www.rfc-editor.org/rfc/rfc4918#section-10.6
	token := strings.Trim(strings.TrimSpace(r.Header.Get(HeaderLockToken)), "<>")
	if token == "" {
		log.Debug().Msg("UNLOCK without a Lock-Token header")
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	res, err := client.Unlock(ctx, &provider.UnlockRequest{
		Ref: &provider.Reference{Path: path.Join(ns, r.URL.Path)},
		Lock: &provider.Lock{
			LockId: token,
			Type:   provider.LockType_LOCK_TYPE_WRITE,
		},
	})
	if err != nil {
		log.Error().Err(err).Msg("error sending grpc unlock request")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if res.Status.Code != rpc.Code_CODE_OK {
		// a resource that is not locked, or that is locked with another token,
		// is a conflict, not a missing resource
		writeLockStatus(log, w, res.Status, http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
