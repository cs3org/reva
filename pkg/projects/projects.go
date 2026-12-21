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

package projects

import (
	"context"

	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
)

type ProjectStatus string

const (
	ProjectStatusCreating   ProjectStatus = "creating"
	ProjectStatusActive     ProjectStatus = "active"
	ProjectStatusBlocked    ProjectStatus = "blocked"
	ProjectStatusPreArchive ProjectStatus = "prearchive"
	ProjectStatusArchiving  ProjectStatus = "archiving"
	ProjectStatusArchived   ProjectStatus = "archived"
)

func (ps ProjectStatus) AsString() string { return string(ps) }

// Catalogue is the interface that stores the project spaces.
type Catalogue interface {
	CreateStorageSpace(ctx context.Context, req *provider.CreateStorageSpaceRequest) (*provider.CreateStorageSpaceResponse, error)
	ListStorageSpaces(ctx context.Context, req *provider.ListStorageSpacesRequest, status ProjectStatus) (*provider.ListStorageSpacesResponse, error)
	UpdateStorageSpace(ctx context.Context, req *provider.UpdateStorageSpaceRequest) (*provider.UpdateStorageSpaceResponse, error)
	DeleteStorageSpace(ctx context.Context, req *provider.DeleteStorageSpaceRequest) (*provider.DeleteStorageSpaceResponse, error)
}
