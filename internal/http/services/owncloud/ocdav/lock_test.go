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
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	mockgateway "github.com/cs3org/go-cs3apis/mocks/github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/mock"
	"google.golang.org/grpc"
)

const exclusiveLockInfo = `<?xml version="1.0" encoding="utf-8"?>
<d:lockinfo xmlns:d="DAV:">
  <d:lockscope><d:exclusive/></d:lockscope>
  <d:locktype><d:write/></d:locktype>
  <d:owner><d:href>https://example.org/users/user</d:href></d:owner>
</d:lockinfo>`

const sharedLockInfo = `<?xml version="1.0" encoding="utf-8"?>
<d:lockinfo xmlns:d="DAV:">
  <d:lockscope><d:shared/></d:lockscope>
  <d:locktype><d:write/></d:locktype>
</d:lockinfo>`

func lockRequest(method, target, body string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	return req.WithContext(req.Context())
}

func existingFileWithLock(lock *provider.Lock) *provider.StatResponse {
	return &provider.StatResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		Info: &provider.ResourceInfo{
			Path: "/file.txt",
			Type: provider.ResourceType_RESOURCE_TYPE_FILE,
			Lock: lock,
		},
	}
}

func TestLockCreatesLock(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)

	var stored *provider.Lock
	gw.EXPECT().Stat(mock.Anything, mock.Anything).Return(existingFileWithLock(nil), nil)
	gw.EXPECT().SetLock(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *provider.SetLockRequest, _ ...grpc.CallOption) (*provider.SetLockResponse, error) {
			stored = req.Lock
			return &provider.SetLockResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
		}).Once()
	gw.EXPECT().GetLock(mock.Anything, mock.Anything).RunAndReturn(
		func(context.Context, *provider.GetLockRequest, ...grpc.CallOption) (*provider.GetLockResponse, error) {
			return &provider.GetLockResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Lock: stored}, nil
		}).Once()

	w := httptest.NewRecorder()
	(&svc{}).handleLock(w, lockRequest("LOCK", "https://example.org/remote.php/dav/files/user/file.txt", exclusiveLockInfo), "/")

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if stored == nil {
		t.Fatal("expected a lock to be stored")
	}
	if !strings.HasPrefix(stored.LockId, lockTokenPrefix) {
		t.Fatalf("expected a %s token, got %q", lockTokenPrefix, stored.LockId)
	}
	if stored.Type != provider.LockType_LOCK_TYPE_WRITE {
		t.Fatalf("expected a write lock, got %v", stored.Type)
	}
	if stored.Expiration == nil {
		t.Fatal("expected the default timeout to be set on the lock")
	}
	if got, want := w.Header().Get(HeaderLockToken), "<"+stored.LockId+">"; got != want {
		t.Fatalf("unexpected Lock-Token header\nwant: %s\n got: %s", want, got)
	}
	if body := w.Body.String(); !strings.Contains(body, "<d:locktoken><d:href>"+stored.LockId+"</d:href></d:locktoken>") {
		t.Fatalf("response does not report the lock token: %s", body)
	}
}

func TestLockHonoursTimeoutHeader(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)

	var stored *provider.Lock
	gw.EXPECT().Stat(mock.Anything, mock.Anything).Return(existingFileWithLock(nil), nil)
	gw.EXPECT().SetLock(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *provider.SetLockRequest, _ ...grpc.CallOption) (*provider.SetLockResponse, error) {
			stored = req.Lock
			return &provider.SetLockResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
		}).Once()
	gw.EXPECT().GetLock(mock.Anything, mock.Anything).RunAndReturn(
		func(context.Context, *provider.GetLockRequest, ...grpc.CallOption) (*provider.GetLockResponse, error) {
			return &provider.GetLockResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Lock: stored}, nil
		}).Once()

	req := lockRequest("LOCK", "https://example.org/remote.php/dav/files/user/file.txt", exclusiveLockInfo)
	req.Header.Set(HeaderTimeout, "Second-600")
	w := httptest.NewRecorder()
	(&svc{}).handleLock(w, req, "/")

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	want := uint64(time.Now().Unix()) + 600
	if stored.Expiration == nil || stored.Expiration.Seconds < want-5 || stored.Expiration.Seconds > want+5 {
		t.Fatalf("expected the lock to expire in 600 seconds, got %v", stored.Expiration)
	}
}

