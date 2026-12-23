Bugfix: use the current OCM share for exchanged tokens

Reva reads the share on each login with an exchanged token. A changed role
counts from the next login, and a removed or expired share stops working.
The token has to name exactly one share, for the same recipient and resource,
and no longer opens the archiver. OCM logins refuse a share with missing or
malformed access methods.

If the share can't be read or the login token can't be signed, the answer
is a server error instead of a refused token. The log of a refused OCM login
has the share ID and the remote address instead of the token and other
credentials.

https://github.com/cs3org/reva/pull/6093
