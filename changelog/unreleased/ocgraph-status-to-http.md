Bugfix: Map CS3 status codes to the right HTTP status in the Graph service

The Graph service converted a CS3 status to HTTP by casting it to a gRPC code
first. The two enums do not share their values, so every status coming back from
the gateway was answered with the neighbouring code: a `NOT_FOUND` produced 409
instead of 404, a `PERMISSION_DENIED` produced 429 instead of 403 and an
`UNAVAILABLE` produced 401 instead of 503. Gateway statuses are now mapped
explicitly, including the CS3 codes that have a status of their own:
`INSUFFICIENT_STORAGE` (507), `LOCKED` (423) and `TOO_EARLY` (425).

https://github.com/cs3org/reva/pull/6081
