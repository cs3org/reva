Bugfix: Build mountpoint DAV and web URLs from the share folder

For a received share the storage provider reports the physical path of the
resource (`/.reva-shared/<owner>/<name>` with localfs), but the recipient
reaches the share under their own space at
`<space id>/<share folder>/<name>`. `convertShareToSpace` built both URLs from
the physical path, so ocdav read the first segment as the space id and
answered 400, and the desktop client could not open the mountpoint.

The graph service now builds the URLs from the recipient's space id and the
share folder. The folder is configurable with `share_folder` and defaults to
`MyShares`, matching the gateway.

https://github.com/cs3org/reva/pull/6079
