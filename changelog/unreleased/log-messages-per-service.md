Enhancement: one log messages family per service in the stats collector

The stats collector exports the fleet's log counts as
`<namespace>_log_messages_total{service, host, level}` instead of
`<namespace>_fleet_log_messages_total` (released in 3.16.0: dashboards and
alerts on the old name must follow the rename), and counts its own process too, even
when its revad is not in the registry. The per-process
`<namespace>_log_messages_total{level}` of the logs collector steps aside when
the stats collector runs in the same namespace, so the two never clash.

https://github.com/cs3org/reva/pull/6089
