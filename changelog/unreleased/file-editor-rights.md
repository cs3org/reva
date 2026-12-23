Bugfix: keep edit rights on a single file as file rights

A file shared with edit rights over the OCS API was refused or stored with
the rights of a folder, including delete. The SQL stores turned the File
Editor role into Editor too, for local shares, links and OCM shares. Over the
OCS API a file now gets the Viewer or the File Editor role and keeps it. On a
folder, write without create is refused with an error, and so is read with
create on a link.

Edit links on a single file follow the expiration settings of edit links.
Giving a link edit rights and removing its date in one request is refused when
a maximum expiration is set, before it crashed.

Existing shares and links keep the rights they have until you set them again.
An older Reva reads the new values as no rights.

https://github.com/cs3org/reva/pull/6093
