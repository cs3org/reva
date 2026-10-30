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

package spacesregistry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpcv1beta1 "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typesv1beta1 "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	cachereg "github.com/cs3org/reva/v3/pkg/share/cache/registry"

	"github.com/cs3org/reva/v3/pkg/admin"
	"github.com/cs3org/reva/v3/pkg/admin/adminpb"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/invoke"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/plugin"
	"github.com/cs3org/reva/v3/pkg/projects"
	"github.com/cs3org/reva/v3/pkg/projects/manager/registry"
	"github.com/cs3org/reva/v3/pkg/rgrpc"
	"github.com/cs3org/reva/v3/pkg/rgrpc/status"
	revaservice "github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/share/cache"
	"github.com/cs3org/reva/v3/pkg/spaces"
	"github.com/cs3org/reva/v3/pkg/stats"
	"github.com/cs3org/reva/v3/pkg/storage/utils/templates"
	"github.com/cs3org/reva/v3/pkg/utils"
	"github.com/cs3org/reva/v3/pkg/utils/cfg"
	"github.com/rs/zerolog/log"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

func init() {
	rgrpc.Register("spacesregistry", New)
	plugin.RegisterNamespace("grpc.services.spacesregistry.drivers", func(name string, newFunc any) {
		var f registry.NewFunc
		utils.Cast(newFunc, &f)
		registry.Register(name, f)
	})
}

type config struct {
	Driver    string                    `mapstructure:"driver"`
	Drivers   map[string]map[string]any `mapstructure:"drivers"`
	UserSpace string                    `mapstructure:"user_space" validate:"required"`
	// Provide a list of public spaces, where we map
	// name:
	//  - path: <path>
	//  - description: <description>
	PublicSpaces             map[string]map[string]string `mapstructure:"public_spaces"`
	ResourceInfoCacheDrivers map[string]map[string]any    `mapstructure:"resource_info_caches"`
	ResourceInfoCacheDriver  string                       `mapstructure:"resource_info_cache_type"`
	ResourceInfoCacheTTL     int                          `mapstructure:"resource_info_cache_ttl"`
	TimeoutSkipSpaces        int                          `mapstructure:"space_resolution_timeout" docs:"nil;Timeout to resolve a space with stat: if it does not respond within the given time (defaults to 3 secs), it is skipped"`
}

func (c *config) ApplyDefaults() {
	if c.UserSpace == "" {
		c.UserSpace = "/home"
	}
}

type service struct {
	*invoke.Set
	c                    *config
	projects             projects.Catalogue
	resourceInfoCache    cache.ResourceInfoCache
	resourceInfoCacheTTL time.Duration
	timeoutSkipSpaces    time.Duration
}

func New(ctx context.Context, m map[string]any) (rgrpc.Service, error) {
	var c config
	if err := cfg.Decode(m, &c); err != nil {
		return nil, err
	}
	s, err := getSpacesDriver(ctx, c.Driver, c.Drivers)
	if err != nil {
		return nil, err
	}

	svc := service{
		Set:      invoke.NewSet(),
		c:        &c,
		projects: s,
	}
	if _, ok := s.(stats.Reporter); ok {
		svc.Set = stats.NewInvokeSet(&svc)
	}

	ricache, err := getCacheManager(&c)
	if err == nil {
		svc.resourceInfoCache = ricache
		svc.resourceInfoCacheTTL = time.Second * time.Duration(c.ResourceInfoCacheTTL)
	}

	// set default timeout to decorate spaces (usually quota + stat call on the underlying storage).
	svc.timeoutSkipSpaces = time.Second * time.Duration(c.TimeoutSkipSpaces)
	if svc.timeoutSkipSpaces == 0 {
		svc.timeoutSkipSpaces = time.Second * time.Duration(3) // 3 seconds.
	}

	return &svc, nil
}

func getCacheManager(c *config) (cache.ResourceInfoCache, error) {
	factory, err := cachereg.GetCacheFunc[cache.ResourceInfoCache]("memory")
	if err != nil {
		return nil, err
	}
	return factory(c.ResourceInfoCacheDrivers[c.ResourceInfoCacheDriver])
}

func getSpacesDriver(ctx context.Context, driver string, cfg map[string]map[string]any) (projects.Catalogue, error) {
	if f, ok := registry.NewFuncs[driver]; ok {
		return f(ctx, cfg[driver])
	}
	return nil, errtypes.NotFound("driver not found: " + driver)
}

