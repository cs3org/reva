Bugfix: store the exact outgoing WebDAV rights

An outgoing share keeps the WebDAV rights it was created or changed with,
including File Editor on a file and read, create and update on a folder.
Before, SQL widened them to Editor. A set that the store cannot hold is
refused before the peer is contacted. Graph keeps File Editor and the
existing access methods of a share.

https://github.com/cs3org/reva/pull/6138
