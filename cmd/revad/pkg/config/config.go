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

package config

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"

	"github.com/BurntSushi/toml"
	"github.com/creasty/defaults"
	"github.com/mitchellh/mapstructure"
	"github.com/pkg/errors"
)

// Config holds the reva configuration.
type Config struct {
	GRPC       *GRPC       `default:"{}" key:"grpc"       mapstructure:"-"`
	HTTP       *HTTP       `default:"{}" key:"http"       mapstructure:"-"`
	Serverless *Serverless `default:"{}" key:"serverless" mapstructure:"-"`
	Shared     *Shared     `default:"{}" key:"shared"     mapstructure:"shared"`
	Log        *Log        `default:"{}" key:"log"        mapstructure:"log"    template:"-"`
	Core       *Core       `default:"{}" key:"core"       mapstructure:"core"   template:"-"`
	Vars       Vars        `default:"{}" key:"vars"       mapstructure:"vars"   template:"-"`
}

// Log holds the configuration for the logger.
type Log struct {
	Output string `default:"stdout"  key:"output" mapstructure:"output"`
	Mode   string `default:"console" key:"mode"   mapstructure:"mode"`
	Level  string `default:"trace"   key:"level"  mapstructure:"level"`
	// Tail is how many recent log lines to keep in memory for `reva admin
	// logs`; 0 disables the buffer.
	Tail int `default:"2000" key:"tail" mapstructure:"tail"`
}

// Shared holds the shared configuration.
type Shared struct {
	// JWTSecret must be explicitly configured with a high-entropy value shared by
	// all Reva services in a deployment. There is intentionally no insecure default.
	JWTSecret             string   `key:"jwt_secret" mapstructure:"jwt_secret"`
	GatewaySVC            string   `default:"0.0.0.0:19000"                    key:"gatewaysvc"                         mapstructure:"gatewaysvc"`
	DataGateway           string   `default:"http://0.0.0.0:19001/datagateway" key:"datagateway"                        mapstructure:"datagateway"`
	SkipUserGroupsInToken bool     `key:"skip_user_groups_in_token"            mapstructure:"skip_user_groups_in_token"`
	BlockedUsers          []string `default:"[]"                               key:"blocked_users"                      mapstructure:"blocked_users"`
	Registry              Registry `default:"{}"                               key:"registry"                           mapstructure:"registry"`
	MTLS                  MTLS     `default:"{}"                               key:"mtls"                               mapstructure:"mtls"`
	// PublicURL is the web address that users open the deployment at, for
	// example https://cernbox.cern.ch. The gateway uses it to fill the url of
	// each public link it returns.
	PublicURL string `key:"public_url" mapstructure:"public_url"`
	Database  `mapstructure:",squash"`
}

// MTLS holds the certificate reva presents to its gRPC peers and the CA it trusts them by.
type MTLS struct {
	CertFile string `key:"certfile" mapstructure:"certfile"`
	KeyFile  string `key:"keyfile"  mapstructure:"keyfile"`
	CAFile   string `key:"cafile"   mapstructure:"cafile"`
	// ServerName is checked against peers' certificates instead of the dialed host.
	ServerName string `key:"server_name" mapstructure:"server_name"`
	// OutgoingMTLS makes outgoing gRPC calls use TLS with the certificate.
	OutgoingMTLS bool `key:"outgoing_mtls" mapstructure:"outgoing_mtls"`
}

// Registry holds the process-level service registry configuration. It selects
// the discovery backend ("memory" default, or a shared backend such as "nats")
// and the heartbeat/liveness thresholds.
type Registry struct {
	// Driver selects the registry backend. Defaults to "memory" (in-process,
	// zero external dependency).
	Driver string `default:"memory" key:"driver" mapstructure:"driver"`
	// Drivers holds per-driver configuration, keyed by driver name. The block
	// for the active Driver is passed to its constructor.
	Drivers map[string]map[string]any `key:"drivers" mapstructure:"drivers"`
	// Selector picks among a service's nodes: "local" (default), "first",
	// "random" or "roundrobin".
	Selector string `default:"local" key:"selector" mapstructure:"selector"`

	// Heartbeat / liveness thresholds. Defaults shown.
	HeartbeatInterval string `default:"5s"  key:"heartbeat_interval" mapstructure:"heartbeat_interval"`
	DegradedAfter     string `default:"15s" key:"degraded_after"     mapstructure:"degraded_after"`
	OfflineAfter      string `default:"30s" key:"offline_after"      mapstructure:"offline_after"`
	ReapAfter         string `default:"5m"  key:"reap_after"         mapstructure:"reap_after"`
}

