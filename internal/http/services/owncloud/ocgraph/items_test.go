package ocgraph

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	libregraph "github.com/owncloud/libre-graph-api-go"
)

func TestLastModifiedByFromMetadata(t *testing.T) {
	tests := []struct {
		name       string
		md         *provider.ArbitraryMetadata
		wantNil    bool
		wantID     string
		wantDispay string
	}{
		{name: "nil metadata", md: nil, wantNil: true},
		{name: "empty metadata", md: &provider.ArbitraryMetadata{}, wantNil: true},
		{
			name:    "no author recorded",
			md:      &provider.ArbitraryMetadata{Metadata: map[string]string{"other": "x"}},
			wantNil: true,
		},
		{
			name:   "username only",
			md:     &provider.ArbitraryMetadata{Metadata: map[string]string{lastModifiedByMetadataKey: "marie"}},
			wantID: "marie",
		},
		{
			name: "username and display name",
			md: &provider.ArbitraryMetadata{Metadata: map[string]string{
				lastModifiedByMetadataKey:                   "einstein",
				lastModifiedByMetadataKey + "-display-name": "Albert Einstein",
			}},
			wantID:     "einstein",
			wantDispay: "Albert Einstein",
		},
		{
			name: "opaque id wins over the username",
			md: &provider.ArbitraryMetadata{Metadata: map[string]string{
				lastModifiedByMetadataKey:                   "einstein",
				lastModifiedByMetadataKey + "-id":           "user-123",
				lastModifiedByMetadataKey + "-display-name": "Albert Einstein",
			}},
			wantID:     "user-123",
			wantDispay: "Albert Einstein",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := lastModifiedByFromMetadata(tt.md)
			if tt.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %+v", got)
				}
				return
			}
			if got == nil || got.User == nil {
				t.Fatalf("expected a user identity, got %+v", got)
			}
			if got.User.Id == nil || *got.User.Id != tt.wantID {
				t.Fatalf("id: got %v, want %q", got.User.Id, tt.wantID)
			}
			if got.User.DisplayName != tt.wantDispay {
				t.Fatalf("displayName: got %q, want %q", got.User.DisplayName, tt.wantDispay)
			}
		})
	}
}

// An encoded resource id (<storage>$<space>!<item>) must be usable as a CS3
// reference without any gateway lookup.
func TestReferenceForItemIDEncoded(t *testing.T) {
	s := &svc{}
	ref, status, err := s.referenceForItemID(context.Background(), nil, "projects$F5YHE33KMVRXI4Y=", "projects$F5YHE33KMVRXI4Y=!fileid-%2Fnote.txt")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != nil {
		t.Fatalf("unexpected status: %v", status)
	}
	if ref.ResourceId == nil {
		t.Fatal("expected a resource id reference")
	}
	if ref.ResourceId.StorageId != "projects" {
		t.Fatalf("storage id: got %q", ref.ResourceId.StorageId)
	}
	if ref.ResourceId.OpaqueId != "fileid-%2Fnote.txt" {
		t.Fatalf("opaque id: got %q", ref.ResourceId.OpaqueId)
	}
}

// A plain path item id must stay inside the drive it was requested under, even
// when it carries ".." segments.
func TestReferenceForItemIDStaysInDrive(t *testing.T) {
	s := &svc{c: &config{}}
	gw := &labelsGateway{spaces: []*provider.StorageSpace{newItemTestSpace()}}

	for _, id := range []string{"../other/note.txt", "../../etc/passwd", "a/../../b.txt"} {
		ref, status, err := s.referenceForItemID(context.Background(), gw, "projects$fav", id)
		if err != nil {
			t.Fatalf("%q: unexpected error: %v", id, err)
		}
		if status != nil {
			t.Fatalf("%q: unexpected status: %v", id, status)
		}
		if !strings.HasPrefix(ref.Path, "/projects/fav/") {
			t.Errorf("%q resolved outside the drive: %q", id, ref.Path)
		}
	}
}

