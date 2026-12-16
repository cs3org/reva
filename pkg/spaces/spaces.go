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

package spaces

type SpaceType string

const (
	SpaceTypeHome    SpaceType = "personal"
	SpaceTypeProject SpaceType = "project"
	SpaceTypePublic  SpaceType = "explorer"
)

func (t SpaceType) AsString() string { return string(t) }

// OpaqueIncomplete is the opaque key of a listing that leaves out some items,
// because their storage did not answer in time.
const OpaqueIncomplete = "incomplete"

// OpaqueBlocked is the opaque key of a NOT_FOUND stat response for a resource
// that exists in a blocked space.
const OpaqueBlocked = "blocked"
