Enhancement: notify peers after OCM share changes

Notify peers after committed removals, permission changes and recipient
responses. Permission notices omit empty WebDAV rights. Embedded shares
report acceptance only after a successful copy.
Delivery to peers is best effort. Notifications can be lost.

Legacy DATATX acceptance is off by default. Non-embedded shares offering
DATATX are refused in full, even if they also offer remote access. To keep
using DATATX, set `enable_datatx_acceptance = true` in `grpc.services.ocmshareprovider`.
The gateway checks the mask and destination before saving. DATATX can
still start duplicate jobs and needs a new implementation to prevent them.
With DATATX enabled, check the grant and the transfer job before resetting
a failed acceptance.

New OCM shares require a supported resource type. Owners can revoke shares
with missing or unsupported types without sending a peer notification.
Stop JSON writes before rolling back. An older binary drops resource types
and transfer generations when it rewrites the JSON store.

Managers of the same JSON share file in one process now share one state, and
the repository is closed when the service stops. Before, two managers of one
file could overwrite each other, which also lost writes on `master`.

Outgoing addresses keep their opaque IDs. The `ocmshareprovider` setting
`provider_domain` may include a port. Token exchange, `ocmreceived` and
`sciencemesh` still require a host name without a port.

https://github.com/cs3org/reva/pull/6056