func (s *service) CreateStorageSpace(ctx context.Context, req *provider.CreateStorageSpaceRequest) (*provider.CreateStorageSpaceResponse, error) {
	// The creation of a space requires a provisioning and approval workflow, which for now is implemented externally
	return nil, errors.New("not supportedd")
}

func (s *service) ListStorageSpaces(ctx context.Context, req *provider.ListStorageSpacesRequest) (*provider.ListStorageSpacesResponse, error) {
	user := appctx.ContextMustGetUser(ctx)

	sp := []*provider.StorageSpace{}
	incomplete := false
	if id, byId := isFilterByID(req.Filters); byId {
		found, foundIncomplete, err := s.spaceByID(ctx, user, req.Filters, id)
		if err != nil {
			return &provider.ListStorageSpacesResponse{Status: status.NewStatusFromErrType(ctx, "error listing storage spaces", err)}, nil
		}
		sp, incomplete = found, foundIncomplete
	} else {
		var types []spaces.SpaceType
		for _, f := range req.Filters {
			if f.Type == provider.ListStorageSpacesRequest_Filter_TYPE_SPACE_TYPE {
				types = append(types, spaces.SpaceType(f.GetSpaceType()))
			}
		}
		if len(types) == 0 {
			types = []spaces.SpaceType{spaces.SpaceTypeHome, spaces.SpaceTypeProject, spaces.SpaceTypePublic}
		}

		for _, spaceType := range types {
			found, foundIncomplete, err := s.listSpacesByType(ctx, req.Filters, user, spaceType)
			sp = append(sp, found...)
			incomplete = incomplete || foundIncomplete
			if err != nil {
				return &provider.ListStorageSpacesResponse{Status: status.NewStatusFromErrType(ctx, "error listing storage spaces", err), StorageSpaces: sp}, nil
			}
		}
	}
	res := &provider.ListStorageSpacesResponse{Status: status.NewOK(ctx), StorageSpaces: sp}
	if incomplete {
		res.Opaque = &typesv1beta1.Opaque{Map: map[string]*typesv1beta1.OpaqueEntry{
			spaces.OpaqueIncomplete: {Decoder: "plain", Value: []byte("true")},
		}}
	}
	return res, nil
}

// spaceByID returns the space with the given ID, or no space. The ID holds the
// path of the space root, so only the home, the public space or the project at
// that path is looked up: a failed stat is not cached, so it would run again.
func (s *service) spaceByID(ctx context.Context, user *userpb.User, filters []*provider.ListStorageSpacesRequest_Filter, id string) ([]*provider.StorageSpace, bool, error) {
	var root string
	if _, p, ok := spaces.DecodeStorageSpaceIDToPath(id); ok {
		root = p
	} else if p, err := spaces.DecodeSpaceID(id); err == nil {
		root = p
	}

	if root == templates.WithUser(user, s.c.UserSpace) {
		home, err := s.userSpace(ctx, user)
		if err != nil || home == nil || home.Id.OpaqueId != id {
			return nil, false, err
		}
		return []*provider.StorageSpace{home}, false, nil
	}

	public, err := s.getPublicSpaceAt(ctx, root)
	if err != nil {
		return nil, false, err
	}
	if public != nil && public.Id.OpaqueId == id {
		return []*provider.StorageSpace{public}, false, nil
	}

	// The catalogue matches the ID itself, with or without the storage ID.
	return s.listProjects(ctx, filters)
}

// listSpacesByType lists the spaces of the given type that the user can see.
// incomplete is true when some spaces are left out, because their storage did not answer in time.
func (s *service) listSpacesByType(ctx context.Context, filters []*provider.ListStorageSpacesRequest_Filter, user *userpb.User, spaceType spaces.SpaceType) ([]*provider.StorageSpace, bool, error) {
	switch spaceType {
	case spaces.SpaceTypeHome:
		home, err := s.userSpace(ctx, user)
		if err != nil || home == nil {
			return nil, false, err
		}
		return []*provider.StorageSpace{home}, false, nil
	case spaces.SpaceTypeProject:
		sp, incomplete, err := s.listProjects(ctx, filters)
		if err != nil {
			return nil, false, err
		}

		// For now, we also return public spaces when you query for projects
		// as the front-end will filter these
		publicSpaces, publicIncomplete, err := s.getAllPublicSpaces(ctx)
		if err != nil {
			log.Error().Err(err).Msgf("Failed to get public spaces in call to listSpacesByType with type project")
			return sp, incomplete, err
		}
		return append(sp, publicSpaces...), incomplete || publicIncomplete, nil
	case spaces.SpaceTypePublic:
		return s.getAllPublicSpaces(ctx)
	}
	return nil, false, nil
}

