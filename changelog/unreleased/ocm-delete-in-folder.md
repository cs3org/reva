Bugfix: Delete files in a folder shared with Nextcloud

A Nextcloud user could not delete a file in a folder that was shared with them
as Editor. Reva now tells the recipient of an OCM share that they can delete a
file when the share gives that right.

https://github.com/cs3org/reva/pull/6155
