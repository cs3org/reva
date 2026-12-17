Bugfix: Drop the metadata of a destination a move replaces

A MOVE with Overwrite: T onto a file that still had rows in the localfs
metadata database failed with "UNIQUE constraint failed: metadata.resource,
metadata.key", after the file had already been renamed, so the source was gone
and the client was told the move failed. Deleting a file leaves its metadata
behind, so moving onto a deleted file was enough to reproduce it.

https://github.com/cs3org/reva/pull/6088
