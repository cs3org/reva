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

// Package stats is the prometheus collector turning the fleet's service
// statistics into metrics. It is opt-in: it starts only when the prometheus
// service config has a stats section (which may be empty). Through the Admin
// API it finds the services advertising a "stats" invocation and invokes
// them on a background refresh loop, and it serves the cached results — a
// scrape never triggers an invocation.
//
// If an owner-attributes file is present (default
// /etc/revad/owner-attributes.json, a JSON object mapping owner ids to
// attribute key/value pairs), per-owner samples are folded by those
// attributes and the attribute keys become metric labels; without the
// file they collapse into plain totals. owner_attributes limits the labels
// to the given keys, and owner_attributes_key reads the owner map from one
// key of the file. The attribute vocabulary is entirely the site's: reva
// only forwards it.
package stats

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/prom/registry"
	"github.com/cs3org/reva/v3/pkg/utils/cfg"
	"github.com/prometheus/client_golang/prometheus"
)

func init() {
	registry.Register("stats", New)
}

type config struct {
	Stats struct {
		// RefreshInterval is how often the fleet is queried (default 5m).
		RefreshInterval string `mapstructure:"refresh_interval"`
		// Namespace prefixes every metric name (default "reva").
		Namespace string `mapstructure:"namespace"`
		// OwnerAttributesFile overrides the conventional attributes path.
		OwnerAttributesFile string `mapstructure:"owner_attributes_file"`
		// OwnerAttributesKey is the key of the object that holds the owner
		// map in that file. Empty means the owner map is the whole file.
		OwnerAttributesKey string `mapstructure:"owner_attributes_key"`
		// OwnerAttributes are the attribute keys that become labels. Empty
		// means all the keys found in the file.
		OwnerAttributes []string `mapstructure:"owner_attributes"`
		// LogCountsInterval is how often the fleet's log counts are read
		// (default 1m): they are cheap, and hourly panels need them fresh.
		LogCountsInterval string `mapstructure:"log_counts_interval"`
	} `mapstructure:"stats"`
}

// DefaultOwnerAttributesFile is the conventional owner-attributes path.
const DefaultOwnerAttributesFile = "/etc/revad/owner-attributes.json"

// New builds the collector and starts its refresh loop. The collector is
// opt-in: without a stats section in the prometheus service config it is
// not started, so a revad can serve /metrics without querying the fleet.
func New(ctx context.Context, m map[string]any) ([]prometheus.Collector, error) {
	if !hasStatsSection(m) {
		appctx.GetLogger(ctx).Debug().Msg("prom stats: no stats section, collector not started")
		return nil, nil
	}
	var c config
	if err := cfg.Decode(m, &c); err != nil {
		return nil, err
	}
	interval, err := parseInterval("refresh_interval", c.Stats.RefreshInterval, 5*time.Minute)
	if err != nil {
		return nil, err
	}
	logInterval, err := parseInterval("log_counts_interval", c.Stats.LogCountsInterval, time.Minute)
	if err != nil {
		return nil, err
	}
	namespace := c.Stats.Namespace
	if namespace == "" {
		namespace = "reva"
	}
	attrFile := c.Stats.OwnerAttributesFile
	if attrFile == "" {
		attrFile = DefaultOwnerAttributesFile
	}

	col := &collector{
		namespace: namespace,
		attrFile:  attrFile,
		attrKey:   c.Stats.OwnerAttributesKey,
		attrKeys:  c.Stats.OwnerAttributes,
		fleet:     adminFleet{},
		self:      selfLogCounts,
		errors:    map[string]float64{},
		logsSince: time.Now().Unix(),
	}
	go col.run(ctx, interval)
	go col.runLogCounts(ctx, logInterval)
	return []prometheus.Collector{col}, nil
}

// parseInterval parses a positive duration, def when empty.
func parseInterval(key, v string, def time.Duration) (time.Duration, error) {
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("prom stats: %s: %w", key, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("prom stats: %s: must be positive, got %s", key, v)
	}
	return d, nil
}

// hasStatsSection matches the key case-insensitively, as cfg.Decode does.
func hasStatsSection(m map[string]any) bool {
	for k := range m {
		if strings.EqualFold(k, "stats") {
			return true
		}
	}
	return false
}

