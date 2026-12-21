Bugfix: Build the space DAV and web URLs from the space id

`drive.root.webDavUrl` was built from the space path, for example
`https://host/remote.php/dav/spaces/localfs`. ocdav resolves `/dav/spaces/<id>`
through `spaces.DecodeStorageSpaceIDToPath`, so the URL has to carry the space
id (`localfs$F5WG6Y3BNRTHG===`); with the path a PROPFIND returned 400 and the
desktop client could not sync.

The URLs are now built from the space id, falling back to the path when the
space has no id.

https://github.com/cs3org/reva/pull/6078
