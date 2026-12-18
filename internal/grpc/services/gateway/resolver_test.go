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

package gateway

import (
	"context"
	"errors"
	"sync"
	"testing"

	appregistry "github.com/cs3org/go-cs3apis/cs3/app/registry/v1beta1"
	authregistry "github.com/cs3org/go-cs3apis/cs3/auth/registry/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	collaboration "github.com/cs3org/go-cs3apis/cs3/sharing/collaboration/v1beta1"
	link "github.com/cs3org/go-cs3apis/cs3/sharing/link/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	storageregistry "github.com/cs3org/go-cs3apis/cs3/storage/registry/v1beta1"
	revaservice "github.com/cs3org/reva/v3/pkg/service"
)

// testResolver is a process-wide service.Clients whose peers are swappable, so
// tests can inject fakes. The gateway resolves its peers through the package
// level accessors (the global resolver), so tests install one resolver once and
// swap the clients it hands back per test.
type testResolver struct {
	revaservice.Clients
	mu       sync.Mutex
	registry storageregistry.RegistryAPIClient
	apps     appregistry.RegistryAPIClient
	shares   collaboration.CollaborationAPIClient
	links    link.LinkAPIClient
	users    userpb.UserAPIClient
	spaces   provider.SpacesAPIClient
	auths    authregistry.RegistryAPIClient
	gw       gateway.GatewayAPIClient
}

func (r *testResolver) AppRegistry(context.Context) (appregistry.RegistryAPIClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.apps, nil
}

func (r *testResolver) StorageRegistry(context.Context) (storageregistry.RegistryAPIClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registry, nil
}

func (r *testResolver) UserShareProvider(context.Context) (collaboration.CollaborationAPIClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.shares, nil
}

func (r *testResolver) PublicShareProvider(context.Context) (link.LinkAPIClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.links, nil
}

func (r *testResolver) UserProvider(context.Context) (userpb.UserAPIClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.users, nil
}

func (r *testResolver) Spaces(context.Context) (provider.SpacesAPIClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.spaces, nil
}

func (r *testResolver) AuthRegistry(context.Context) (authregistry.RegistryAPIClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.auths, nil
}

func (r *testResolver) Gateway(context.Context) (gateway.GatewayAPIClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Scope checks can ask for a gateway after another test installs this resolver.
	if r.gw == nil {
		return nil, errors.New("no gateway configured in test resolver")
	}
	return r.gw, nil
}

var (
	globalTestResolver     = &testResolver{}
	globalTestResolverOnce sync.Once
)

func stampAppPeers(t *testing.T, storage storageregistry.RegistryAPIClient, apps appregistry.RegistryAPIClient) {
	t.Helper()
	r := globalTestResolver
	globalTestResolverOnce.Do(func() { revaservice.SetGlobal(r) })
	r.mu.Lock()
	previousStorage, previousApps := r.registry, r.apps
	r.registry, r.apps = storage, apps
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		r.registry, r.apps = previousStorage, previousApps
		r.mu.Unlock()
	})
}

// stampGatewayPeers installs the swappable test resolver (once) and points it at
// the given peers, so a subsequent service.StorageRegistry(ctx) or
// service.UserShareProvider(ctx) returns them.
func stampGatewayPeers(reg storageregistry.RegistryAPIClient, shares collaboration.CollaborationAPIClient) {
	globalTestResolverOnce.Do(func() {
		revaservice.SetGlobal(globalTestResolver)
	})
	globalTestResolver.mu.Lock()
	globalTestResolver.registry = reg
	globalTestResolver.shares = shares
	globalTestResolver.mu.Unlock()
}

// stampPublicShareProvider points the test resolver at the given public share provider.
func stampPublicShareProvider(links link.LinkAPIClient) {
	globalTestResolverOnce.Do(func() {
		revaservice.SetGlobal(globalTestResolver)
	})
	globalTestResolver.mu.Lock()
	globalTestResolver.links = links
	globalTestResolver.mu.Unlock()
}

// stampUserProvider points the test resolver at the given user provider.
func stampUserProvider(users userpb.UserAPIClient) {
	globalTestResolverOnce.Do(func() {
		revaservice.SetGlobal(globalTestResolver)
	})
	globalTestResolver.mu.Lock()
	globalTestResolver.users = users
	globalTestResolver.mu.Unlock()
}

// stampSpaces points the test resolver at the given spaces registry.
func stampSpaces(spaces provider.SpacesAPIClient) {
	globalTestResolverOnce.Do(func() {
		revaservice.SetGlobal(globalTestResolver)
	})
	globalTestResolver.mu.Lock()
	globalTestResolver.spaces = spaces
	globalTestResolver.mu.Unlock()
}

// stampAuthPeers points the test resolver at the given auth registry, and at the
// gateway that an auth manager calls back.
func stampAuthPeers(auths authregistry.RegistryAPIClient, gw gateway.GatewayAPIClient) {
	globalTestResolverOnce.Do(func() {
		revaservice.SetGlobal(globalTestResolver)
	})
	globalTestResolver.mu.Lock()
	globalTestResolver.auths = auths
	globalTestResolver.gw = gw
	globalTestResolver.mu.Unlock()
}
