Bugfix: Set, change and remove the expiration of an OCM share

Changing or removing the expiration of an OCM share failed on MySQL. With the
JSON store, removing it left the share with a date in 1970. Such a share keeps
that date until its expiration is changed or removed again.

An expiration given when the share is created over Graph or OCS is now kept
too.

https://github.com/cs3org/reva/pull/6151
