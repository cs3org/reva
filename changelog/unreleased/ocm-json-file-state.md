Bugfix: share JSON store state per file

Managers of the same JSON share file in one process now share one state.
The repository is closed when the service stops. Use the JSON share store
with one process and one path per file, or use SQL for larger deployments.

https://github.com/cs3org/reva/pull/6142