// listProjects returns the active projects that match the filters and that the user can see.
func (s *service) listProjects(ctx context.Context, filters []*provider.ListStorageSpacesRequest_Filter) ([]*provider.StorageSpace, bool, error) {
	resp, err := s.projects.ListStorageSpaces(ctx, &provider.ListStorageSpacesRequest{
		Filters: filters,
	}, projects.ProjectStatusActive)
	if err != nil {
		return nil, false, err
	}
	if resp.Status.Code != rpcv1beta1.Code_CODE_OK {
		return nil, false, fmt.Errorf("%s: %s", resp.Status.Code.String(), resp.Status.Message)
	}
	sp, incomplete := s.decorateProjects(ctx, resp.StorageSpaces)
	return sp, incomplete, nil
}

// decorateProjects adds quota and mtime to each project.
// If it fails to decorate a project, it is skipped.
// incomplete is true when a project is skipped because its storage did not answer in time.
func (s *service) decorateProjects(ctx context.Context, projects []*provider.StorageSpace) (filtered []*provider.StorageSpace, incomplete bool) {
	log := appctx.GetLogger(ctx)
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for _, proj := range projects {
		wg.Add(1)
		go func(proj *provider.StorageSpace) {
			defer wg.Done()
			timeout, cancel := context.WithTimeout(ctx, s.timeoutSkipSpaces)
			defer cancel()
			log.Debug().Msgf("timeout %f", s.timeoutSkipSpaces.Seconds())
			if err := s.decorateProject(timeout, proj); err != nil {
				log.Warn().Err(err).Msgf("Failed to decorate project %s, skipping it", proj.Name)
				if timeout.Err() != nil {
					mu.Lock()
					incomplete = true
					mu.Unlock()
				}
				return
			}
			mu.Lock()
			filtered = append(filtered, proj)
			mu.Unlock()
		}(proj)
	}
	wg.Wait()
	return filtered, incomplete
}

// projectQuota returns the quota of the project at path, as seen by its owner.
func (s *service) projectQuota(ctx context.Context, owner, path string) (*provider.GetQuotaResponse, error) {
	gw, err := revaservice.Gateway(ctx)
	if err != nil {
		return nil, err
	}

	ownerCtx := ctx
	if owner != "" && owner != "root" {
		// To get the quota for a project, we cannot do the request
		// on behalf of the current logged user, because the project
		// is owned by an other account, in general different from the
		// logged in user.
		// We need then to impersonate the owner and ask the quota
		// on behalf of him.

		// This is no longer necessary for the new project quota nodes,
		// but we need to keep it here until we migrate all of the old
		// project quota nodes
		// See CERNBOX-3995
		adm, err := revaservice.Admin(ctx)
		if err != nil {
			return nil, err
		}
		actx, err := admin.AsService(ctx, "spacesregistry")
		if err != nil {
			return nil, err
		}
		res, err := adm.Impersonate(actx, &adminpb.ImpersonateRequest{User: owner, Reason: "project quota"})
		if err != nil {
			return nil, err
		}

		// Replace the outgoing metadata, so only the owner's token is sent,
		// but keep the deadline of ctx.
		ownerCtx = appctx.ContextSetToken(ctx, res.Token)
		ownerCtx = metadata.NewOutgoingContext(ownerCtx, metadata.Pairs(appctx.TokenHeader, res.Token))
	}

	return gw.GetQuota(ownerCtx, &gateway.GetQuotaRequest{
		Ref: &provider.Reference{
			Path: path,
		},
	})
}

