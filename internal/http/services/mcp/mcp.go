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

// Package mcp serves the files of the authenticated user to AI clients over
// the Model Context Protocol.
package mcp

import (
	"cmp"
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/httpclient"
	"github.com/cs3org/reva/v3/pkg/rhttp/global"
	"github.com/cs3org/reva/v3/pkg/rhttp/router"
	"github.com/cs3org/reva/v3/pkg/rversion"
	"github.com/cs3org/reva/v3/pkg/utils/cfg"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func init() {
	global.Register("mcp", New)
}

// mount is where the service is served.
const mount = "/mcp"

type rateLimitConfig struct {
	CallsPerUserPerMin      int `mapstructure:"calls_per_user_per_min" docs:"120;Tool calls a minute, per user."`
	WriteCallsPerUserPerMin int `mapstructure:"write_calls_per_user_per_min" docs:"10;Calls a minute to the tools that change something, per user."`
	ReadConcurrencyPerUser  int `mapstructure:"read_concurrency_per_user" docs:"10;read_file calls in flight, per user."`
	ReadBytesPerUserPerMin  int `mapstructure:"read_bytes_per_user_per_min" docs:"20971520;Bytes read_file may return a minute, per user."`
}

type config struct {
	WebBaseURL     string          `mapstructure:"web_base_url" docs:";Base URL of the web UI, for the web_url of every entry, and for the URL of a public link when the gateway gives none."`
	WebURLTemplate string          `mapstructure:"web_url_template" docs:"{base}/files/spaces{path};The web_url of an entry; {base} is web_base_url, {path} the escaped path and {id} the escaped resource id."`
	MaxReadBytes   int64           `mapstructure:"max_read_bytes" docs:"1048576;Most bytes of text read_file returns in a call."`
	MaxImageBytes  int64           `mapstructure:"max_image_bytes" docs:"5242880;Largest image read_file returns."`
	MaxWriteBytes  int64           `mapstructure:"max_write_bytes" docs:"10485760;Largest content write_file accepts."`
	ListMaxEntries int             `mapstructure:"list_max_entries" docs:"500;Entries per page of a listing." validate:"gt=0"`
	DisabledTools  []string        `mapstructure:"disabled_tools" docs:"nil;Tools not offered, as a kill switch."`
	RateLimit      rateLimitConfig `mapstructure:"ratelimit"`
}

func (c *config) ApplyDefaults() {
	c.WebBaseURL = strings.TrimRight(c.WebBaseURL, "/")
	if c.WebURLTemplate == "" {
		c.WebURLTemplate = "{base}/files/spaces{path}"
	}
	if c.MaxReadBytes == 0 {
		c.MaxReadBytes = 1 << 20
	}
	if c.MaxImageBytes == 0 {
		c.MaxImageBytes = 5 << 20
	}
	if c.MaxWriteBytes == 0 {
		c.MaxWriteBytes = 10 << 20
	}
	if c.ListMaxEntries == 0 {
		c.ListMaxEntries = 500
	}
	if c.RateLimit.CallsPerUserPerMin == 0 {
		c.RateLimit.CallsPerUserPerMin = 120
	}
	if c.RateLimit.WriteCallsPerUserPerMin == 0 {
		c.RateLimit.WriteCallsPerUserPerMin = 10
	}
	if c.RateLimit.ReadConcurrencyPerUser == 0 {
		c.RateLimit.ReadConcurrencyPerUser = 10
	}
	if c.RateLimit.ReadBytesPerUserPerMin == 0 {
		c.RateLimit.ReadBytesPerUserPerMin = 20 << 20
	}
}

type svc struct {
	c       *config
	server  *sdk.Server
	tools   map[string]*toolInfo
	handler http.Handler
	limits  *limits
	client  *httpclient.Client
}

// New returns the MCP service.
func New(ctx context.Context, m map[string]any) (global.Service, error) {
	var c config
	if err := cfg.Decode(m, &c); err != nil {
		return nil, err
	}
	s, err := newService(&c)
	if err != nil {
		return nil, err
	}
	appctx.GetLogger(ctx).Info().Str("service", "mcp").Int("tools", len(s.tools)).Msg("mcp service initialised")
	return s, nil
}

func newService(c *config) (*svc, error) {
	l, err := newLimits(c.RateLimit)
	if err != nil {
		return nil, err
	}
	s := &svc{
		c:      c,
		limits: l,
		client: httpclient.New(httpclient.Timeout(5 * time.Minute)),
	}
	s.server = sdk.NewServer(&sdk.Implementation{Name: "cernbox", Title: "CERNBox", Version: cmp.Or(rversion.Version, "dev")}, &sdk.ServerOptions{
		Instructions: instructions,
		Capabilities: &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}},
	})
	s.registerTools()

	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s.server }, &sdk.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		PropagateRequestCancellation: true,
		// Behind the ingress, requests reach revad from a proxy on the same
		// host with the public host name. The bearer token, which a browser
		// never sends on its own, already rules out DNS rebinding.
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        s.maxBodyBytes(),
	})
	s.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The client keeps the credential it sent and needs no reva token.
		w.Header().Del(appctx.TokenHeader)
		s.serveLimited(w, r, h)
	})
	return s, nil
}

// maxBodyBytes fits the largest write_file call: base64 content plus the
// JSON-RPC envelope. It is not sized for the worst JSON escaping of text
// (6 bytes for a control character), which would make every request body that
// is read into memory 6 times larger; such content goes as base64.
func (s *svc) maxBodyBytes() int64 {
	return s.c.MaxWriteBytes/3*4 + 1<<20
}

func (s *svc) Routes(r *router.Router) {
	r.Handle("", mount, s.handler)
}

func (s *svc) Close() error {
	s.limits.close()
	return nil
}

const instructions = `Tools for the user's CERNBox files. Paths are absolute CERNBox paths, such as /eos/user/j/jdoe/notes.txt or /eos/project/c/cernbox/docs; never relative.
Start with list_spaces to find the user's home and project spaces, then browse with list_folder. Entries carry a web_url: cite it so the user can open the file.`
