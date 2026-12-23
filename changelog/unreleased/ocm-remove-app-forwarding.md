Change: Remove unused OCM app forwarding

The gateway no longer forwards OpenInApp requests to a peer gateway.
It rejects unresolved storage references. Remote editing uses the OCM
webapp access method and `/sciencemesh/webapp-launch`.

Apps now open the requested file inside a shared folder.

The `reva open` command no longer accepts `--app-insecure` or
`--app-skip-verify`.

https://github.com/cs3org/reva/pull/6127
