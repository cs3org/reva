Bugfix: Keep OCM share paths inside the share

The OCM storage now cleans the path of every request and answers not found when
it leaves the share, like `../other`. Names with dots, like `a..b` or `.hidden`,
and paths that come back into the share, like `sub/../a`, keep working.

A share of a single file is reached by the share itself, by the name the file
was shared under and by its current name. Any other name used to end up at the
same file and is now not found.

A request is only served for the shares its token is meant for.

https://github.com/cs3org/reva/pull/6134
