Bugfix: Use the current OCM share role for exchanged tokens

Role changes now take effect on the next request, even for tokens issued
before the change. Reva rejects the token if the share was removed or
points to a different resource.

https://github.com/cs3org/reva/pull/6093
