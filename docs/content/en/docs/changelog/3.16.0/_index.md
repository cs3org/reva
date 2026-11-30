
---
title: "v3.16.0"
linkTitle: "v3.16.0"
weight: 999540
description: >
  Changelog for Reva v3.16.0 (2026-11-30)
---

Changelog for reva 3.16.0 (2026-11-30)
=======================================

The following sections list the changes in reva 3.16.0 relevant to
reva users. The changes are ordered by importance.

Summary
-------

 * Fix #6073: Fixes for deep shares reconciliation job
 * Fix #6045: Do not schedule job on runner without store
 * Chg #6047: Parallelize shares call in propfind
 * Chg #6038: Don't fetch user groups when not needed
 * Enh #6046: Lookup owners via the gateway
 * Enh #5790: Deep reconciliation job
 * Enh #6055: Replace gcache with ttlcache
 * Enh #6054: Take owner / group modbits into account on EOS
 * Enh #6062: Read the fleet's log counts from the stats collector
 * Enh #6060: Report job progress per batch
 * Enh #6061: Set timeout in drives call
 * Enh #6063: Start the stats collector only when configured
 * Enh #6059: Rjobs: return periodic job status, return trigger id

Details
-------

 * Bugfix #6073: Fixes for deep shares reconciliation job

   - include stderr of eos-ns-inspect in the error when the dump fails - log "run aborted" with the
   error when a run fails, instead of "run finished" - only count a space as done once it was
   compared, so a failed space no longer shows 1/1 - report progress within a space (shares, dump,
   compare, apply), with the counts in the details - files only need the ACLs of a share on the file
   itself; the ACLs of the parent folder are allowed but not required - version folders in projects
   don't need the role ACLs, and must not hold the mandatory ACLs of path rules (e.g. wwweos) -
   rename ExpectedACLPath to VersionOf

   https://github.com/cs3org/reva/pull/6073

 * Bugfix #6045: Do not schedule job on runner without store

   https://github.com/cs3org/reva/pull/6045

 * Change #6047: Parallelize shares call in propfind

   https://github.com/cs3org/reva/pull/6047

 * Change #6038: Don't fetch user groups when not needed

   https://github.com/cs3org/reva/pull/6038

 * Enhancement #6046: Lookup owners via the gateway

   Previously ceph had been looking up owners via `sssd` and this is very slow so now we do the same
   thing for ceph and change the lookups to go via the gateway to speed things up where possible.

   https://github.com/cs3org/reva/pull/6046

 * Enhancement #5790: Deep reconciliation job

   This PR adds a new type of job: the deep reconciliation job. This job searches through a whole
   space (every file / folder), and makes adjustments to resources whose ACL does not match what is
   stored in the share database, or configured as an acceptable entry.

   https://github.com/cs3org/reva/pull/5790

 * Enhancement #6055: Replace gcache with ttlcache

   Every idle revad uses about 400 MB, because gcache allocates the full map of a cache when it is
   built. With a size of 1,000,000, one empty cache takes about 56 MB. This PR moves these caches to
   ttlcache, which grows with the entries.

   https://github.com/cs3org/reva/pull/6055

 * Enhancement #6054: Take owner / group modbits into account on EOS

   https://github.com/cs3org/reva/pull/6054

 * Enhancement #6062: Read the fleet's log counts from the stats collector

   Every service exposes a built-in `logcounts` invocation with its process's counts of log
   messages at warn level or above. The prometheus `stats` collector reads it across the fleet
   (every `log_counts_interval`, default 1m) and exports
   `<namespace>_fleet_log_messages_total{service, host, level}`, named after each
   process's config file, so the services need no `/metrics` endpoint of their own. The processes
   of a host sharing a config file name are summed into one series, which stays monotonic when a
   process misses a refresh or restarts. Zero or negative intervals are now rejected.

   https://github.com/cs3org/reva/pull/6062

 * Enhancement #6060: Report job progress per batch

   https://github.com/cs3org/reva/pull/6060

 * Enhancement #6061: Set timeout in drives call

   We now time out when trying to resolve shares and public spaces. This should ensure that web can
   at least show whatever is available in case of an outage, instead of hanging completely.

   https://github.com/cs3org/reva/pull/6061

 * Enhancement #6063: Start the stats collector only when configured

   The fleet stats collector of the prometheus service now starts only when
   `[http.services.prometheus.stats]` is present. Any revad can then serve /metrics, e.g. for
   reva_log_messages_total, without querying the fleet through the Admin API every few
   minutes. Sites that relied on the implicit default must add an (even empty) stats section to
   keep the stats metrics.

   https://github.com/cs3org/reva/pull/6063

 * Enhancement #6059: Rjobs: return periodic job status, return trigger id

   https://github.com/cs3org/reva/pull/6059