// collector caches the fleet's statistics as const metrics.
type collector struct {
	namespace string
	attrFile  string
	attrKey   string
	attrKeys  []string
	fleet     fleet
	// self is the collector's own process as a log counts answer.
	self func() logCounts

	mu         sync.Mutex
	cached     []prometheus.Metric
	logMetrics []prometheus.Metric
	logsSince  int64 // unix start of the previous log counts refresh
	clock      func() time.Time
	logProcs   map[logProcess]*logProcessState
	logTotals  map[logSeries]uint64
	errors     map[string]float64 // per service, cumulative refresh errors
	refresh    map[string]refreshInfo
}

type refreshInfo struct {
	when     time.Time
	duration time.Duration
}

func (c *collector) Describe(ch chan<- *prometheus.Desc) {
	prometheus.DescribeByCollect(c, ch)
}

func (c *collector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.cached {
		ch <- m
	}
	for _, m := range c.logMetrics {
		ch <- m
	}
	for _, m := range c.selfMetricsLocked() {
		ch <- m
	}
}

// run is the refresh loop; the first refresh happens immediately.
func (c *collector) run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		c.refreshOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// refreshOnce queries every discovered stats target and swaps the cache.
func (c *collector) refreshOnce(ctx context.Context) {
	log := appctx.GetLogger(ctx)
	services, err := c.fleet.StatsServices(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("prom stats: cannot list the stats services")
		return
	}
	if len(services) == 0 {
		return
	}
	attrs, attrKeys := c.loadOwnerAttributes()

	agg := newAggregator(c.namespace)
	c.mu.Lock()
	refresh := map[string]refreshInfo{}
	maps.Copy(refresh, c.refresh)
	errors := c.errors
	c.mu.Unlock()

	for _, svcName := range services {
		start := time.Now()
		payloads, err := c.fleet.InvokeStats(ctx, svcName)
		if err != nil {
			errors[svcName]++
			log.Warn().Err(err).Str("service", svcName).Msg("prom stats: refresh failed")
			continue
		}
		for _, p := range payloads {
			agg.add(svcName, p, attrs, attrKeys)
		}
		refresh[svcName] = refreshInfo{when: time.Now(), duration: time.Since(start)}
	}

	metrics, errs := agg.build()
	for _, err := range errs {
		log.Warn().Err(err).Msg("prom stats: dropping metric")
	}

	c.mu.Lock()
	c.cached = metrics
	c.refresh = refresh
	c.errors = errors
	c.mu.Unlock()
}

// loadOwnerAttributes reads the attributes file; a missing file means no
// enrichment. Returns the owner map and the sorted attribute keys: the
// configured ones, or else the union of the keys in the file.
func (c *collector) loadOwnerAttributes() (map[string]map[string]string, []string) {
	data, err := os.ReadFile(c.attrFile)
	if err != nil {
		return nil, nil
	}
	if c.attrKey != "" {
		var wrapper map[string]json.RawMessage
		if err := json.Unmarshal(data, &wrapper); err != nil {
			return nil, nil
		}
		data = wrapper[c.attrKey]
	}
	var attrs map[string]map[string]string
	if err := json.Unmarshal(data, &attrs); err != nil {
		return nil, nil
	}
	if len(c.attrKeys) > 0 {
		return attrs, slices.Sorted(slices.Values(c.attrKeys))
	}
	keySet := map[string]struct{}{}
	for _, kv := range attrs {
		for k := range kv {
			keySet[k] = struct{}{}
		}
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return attrs, keys
}

// selfMetricsLocked renders the collector's own health metrics.
func (c *collector) selfMetricsLocked() []prometheus.Metric {
	var out []prometheus.Metric
	tsDesc := prometheus.NewDesc(c.namespace+"_stats_refresh_timestamp_seconds",
		"Unix time of the last successful stats refresh, per service.", []string{"service"}, nil)
	durDesc := prometheus.NewDesc(c.namespace+"_stats_refresh_duration_seconds",
		"Duration of the last successful stats refresh, per service.", []string{"service"}, nil)
	errDesc := prometheus.NewDesc(c.namespace+"_stats_refresh_errors_total",
		"Failed stats refreshes, per service.", []string{"service"}, nil)
	for svcName, info := range c.refresh {
		out = append(out,
			prometheus.MustNewConstMetric(tsDesc, prometheus.GaugeValue, float64(info.when.Unix()), svcName),
			prometheus.MustNewConstMetric(durDesc, prometheus.GaugeValue, info.duration.Seconds(), svcName))
	}
	for svcName, n := range c.errors {
		out = append(out, prometheus.MustNewConstMetric(errDesc, prometheus.CounterValue, n, svcName))
	}
	return out
}
