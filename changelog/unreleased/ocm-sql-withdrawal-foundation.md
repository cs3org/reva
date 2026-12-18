Enhancement: track active received OCM grants in SQL

Identify received grants by sender host and exact provider grant ID.
SQL withdrawal removes matching active shares and their protocols together.
Withdrawal is refused while an embedded copy of that share is still running.
WebDAV permission changes require a keyed user grant with WebDAV alone.
JSON storage does not support withdrawal.

SQL recipients need an identity provider by default. Local deployments
can opt into directory verification with `allow_verified_empty_recipient_idp`
in `grpc.services.ocmincoming`.

https://github.com/cs3org/reva/pull/6057
