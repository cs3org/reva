Bugfix: Compare OCM peer IP addresses by value

The JSON and Mentix authorizers rejected a peer when its IP address and the
address of the OCM endpoint used different spellings. Both now accept
equivalent IPv6 addresses and IPv4 addresses in IPv4-mapped IPv6 form.

https://github.com/cs3org/reva/pull/6121
