Enhancement: notify OCM peers when a share changes

Reva now tells the other server when a user removes an OCM share, changes its
WebDAV rights, or accepts or declines a received share. A change of only the
webapp rights, or one that leaves no WebDAV right to read or write, sends
nothing. Delivery is best effort: a failure is logged and never undoes the
change. Embedded shares, and outgoing shares created before this version, do
not send notifications yet.

With the JSON store, an older Reva cannot read the share file anymore once a
new share is in it.

Notifications only go to public addresses. If your partners are in a private
network, list its ranges in `allowed_federation_cidrs` of `ocmshareprovider`.
If your server needs a proxy, set `ocm_client_use_env_proxy` there. A proxy with
a private address also has to be in that list.

https://github.com/cs3org/reva/pull/6056
