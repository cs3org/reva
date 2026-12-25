Bugfix: take OCM share rights from the access method in use

Each operation on an OCM share needs its own right now. With File Editor you
can read and save a file, but not delete, create or move. With Uploader,
WebDAV only takes uploads. WebDAV and the web app each use their own rights
when a share has both. An app only opens when the share offers a web app, and
not when WebDAV only takes uploads. An app on a share without WebDAV can save
and add files, but not delete, create folders or move.

https://github.com/cs3org/reva/pull/6129
