Bugfix: Move and copy files inside an OCM folder share

A file in a folder shared over OCM could not be moved, also not by an Editor,
and not copied by a server that logs in with Basic auth, like Nextcloud. The
destination was not routed into the share the way the source is. Both now go
through the share ID, and a destination outside the share is answered with 403.
The OCM storage can also move files now, if the share has the move right. The
share itself cannot be moved.

If the destination already exists on an OCM share, the answer is 412 and nothing
is replaced. A COPY with a Bearer login used to replace it.

https://github.com/cs3org/reva/pull/6133
