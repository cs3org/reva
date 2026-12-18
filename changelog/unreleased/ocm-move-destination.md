Bugfix: Move and copy files inside an OCM folder share

A MOVE or COPY of a file in a folder shared over OCM was refused with 403,
also for an Editor, because the destination was not routed into the share the
way the source is. The destination now follows the source, and a destination
outside the share is answered with 403. Moving inside a share was not
implemented in the OCM storage either, so it is added: the owner moves the file
inside the shared folder, never the share root and never to another share.

A destination that already exists is not replaced on an OCM share: the request
is answered with 412, because deleting it first would lose the file when the
owner's storage then refuses the move. A folder COPY that fails now stops and
answers with the error, where it used to answer success.

https://github.com/cs3org/reva/pull/6133