func TestLockReportsConflict(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)

	gw.EXPECT().Stat(mock.Anything, mock.Anything).Return(existingFileWithLock(nil), nil)
	gw.EXPECT().SetLock(mock.Anything, mock.Anything).Return(
		&provider.SetLockResponse{Status: &rpc.Status{Code: rpc.Code_CODE_FAILED_PRECONDITION, Message: "file was locked"}}, nil).Once()

	w := httptest.NewRecorder()
	(&svc{}).handleLock(w, lockRequest("LOCK", "https://example.org/remote.php/dav/files/user/file.txt", exclusiveLockInfo), "/")

	if w.Code != http.StatusLocked {
		t.Fatalf("expected 423, got %d", w.Code)
	}
}

func TestLockRejectsSharedLocks(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)

	w := httptest.NewRecorder()
	(&svc{}).handleLock(w, lockRequest("LOCK", "https://example.org/remote.php/dav/files/user/file.txt", sharedLockInfo), "/")

	if w.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501, got %d", w.Code)
	}
}

func TestLockRejectsUnknownResource(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)

	gw.EXPECT().Stat(mock.Anything, mock.Anything).Return(
		&provider.StatResponse{Status: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}}, nil).Once()

	w := httptest.NewRecorder()
	(&svc{}).handleLock(w, lockRequest("LOCK", "https://example.org/remote.php/dav/files/user/file.txt", exclusiveLockInfo), "/")

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestLockReportsUnsupportedStorage(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)

	gw.EXPECT().Stat(mock.Anything, mock.Anything).Return(existingFileWithLock(nil), nil)
	gw.EXPECT().SetLock(mock.Anything, mock.Anything).Return(
		&provider.SetLockResponse{Status: &rpc.Status{Code: rpc.Code_CODE_UNIMPLEMENTED}}, nil).Once()

	w := httptest.NewRecorder()
	(&svc{}).handleLock(w, lockRequest("LOCK", "https://example.org/remote.php/dav/files/user/file.txt", exclusiveLockInfo), "/")

	if w.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501, got %d", w.Code)
	}
}

func TestLockRejectsMalformedLockinfo(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)

	w := httptest.NewRecorder()
	(&svc{}).handleLock(w, lockRequest("LOCK", "https://example.org/remote.php/dav/files/user/file.txt", "<not-a-lockinfo/>"), "/")

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestLockRefreshesWithIfHeader(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)

	held := &provider.Lock{LockId: lockTokenPrefix + "held", Type: provider.LockType_LOCK_TYPE_WRITE}
	gw.EXPECT().Stat(mock.Anything, mock.Anything).Return(existingFileWithLock(held), nil)
	gw.EXPECT().RefreshLock(mock.Anything, mock.MatchedBy(func(req *provider.RefreshLockRequest) bool {
		return req.ExistingLockId == held.LockId && req.Lock.GetLockId() == held.LockId
	})).Return(&provider.RefreshLockResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil).Once()
	gw.EXPECT().GetLock(mock.Anything, mock.Anything).Return(
		&provider.GetLockResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Lock: held}, nil).Once()

	req := lockRequest("LOCK", "https://example.org/remote.php/dav/files/user/file.txt", exclusiveLockInfo)
	req.Header.Set(HeaderIf, "(<"+held.LockId+">)")
	w := httptest.NewRecorder()
	(&svc{}).handleLock(w, req, "/")

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if got, want := w.Header().Get(HeaderLockToken), "<"+held.LockId+">"; got != want {
		t.Fatalf("unexpected Lock-Token header\nwant: %s\n got: %s", want, got)
	}
}

