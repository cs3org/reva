Bugfix: Limit the size of incoming OCM requests

Reva read a new share, an accepted invitation or a token request without a size
limit. An accepted invitation or a token request over 1 MiB is refused with 400
now, like it already was for notifications. A new share can have 4 MiB, because
the content of an embedded share is in it.

https://github.com/cs3org/reva/pull/6135
