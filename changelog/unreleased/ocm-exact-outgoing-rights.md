Bugfix: keep the exact WebDAV rights of outgoing OCM shares

Apart from File Editor, the SQL store saved every outgoing share with read and
upload rights as an Editor, which also allows deleting. A share now keeps the
rights it was created or changed with, like read, create and update on a
folder, and a notification about a change names exactly these. A folder needs
create and update together, anything else is refused before the share is sent.
Changing a share no longer adds an access method that the share did not have.

An older Reva reads the new values as no rights.

https://github.com/cs3org/reva/pull/6057
