Bugfix: use the current OCM share for exchanged tokens

Reva reads the share on each login with an exchanged token. A changed role
counts from the next login, and a removed or expired share stops working.
The token has to name exactly one share, for the same recipient and resource,
and no longer opens the archiver or the thumbnails. OCM logins refuse a share
with missing or malformed access methods. An app that is already open keeps
its rights until its session ends.

If the share can't be read, an OCM login gets a server error instead of a
refused token or secret. The log of a refused OCM login has the share ID and
the remote address instead of the token and other credentials.

https://github.com/cs3org/reva/pull/6093
