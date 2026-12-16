Bugfix: Keep localfs versions when a file moves

localfs stored versions under `.shadow/versions/<path>`, mirroring the data
tree. `Move` renamed only the data file, so the versions stayed at the old
path and `ListRevisions` on the new path returned nothing. Deleting a file
left the versions behind, and purging it did not free them.

With `versions_layout = "id"`, the versions are keyed by a stable id stored in
the localfs database. The id follows the file through overwrites (which create
a new inode), renames and moves, and `PurgeRecycleItem` removes the version
directory and the id. The old path-based location is still read, so versions
written before the switch stay visible.

https://github.com/cs3org/reva/pull/6120