func (s *service) decorateProject(ctx context.Context, proj *provider.StorageSpace) error {
	log := appctx.GetLogger(ctx)
	// Add quota

	gw, err := revaservice.Gateway(ctx)
	if err != nil {
		return err
	}

	log.Debug().Msgf("Fetching quota for project %s", proj.Name)
	quota, err := s.projectQuota(ctx, proj.GetOwner().GetId().GetOpaqueId(), proj.RootInfo.Path)
	if err != nil {
		log.Err(err).Msgf("Failed to fetch quota for project %s", proj.Name)
		return err
	}
	proj.Quota = &provider.Quota{
		QuotaMaxBytes:  quota.TotalBytes,
		RemainingBytes: quota.TotalBytes - quota.UsedBytes,
	}

	// Add mtime of space
	var resourceInfo *provider.ResourceInfo
	if res, err := s.resourceInfoCache.Get(proj.RootInfo.Path); err == nil && res != nil {
		resourceInfo = res
	} else {
		statRes, err := gw.Stat(ctx, &provider.StatRequest{
			Ref: &provider.Reference{
				Path: proj.RootInfo.Path,
			},
			FieldMask: &fieldmaskpb.FieldMask{Paths: []string{"mtime", "etag"}},
		})
		if err != nil || statRes.Status == nil || statRes.Status.Code != rpcv1beta1.Code_CODE_OK {
			return fmt.Errorf("failed to stat path %s for project %s", proj.RootInfo.Path, proj.Name)
		}
		resourceInfo = statRes.Info
		s.resourceInfoCache.SetWithExpire(proj.RootInfo.Path, resourceInfo, s.resourceInfoCacheTTL)
	}

	proj.Mtime = resourceInfo.Mtime
	proj.Root = resourceInfo.Id
	// the graph drive root needs id and eTag, expose them via RootInfo
	proj.RootInfo.Id = resourceInfo.Id
	proj.RootInfo.Etag = resourceInfo.Etag
	return nil
}

func (s *service) userSpace(ctx context.Context, user *userpb.User) (*provider.StorageSpace, error) {
	if user.Id.Type == userpb.UserType_USER_TYPE_FEDERATED || user.Id.Type == userpb.UserType_USER_TYPE_LIGHTWEIGHT {
		return nil, nil // lightweight and federated accounts are not eligible for a user space
	}

	gw, err := revaservice.Gateway(ctx)
	if err != nil {
		return nil, err
	}

	home := templates.WithUser(user, s.c.UserSpace) // TODO: we can use gw.GetHome() call
	stat, err := gw.Stat(ctx, &provider.StatRequest{
		Ref: &provider.Reference{
			Path: home,
		},
	})
	if err != nil {
		return nil, err
	}
	if stat.Status.Code != rpcv1beta1.Code_CODE_OK {
		return nil, fmt.Errorf("failed to stat %s: got status %s with message: %s", home, stat.Status.GetCode().String(), stat.Status.GetMessage())
	}

	quota, err := gw.GetQuota(ctx, &gateway.GetQuotaRequest{
		Ref: &provider.Reference{
			Path: home,
		},
	})
	if err != nil {
		return nil, err
	}

	if stat.Info == nil || stat.Info.Id == nil || stat.Info.Id.StorageId == "" {
		return nil, errors.New("received an invalid storageID")
	}

	return &provider.StorageSpace{
		Id: &provider.StorageSpaceId{
			OpaqueId: spaces.EncodeStorageSpaceID(stat.Info.Id.StorageId, stat.Info.Id.SpaceId),
		},
		Owner:     user,
		Name:      user.Username,
		SpaceType: spaces.SpaceTypeHome.AsString(),
		RootInfo: &provider.ResourceInfo{
			Id:            stat.Info.Id,
			Name:          stat.Info.Name,
			Type:          provider.ResourceType_RESOURCE_TYPE_CONTAINER,
			PermissionSet: permissions.NewManagerRole().CS3ResourcePermissions(),
			Path:          home,
			Mtime:         stat.Info.Mtime,
			Etag:          stat.Info.Etag,
		},
		Quota: &provider.Quota{
			QuotaMaxBytes:  quota.TotalBytes,
			RemainingBytes: quota.TotalBytes - quota.UsedBytes,
		},
		Roles: []*provider.SpaceRole{
			{
				RoleName:      "owner",
				PermissionSet: permissions.NewManagerRole().CS3ResourcePermissions(),
				Recipients: []*provider.Grantee{
					{
						Type: provider.GranteeType_GRANTEE_TYPE_USER,
						Id: &provider.Grantee_UserId{
							UserId: user.Id,
						},
					},
				},
			},
		},
	}, nil
}