func TestLockRefreshesWithAlternativeIfHeader(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)

	held := &provider.Lock{LockId: lockTokenPrefix + "held", Type: provider.LockType_LOCK_TYPE_WRITE}
	gw.EXPECT().Stat(mock.Anything, mock.Anything).Return(existingFileWithLock(held), nil)
	gw.EXPECT().RefreshLock(mock.Anything, mock.MatchedBy(func(req *provider.RefreshLockRequest) bool {
		return req.ExistingLockId == held.LockId
	})).Return(&provider.RefreshLockResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil).Once()
	gw.EXPECT().GetLock(mock.Anything, mock.Anything).Return(
		&provider.GetLockResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Lock: held}, nil).Once()

	req := lockRequest("LOCK", "https://example.org/remote.php/dav/files/user/file.txt", exclusiveLockInfo)
	// separate lists of the If header are alternatives, so the second one matches
	req.Header.Set(HeaderIf, "(<"+lockTokenPrefix+"other>) (<"+held.LockId+">)")
	w := httptest.NewRecorder()
	(&svc{}).handleLock(w, req, "/")

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestLockRejectsForeignIfHeader(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)

	gw.EXPECT().Stat(mock.Anything, mock.Anything).Return(existingFileWithLock(nil), nil)
	gw.EXPECT().GetLock(mock.Anything, mock.Anything).Return(
		&provider.GetLockResponse{Status: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}}, nil).Once()

	req := lockRequest("LOCK", "https://example.org/remote.php/dav/files/user/file.txt", exclusiveLockInfo)
	req.Header.Set(HeaderIf, "(<"+lockTokenPrefix+"other>)")
	w := httptest.NewRecorder()
	(&svc{}).handleLock(w, req, "/")

	if w.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412, got %d", w.Code)
	}
}

func TestUnlockRemovesLock(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)

	gw.EXPECT().Unlock(mock.Anything, mock.MatchedBy(func(req *provider.UnlockRequest) bool {
		return req.Lock.GetLockId() == lockTokenPrefix+"held"
	})).Return(&provider.UnlockResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil).Once()

	req := lockRequest("UNLOCK", "https://example.org/remote.php/dav/files/user/file.txt", "")
	req.Header.Set(HeaderLockToken, "<"+lockTokenPrefix+"held>")
	w := httptest.NewRecorder()
	(&svc{}).handleUnlock(w, req, "/")

	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d", w.Code)
	}
}

func TestUnlockRequiresToken(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)

	w := httptest.NewRecorder()
	(&svc{}).handleUnlock(w, lockRequest("UNLOCK", "https://example.org/remote.php/dav/files/user/file.txt", ""), "/")

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestUnlockReportsConflict(t *testing.T) {
	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)

	gw.EXPECT().Unlock(mock.Anything, mock.Anything).Return(
		&provider.UnlockResponse{Status: &rpc.Status{Code: rpc.Code_CODE_FAILED_PRECONDITION}}, nil).Once()

	req := lockRequest("UNLOCK", "https://example.org/remote.php/dav/files/user/file.txt", "")
	req.Header.Set(HeaderLockToken, "<"+lockTokenPrefix+"other>")
	w := httptest.NewRecorder()
	(&svc{}).handleUnlock(w, req, "/")

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", w.Code)
	}
}

