Enhancement: change and withdraw received OCM shares in SQL

The SQL store can now remove a received OCM share that its sender withdrew,
and change its rights, also those of its web app. It finds the share by the
server of the sender and the exact share ID, and leaves expired shares alone.
If the new rights are those of a role, the share gets that role. WebDAV rights
it cannot keep exactly are refused. The JSON store does not support this.

A withdrawn share is removed even while its files are still being copied. The
copy still runs to its end and its files stay.

A mounted OCM share now always shows its current rights, not the ones from
when the connection was opened.

https://github.com/cs3org/reva/pull/6057
