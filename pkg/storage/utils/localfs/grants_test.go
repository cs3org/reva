package localfs

import (
	"context"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	acl "github.com/cs3org/reva/v3/pkg/storage/fs/eos/acl"
)

func TestParseGrantee(t *testing.T) {
	tests := []struct {
		name       string
		grantee    string
		role       string
		wantOK     bool
		wantOpaque string
		wantIdp    string
		wantType   userpb.UserType
		wantGroup  bool
	}{
		{"user", acl.TypeUser + ":einstein:primary@https://idp.example.test", "editor", true, "einstein", "https://idp.example.test", userpb.UserType_USER_TYPE_PRIMARY, false},
		{"group", acl.TypeGroup + "::staff@https://idp.example.test", "reader", true, "staff", "https://idp.example.test", 0, true},
		{"favorite", "u:einstein@https://idp.example.test", "", false, "", "", 0, false},
		{"malformed", "u:einstein", "editor", false, "", "", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, ok := parseGrantee(tt.grantee, tt.role)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if tt.wantGroup {
				group := g.GetGroupId()
				if group == nil || group.OpaqueId != tt.wantOpaque || group.Idp != tt.wantIdp {
					t.Fatalf("group = %+v, want opaque=%q idp=%q", group, tt.wantOpaque, tt.wantIdp)
				}
				return
			}
			user := g.GetUserId()
			if user == nil || user.OpaqueId != tt.wantOpaque || user.Idp != tt.wantIdp || user.Type != tt.wantType {
				t.Fatalf("user = %+v, want opaque=%q idp=%q type=%v", user, tt.wantOpaque, tt.wantIdp, tt.wantType)
			}
		})
	}
}

func TestMoveSameFileKeepsVersions(t *testing.T) {
	fs := newTestFSOn(t, "id", "sqlite")

	writeDataFile(t, fs, "note.txt", "one")
	archiveRevision(t, fs, "note.txt")
	writeDataFile(t, fs, "note.txt", "two")

	before := listRevisions(t, fs, "/note.txt")
	if len(before) != 1 {
		t.Fatalf("want 1 revision before the move, got %d", len(before))
	}
	ref := &provider.Reference{Path: "/note.txt"}
	if err := fs.Move(context.Background(), ref, ref); err != nil {
		t.Fatalf("Move: %v", err)
	}
	after := listRevisions(t, fs, "/note.txt")
	if len(after) != len(before) {
		t.Fatalf("want %d revisions after the move, got %d", len(before), len(after))
	}
	for i := range before {
		if before[i].Key != after[i].Key {
			t.Fatalf("revision %d: want key %q, got %q", i, before[i].Key, after[i].Key)
		}
	}
}