type Database struct {
	Engine     string `mapstructure:"db_engine"` // mysql | sqlite | postgres
	DBUsername string `mapstructure:"db_username"`
	DBPassword string `mapstructure:"db_password"`
	DBHost     string `mapstructure:"db_host"`
	DBPort     int    `mapstructure:"db_port"`
	DBName     string `mapstructure:"db_name"`
}

// Core holds the core configuration.
type Core struct {
	MaxCPUs            string `key:"max_cpus"             mapstructure:"max_cpus"`
	ConfigDumpFile     string `key:"config_dump_file"     mapstructure:"config_dump_file"`
	TracingEnabled     bool   `default:"true"             key:"tracing_enabled"               mapstructure:"tracing_enabled"`
	TracingEndpoint    string `                           key:"tracing_endpoint"              mapstructure:"tracing_endpoint"`
	TracingCollector   string `key:"tracing_collector"    mapstructure:"tracing_collector"`
	TracingServiceName string `key:"tracing_service_name" mapstructure:"tracing_service_name"`
}

// Vars holds the a set of configuration paramenters that
// can be references by other parts of the configuration.
type Vars map[string]any

// Lookuper is the interface for getting the value
// associated with a given key.
type Lookuper interface {
	// Lookup get the value associated to thye given key.
	// It returns ErrKeyNotFound if the key does not exists.
	Lookup(key string) (any, error)
}

func (c *Config) init() {
	if c.Core.ConfigDumpFile == "" {
		c.Core.ConfigDumpFile = filepath.Join(os.TempDir(), "reva-dump.toml")
	}
}

// Load loads the configuration from the reader.
func Load(r io.Reader) (*Config, error) {
	var c Config
	if err := defaults.Set(&c); err != nil {
		return nil, err
	}
	c.init()
	var raw map[string]any
	if _, err := toml.NewDecoder(r).Decode(&raw); err != nil {
		return nil, errors.Wrap(err, "config: error decoding toml data")
	}
	if err := c.parse(raw); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) parse(raw map[string]any) error {
	if err := c.parseGRPC(raw); err != nil {
		return err
	}
	if err := c.parseHTTP(raw); err != nil {
		return err
	}
	if err := c.parseServerless(raw); err != nil {
		return err
	}
	if err := mapstructure.Decode(raw, c); err != nil {
		return err
	}
	return nil
}

// ApplyTemplates applies the templates defined in the configuration,
// replacing the template string with the value pointed by the given key.
func (c *Config) ApplyTemplates(l Lookuper) error {
	return applyTemplateByType(l, nil, reflect.ValueOf(c))
}

// Dump returns the configuration as a map.
func (c *Config) Dump() map[string]any {
	v := dumpByType(reflect.ValueOf(c))
	dump, ok := v.(map[string]any)
	if !ok {
		panic(fmt.Sprintf("dump should be a map: got %T", dump))
	}
	return dump
}

// Lookup gets the value associated to the given key in the config.
// The key is in the form <subkey1>.<subkey2>[<index>], allowing accessing
// recursively the config on subfields, in case of maps or structs or
// types implementing the Getter interface, or elements in a list by the
// given index.
func (c *Config) Lookup(key string) (any, error) {
	// check thet key is valid, meaning it starts with one of
	// the fields of the config struct
	if !c.isValidKey(key) {
		return nil, nil
	}
	val, err := lookupByType(key, reflect.ValueOf(c))
	if err != nil {
		return nil, errors.Wrapf(err, "lookup: error on key '%s'", key)
	}
	return val, nil
}

func (c *Config) isValidKey(key string) bool {
	cmd, _, err := parseNext(key)
	if err != nil {
		return false
	}
	f, ok := cmd.(FieldByKey)
	if !ok {
		return false
	}
	k := f.Key
	e := reflect.TypeFor[Config]()
	for i := 0; i < e.NumField(); i++ {
		f := e.Field(i)
		prefix := f.Tag.Get("key")
		if prefix == "" || prefix == "-" {
			continue
		}
		if k == prefix {
			return true
		}
	}
	return false
}
