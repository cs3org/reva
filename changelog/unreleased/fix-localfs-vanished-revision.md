Bugfix: Do not fail an upload when the file to version is already gone

Two uploads of the same path can interleave, on one instance or on several instances
that share the same tree. The upload that archives the current file renames a file
that the other upload has already replaced, and the rename failed with ENOENT, which
surfaced as an internal server error. A file that vanished between the check and the
rename leaves nothing to archive, so archiving it is not an error and the upload
carries on.

https://github.com/cs3org/reva/pull/6082
