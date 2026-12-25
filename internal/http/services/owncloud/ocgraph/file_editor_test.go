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

package ocgraph

import (
	"context"
	"testing"
	"time"

	link "github.com/cs3org/go-cs3apis/cs3/sharing/link/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/permissions"
	libregraph "github.com/owncloud/libre-graph-api-go"
)

func TestFileEditorRoleDefinition(t *testing.T) {
	got, ok := UnifiedRoleIDToDefinition(permissions.UnifiedRoleFileEditorID)
	if !ok || got.GetId() != permissions.UnifiedRoleFileEditorID {
		t.Fatalf("role is %q, want the File Editor", got.GetId())
	}
}

func TestFileEditLinkKeepsExpirationLimit(t *testing.T) {
	s := &svc{c: &config{PubRWLinkMaxExpiration: 3600, PubRWLinkDefaultExpiration: 3600}}
	stored := &link.PublicShare{Permissions: &link.PublicSharePermissions{Permissions: permissions.NewFileEditorRole().CS3ResourcePermissions()}}
	year := time.Now().AddDate(1, 0, 0)
	updates, err := s.getLinkUpdates(context.Background(), stored,
		&libregraph.Permission{ExpirationDateTime: *libregraph.NewNullableTime(&year)}, provider.ResourceType_RESOURCE_TYPE_FILE)
	if err != nil || len(updates) != 1 {
		t.Fatalf("updates %v, error %v", updates, err)
	}
	if got := updates[0].GetGrant().GetExpiration().GetSeconds(); got == 0 || got >= uint64(year.Unix()) {
		t.Fatalf("expiration %d isn't limited", got)
	}
}