func TestEnforceLock(t *testing.T) {
	lock := &provider.Lock{
		LockId:     lockTokenPrefix + "held",
		Type:       provider.LockType_LOCK_TYPE_WRITE,
		Expiration: &types.Timestamp{Seconds: uint64(time.Now().Add(time.Hour).Unix())},
	}
	ref := &provider.Reference{Path: "/file.txt"}

	tests := []struct {
		name       string
		ifHeader   string
		lock       *provider.Lock
		lockStatus rpc.Code
		lockErr    error
		wantAllow  bool
		wantStatus int
	}{
		{name: "unlocked resource", lockStatus: rpc.Code_CODE_NOT_FOUND, wantAllow: true},
		{name: "storage without locks", lockStatus: rpc.Code_CODE_UNIMPLEMENTED, wantAllow: true},
		{name: "lock lookup fails", lockErr: errors.New("gateway unavailable"), wantStatus: http.StatusServiceUnavailable},
		// a share provider reports the missing lock support of the storage behind
		// it as an internal error, so a status is not a reason to refuse the write
		{name: "lock lookup fails with a status", lockStatus: rpc.Code_CODE_INTERNAL, wantAllow: true},
		{name: "locked, no If header", lockStatus: rpc.Code_CODE_OK, lock: lock},
		{name: "locked, foreign token", lockStatus: rpc.Code_CODE_OK, lock: lock, ifHeader: "(<" + lockTokenPrefix + "other>)"},
		{name: "locked, negated token", lockStatus: rpc.Code_CODE_OK, lock: lock, ifHeader: "(Not <" + lock.LockId + ">)"},
		{name: "locked, matching token", lockStatus: rpc.Code_CODE_OK, lock: lock, ifHeader: "(<" + lock.LockId + ">)", wantAllow: true},
		{
			name:       "expired lock",
			lockStatus: rpc.Code_CODE_OK,
			lock: &provider.Lock{
				LockId:     lockTokenPrefix + "old",
				Type:       provider.LockType_LOCK_TYPE_WRITE,
				Expiration: &types.Timestamp{Seconds: uint64(time.Now().Add(-time.Minute).Unix())},
			},
			wantAllow: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := mockgateway.NewMockGatewayAPIClient(t)
			gw.EXPECT().GetLock(mock.Anything, mock.Anything).Return(
				&provider.GetLockResponse{Status: &rpc.Status{Code: tt.lockStatus}, Lock: tt.lock}, tt.lockErr).Once()

			req := lockRequest("PUT", "https://example.org/remote.php/dav/files/user/file.txt", "")
			if tt.ifHeader != "" {
				req.Header.Set(HeaderIf, tt.ifHeader)
			}
			w := httptest.NewRecorder()
			allowed := (&svc{}).enforceLock(req.Context(), gw, w, req, ref, nil, zerolog.Nop())

			if allowed != tt.wantAllow {
				t.Fatalf("expected allowed=%v, got %v", tt.wantAllow, allowed)
			}
			wantStatus := tt.wantStatus
			if wantStatus == 0 {
				wantStatus = http.StatusLocked
			}
			if !tt.wantAllow && w.Code != wantStatus {
				t.Fatalf("expected %d, got %d", wantStatus, w.Code)
			}
		})
	}
}

func TestIfHeaderTokens(t *testing.T) {
	tests := []struct {
		header string
		want   []string
	}{
		{header: "", want: nil},
		{header: "(<opaquelocktoken:a>)", want: []string{"opaquelocktoken:a"}},
		{header: "<https://example.org/file.txt> (<opaquelocktoken:a>)", want: []string{"https://example.org/file.txt", "opaquelocktoken:a"}},
		{header: "(Not <opaquelocktoken:a>) (<opaquelocktoken:b>)", want: []string{"opaquelocktoken:b"}},
		{header: "(<opaquelocktoken:a> <opaquelocktoken:b>)", want: []string{"opaquelocktoken:a", "opaquelocktoken:b"}},
	}

	for _, tt := range tests {
		if got := ifHeaderTokens(tt.header); !slices.Equal(got, tt.want) {
			t.Fatalf("ifHeaderTokens(%q)\nwant: %v\n got: %v", tt.header, tt.want, got)
		}
	}
}

func TestLockExpiration(t *testing.T) {
	now := uint64(time.Now().Unix())

	tests := []struct {
		header  string
		want    uint64
		wantNil bool
		wantErr bool
	}{
		{header: "", want: now + uint64(defaultLockTimeout.Seconds())},
		{header: "Second-300", want: now + 300},
		{header: "Infinite", wantNil: true},
		{header: "Second-3600, Infinite", want: now + 3600},
		{header: "Second-nonsense", wantErr: true},
	}

	for _, tt := range tests {
		got, err := lockExpiration(tt.header)
		switch {
		case tt.wantErr:
			if err == nil {
				t.Fatalf("lockExpiration(%q) expected an error", tt.header)
			}
		case tt.wantNil:
			if err != nil || got != nil {
				t.Fatalf("lockExpiration(%q) expected no expiration, got %v (err %v)", tt.header, got, err)
			}
		default:
			if err != nil {
				t.Fatalf("lockExpiration(%q) unexpected error: %v", tt.header, err)
			}
			if got.Seconds < tt.want-5 || got.Seconds > tt.want+5 {
				t.Fatalf("lockExpiration(%q) = %d, want about %d", tt.header, got.Seconds, tt.want)
			}
		}
	}
}
