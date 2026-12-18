Bugfix: Keep OCM share paths inside the share

A path below an OCM folder share that climbs out of the shared folder, such as
`../other`, was resolved against the owner's storage instead of being refused.
The OCM storage now cleans every share-relative path and refuses one that
leaves the share, for folder and single-file shares. Names that only contain
dots, like `a..b` or `.hidden`, and paths that come back into the share, like
`sub/../a`, keep working.

A request is also only served for the share its token is scoped to. A path or
resource id that names another share, by id or by token, is refused for a caller
scoped to OCM shares, and the scope check cleans the path before it compares it.

https://github.com/cs3org/reva/pull/6134