func newItemTestSpace() *provider.StorageSpace {
	return &provider.StorageSpace{
		Id:       &provider.StorageSpaceId{OpaqueId: "projects$fav"},
		Name:     "fav",
		RootInfo: &provider.ResourceInfo{Path: "/projects/fav"},
	}
}

func serveGetDriveItem(t *testing.T, gw *labelsGateway, resourceID string) *httptest.ResponseRecorder {
	t.Helper()
	stampGateway(gw)
	s := &svc{c: &config{}}

	req := httptest.NewRequest(http.MethodGet, "/drives/projects$fav/items/"+resourceID, nil)
	req.SetPathValue("spaceID", "projects$fav")
	req.SetPathValue("resourceID", resourceID)
	rec := httptest.NewRecorder()
	s.getDriveItem(rec, req)
	return rec
}

// The item route returns the item metadata, including the last editor.
func TestGetDriveItemReportsLastModifiedBy(t *testing.T) {
	gw := &labelsGateway{
		spaces: []*provider.StorageSpace{newItemTestSpace()},
		statMetadata: map[string]map[string]string{
			"/projects/fav/note.txt": {lastModifiedByMetadataKey: "marie"},
		},
	}

	rec := serveGetDriveItem(t, gw, "note.txt")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}

	var item libregraph.DriveItem
	if err := json.Unmarshal(rec.Body.Bytes(), &item); err != nil {
		t.Fatal(err)
	}
	if item.LastModifiedBy == nil || item.LastModifiedBy.User == nil {
		t.Fatalf("lastModifiedBy is not set: %+v", item.LastModifiedBy)
	}
	if got := item.LastModifiedBy.User.GetId(); got != "marie" {
		t.Errorf("lastModifiedBy.user.id = %q, want %q", got, "marie")
	}
}

// A missing item must map to 404, not to a 500.
func TestGetDriveItemNotFound(t *testing.T) {
	gw := &labelsGateway{
		spaces:   []*provider.StorageSpace{newItemTestSpace()},
		statCode: rpc.Code_CODE_NOT_FOUND,
	}

	rec := serveGetDriveItem(t, gw, "missing.txt")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d, body %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}
}

// A ".." segment in a plain item id must not reach a sibling drive.
func TestGetDriveItemDoesNotEscapeDrive(t *testing.T) {
	gw := &labelsGateway{
		spaces: []*provider.StorageSpace{newItemTestSpace()},
		statMetadata: map[string]map[string]string{
			"/projects/other/note.txt":     {lastModifiedByMetadataKey: "mallory"},
			"/projects/fav/other/note.txt": {lastModifiedByMetadataKey: "marie"},
		},
	}

	rec := serveGetDriveItem(t, gw, "../other/note.txt")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}

	var item libregraph.DriveItem
	if err := json.Unmarshal(rec.Body.Bytes(), &item); err != nil {
		t.Fatal(err)
	}
	if item.LastModifiedBy == nil || item.LastModifiedBy.User == nil {
		t.Fatalf("lastModifiedBy is not set: %+v", item.LastModifiedBy)
	}
	if got := item.LastModifiedBy.User.GetId(); got != "marie" {
		t.Errorf("lastModifiedBy.user.id = %q, want %q (item outside the drive)", got, "marie")
	}
}

// Backend failures while resolving the drive must keep their cause instead of
// being reported as a bad request.
func TestGetDriveItemMapsSpaceLookupStatus(t *testing.T) {
	tests := []struct {
		name string
		code rpc.Code
		want int
	}{
		{name: "permission denied", code: rpc.Code_CODE_PERMISSION_DENIED, want: http.StatusForbidden},
		{name: "not found", code: rpc.Code_CODE_NOT_FOUND, want: http.StatusNotFound},
		{name: "unavailable", code: rpc.Code_CODE_UNAVAILABLE, want: http.StatusServiceUnavailable},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := serveGetDriveItem(t, &labelsGateway{spacesCode: tt.code}, "note.txt")
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d, body %s", rec.Code, tt.want, rec.Body.String())
			}
		})
	}
}
