Bugfix: Use the current OCM share role for exchanged tokens

Role changes now take effect on the next request, even for tokens issued
before the change. Reva rejects the token if the share was removed, points
to a different resource or has a different recipient, and if the token
carries more than one share. OCM logins are also refused when the share
has no access methods or a malformed one. For exchanged tokens, share
lookup and signing failures now return a server error. For bearer
authentication refusals returned by the gateway, OCM WebDAV logs the
supplied share ID and remote address.
OCM WebDAV refusal logs mask tokens and credential headers and keep the rest.

OCS now preserves read and write on a federated file when a client
creates or updates an editor share, including when it sends back the
permissions from the create response.
OCS now stops before creating a share if it reports a missing deny grant.

https://github.com/cs3org/reva/pull/6093
