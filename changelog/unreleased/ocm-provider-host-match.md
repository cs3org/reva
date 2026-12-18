Bugfix: match exact OCM provider hosts

The JSON and Mentix provider authorizers now select the registered provider
by its canonical host. A port, an IPv6 bracket form or an empty port no
longer matches another host.

https://github.com/cs3org/reva/pull/6135
