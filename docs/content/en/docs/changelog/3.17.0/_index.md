
---
title: "v3.17.0"
linkTitle: "v3.17.0"
weight: 999530
description: >
  Changelog for Reva v3.17.0 (2026-12-11)
---

Changelog for reva 3.17.0 (2026-12-11)
=======================================

The following sections list the changes in reva 3.17.0 relevant to
reva users. The changes are ordered by importance.

Summary
-------

 * Fix #6081: Map CS3 status codes to the right HTTP status in the Graph service
 * Fix #6090: Ignore casing when comparing ACLs in deep job
 * Chg #6103: Use version set from build instead of hardcoded
 * Chg #6084: Ignore blocked spaces in orphan job
 * Enh #6104: Return 424 for missing account
 * Enh #6089: One log messages family per service in the stats collector
 * Enh #6091: MCP server for AI clients
 * Enh #6011: Add shared OCM address parsing
 * Enh #6012: Advertise OCM notification support
 * Enh #6014: Validate OCM notification contracts
 * Enh #6017: Receive OCM notifications
 * Enh #6105: Add support for cron-style schedule to jobs
 * Enh #6085: Skip fetching groups in machine auth
 * Enh #6087: No longer impersonate owner for GetQuota

Details
-------

 * Bugfix #6081: Map CS3 status codes to the right HTTP status in the Graph service

   The Graph service converted a CS3 status to HTTP by casting it to a gRPC code first. The two enums
   do not share their values, so every status coming back from the gateway was answered with the
   neighbouring code: a `NOT_FOUND` produced 409 instead of 404, a `PERMISSION_DENIED`
   produced 429 instead of 403 and an `UNAVAILABLE` produced 401 instead of 503. Gateway statuses
   are now mapped explicitly, including the CS3 codes that have a status of their own:
   `INSUFFICIENT_STORAGE` (507), `LOCKED` (423) and `TOO_EARLY` (425).

   https://github.com/cs3org/reva/pull/6081

 * Bugfix #6090: Ignore casing when comparing ACLs in deep job

   https://github.com/cs3org/reva/pull/6090

 * Change #6103: Use version set from build instead of hardcoded

   https://github.com/cs3org/reva/pull/6103

 * Change #6084: Ignore blocked spaces in orphan job

   https://github.com/cs3org/reva/pull/6084

 * Enhancement #6104: Return 424 for missing account

   When the user did a successful sign-in via OIDC but we don't find the account in redis yet, we now
   respond "424 Failed Dependency"

   https://github.com/cs3org/reva/pull/6104/

 * Enhancement #6089: One log messages family per service in the stats collector

   The stats collector exports the fleet's log counts as
   `<namespace>_log_messages_total{service, host, level}` instead of
   `<namespace>_fleet_log_messages_total` (released in 3.16.0: dashboards and alerts on the
   old name must follow the rename), and counts its own process too, even when its revad is not in the
   registry. The per-process `<namespace>_log_messages_total{level}` of the logs collector
   steps aside when the stats collector runs in the same namespace, so the two never clash.

   https://github.com/cs3org/reva/pull/6089

 * Enhancement #6091: MCP server for AI clients

   A new `mcp` HTTP service serves the user's files to AI clients over the Model Context Protocol.
   It rate-limits tool calls per user and logs each call.

   https://github.com/cs3org/reva/pull/6091

 * Enhancement #6011: Add shared OCM address parsing

   Add shared parsers for OCM addresses and server hosts. Identifiers retain their opaque UTF-8
   bytes, and server comparison preserves the complete host and optional port spelling after
   lowercasing. Malformed input is rejected without network access.

   https://github.com/cs3org/reva/pull/6011

 * Enhancement #6012: Advertise OCM notification support

   Enabled OCM discovery now advertises the notifications capability.

   https://github.com/cs3org/reva/pull/6012

 * Enhancement #6014: Validate OCM notification contracts

   Validate notification envelopes and built-in payloads, preserve exact type identity, and
   dispatch known events through handlers installed at startup.

   https://github.com/cs3org/reva/pull/6014

 * Enhancement #6017: Receive OCM notifications

   Validate and authenticate incoming notifications, ignore valid unknown types, and return an
   empty 201 on success. Reject malformed input with 400 and valid unsupported requests with 501
   after authentication. Report handler failures without exposing handler errors or peer
   response bodies.

   https://github.com/cs3org/reva/pull/6017

 * Enhancement #6105: Add support for cron-style schedule to jobs

   https://github.com/cs3org/reva/pull/6105

 * Enhancement #6085: Skip fetching groups in machine auth

   This makes an uncessary call to the auth service and can be removed.

   https://github.com/cs3org/reva/pull/6085

 * Enhancement #6087: No longer impersonate owner for GetQuota

   As we no longer need to impersonate the owner in EOS to get the quota this is removed, and as a
   result external users also need to be allowed to call GetQuota, and similiarly the services now
   need the scope to be allowed to do GetQuota calls.

   https://github.com/cs3org/reva/pull/6087


