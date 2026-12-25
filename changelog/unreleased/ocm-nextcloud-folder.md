Bugfix: Open folders shared from Nextcloud as folders

Nextcloud calls a shared folder a file, so Reva now asks it for the type of
every such share. It asks once and keeps the share as a file if there is no
answer within 3 seconds.

https://github.com/cs3org/reva/pull/6151
