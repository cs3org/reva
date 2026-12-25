Bugfix: Check OCM addresses and match the exact host of a provider

The sender, owner and recipient of an incoming share must be a plain OCM
address, `id@host` or `id@host:port`. An address with a scheme or a path is
refused with 400. The case of a host no longer matters, also for contacts and for
the `auto_accept_providers` rules.

For an incoming request, the JSON and Mentix provider authorizers now accept
only the registered provider with exactly that host, if
`verify_request_hostname` is on. A port or an IPv6 bracket form no longer
matches another host.
An IPv6 address in the provider list needs its brackets now.
The IP address of the peer is compared by value, so an IPv6 address written out
in full is accepted.

https://github.com/cs3org/reva/pull/6135
