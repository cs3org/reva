Enhancement: tell the other server when an OCM contact is removed

When you remove a contact, Reva now sends a signed notification to the other
server. It is only sent once, so a server that can't be reached keeps the
contact. When Reva receives one, it removes the contact here. The shares stay.

The notifications only go to public addresses. If your partners are in a private
network, list its ranges in `allowed_federation_cidrs` of `ocminvitemanager`.
If your server needs a proxy, set `ocm_client_use_env_proxy` there. A proxy with
a private address also has to be in that list.

The OCS share list now shows the address of the recipient of a federated share,
also when the contact is gone.

https://github.com/cs3org/reva/pull/6139
