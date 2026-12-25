Bugfix: Do not stop Reva when OCM shares cannot be listed

Leaving the "Shared by me" page while it was still loading could stop the whole
Reva process. It now writes the error to the log and still shows the other
shares, as "Shared with me" already does.

The OCS list of your shares was missing all OCM shares if one of the files was
deleted. Now only the share of that file is left out.

https://github.com/cs3org/reva/pull/6151