// getAllPublicSpaces returns the public spaces whose root can be stat'ed.
// incomplete is true when a public space is left out, because its storage did not answer in time.
func (s *service) getAllPublicSpaces(ctx context.Context) (publicSpaces []*provider.StorageSpace, incomplete bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeoutSkipSpaces)
	defer cancel()
	var (
		mu sync.Mutex
		g  errgroup.Group
	)
	publicSpaces = make([]*provider.StorageSpace, 0)
	for spaceName, content := range s.c.PublicSpaces {
		g.Go(func() error {
			space, err := s.publicSpace(ctx, spaceName, content)
			if err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			if space != nil {
				publicSpaces = append(publicSpaces, space)
			} else if ctx.Err() != nil {
				incomplete = true
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, false, err
	}
	return publicSpaces, incomplete, nil
}

// getPublicSpaceAt returns the public space at path, or nil when there is none
// or when its root cannot be stat'ed.
func (s *service) getPublicSpaceAt(ctx context.Context, path string) (*provider.StorageSpace, error) {
	for spaceName, content := range s.c.PublicSpaces {
		if content["path"] == path {
			return s.publicSpace(ctx, spaceName, content)
		}
	}
	return nil, nil
}

// publicSpace returns the public space with the given config, or nil when its
// root cannot be stat'ed.
func (s *service) publicSpace(ctx context.Context, spaceName string, content map[string]string) (*provider.StorageSpace, error) {
	log := appctx.GetLogger(ctx)

	gw, err := revaservice.Gateway(ctx)
	if err != nil {
		return nil, err
	}

	user, ok := appctx.ContextGetUser(ctx)
	if !ok {
		return nil, errtypes.UserRequired("Must have a user to list public spaces")
	}

	path, ok := content["path"]
	if !ok {
		log.Error().Msgf("No `path` found for public space %s, ignoring this space", spaceName)
		return nil, nil
	}

	var resourceInfo *provider.ResourceInfo
	if res, err := s.resourceInfoCache.Get(path); err == nil && res != nil {
		resourceInfo = res
	} else {
		statRes, err := gw.Stat(ctx, &provider.StatRequest{Ref: &provider.Reference{
			Path: path,
		}})
		if err != nil || statRes == nil || statRes.Status == nil || statRes.Status.Code != rpcv1beta1.Code_CODE_OK {
			log.Error().Err(err).Any("statRes", statRes).Msgf("Failed to stat path %s for public space %s, ignoring this space", path, spaceName)
		} else {
			resourceInfo = statRes.Info
			s.resourceInfoCache.SetWithExpire(path, resourceInfo, s.resourceInfoCacheTTL)
		}
	}

	if resourceInfo == nil {
		return nil, nil
	}

	spaceID := spaces.EncodeStorageSpaceID(resourceInfo.Id.StorageId, resourceInfo.Id.SpaceId)
	space := &provider.StorageSpace{
		SpaceType: spaces.SpaceTypePublic.AsString(),
		Root:      resourceInfo.Id,
		Id: &provider.StorageSpaceId{
			OpaqueId: spaceID,
		},
		RootInfo:        resourceInfo,
		Mtime:           resourceInfo.Mtime,
		Name:            spaceName,
		HasTrashedItems: false,
		Quota: &provider.Quota{
			// 1 Exabyte
			QuotaMaxBytes:  uint64(math.Pow10(18)),
			RemainingBytes: uint64(math.Pow10(18)) - resourceInfo.Size,
		},
		Roles: []*provider.SpaceRole{
			{
				RoleName:      "user",
				PermissionSet: resourceInfo.PermissionSet,
				Recipients: []*provider.Grantee{
					{
						Type: provider.GranteeType_GRANTEE_TYPE_USER,
						Id: &provider.Grantee_UserId{
							UserId: user.Id,
						},
					},
				},
			},
		},
	}

	if description, ok := content["description"]; ok {
		space.Description = description
	}
	if thumbnailPath, ok := content["thumbnail_path"]; ok {
		space.ThumbnailId = thumbnailPath
	}

	return space, nil
}

func (s *service) UpdateStorageSpace(ctx context.Context, req *provider.UpdateStorageSpaceRequest) (*provider.UpdateStorageSpaceResponse, error) {
	return s.projects.UpdateStorageSpace(ctx, req)
}

func (s *service) DeleteStorageSpace(ctx context.Context, req *provider.DeleteStorageSpaceRequest) (*provider.DeleteStorageSpaceResponse, error) {
	// As for the creation, the deletion of a space is implemented externally for now
	return nil, errors.New("not supported")
}

func isFilterByID(filters []*provider.ListStorageSpacesRequest_Filter) (string, bool) {
	for _, f := range filters {
		if f.Type == provider.ListStorageSpacesRequest_Filter_TYPE_ID {
			return f.Term.(*provider.ListStorageSpacesRequest_Filter_Id).Id.OpaqueId, true
		}
	}
	return "", false
}

func (s *service) Register(ss *grpc.Server) {
	provider.RegisterSpacesAPIServer(ss, s)
}

func (s *service) UnprotectedEndpoints() []string { return nil }

func (s *service) Close() error { return nil }
