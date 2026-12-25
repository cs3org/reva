Bugfix: Protect the downloads of embedded OCM shares

Reva now downloads the files of an embedded share only over https and from
public addresses, and a file name can't lead out of the chosen folder. Private
networks can be added to `embedded_transfer_allowed_cidrs`. The proxy from the
environment is not used.

https://github.com/cs3org/reva/pull/6157
