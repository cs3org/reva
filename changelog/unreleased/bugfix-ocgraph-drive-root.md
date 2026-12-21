Bugfix: Give the graph drive root an id, an eTag and a last modified time

The ownCloud desktop client builds its sync folder from `root.webDavUrl` and
`root.id`, and only stores a drive when `root.eTag` differs from the stored
one. reva set only `root.webDavUrl`, so `root.id` was empty, the space id was
dropped from the folder definition and no sync ever started.

The spaces registry now fills `RootInfo.Id`, `Name`, `Type`, `Mtime` and
`Etag` for the home space and `Id`/`Etag` for project spaces, and the graph
service sets `root.id`, `root.eTag` and `root.lastModifiedDateTime` on every
drive. Share and project spaces keep those fields and only gain the
permission set.

https://github.com/cs3org/reva/pull/6078
