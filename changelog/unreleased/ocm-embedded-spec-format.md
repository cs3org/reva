Bugfix: Read embedded OCM shares as in the spec

Reva looked for the content of an embedded share in `payload`, so nothing was
copied from a share in the spec format. It now reads both formats, and an
unusual field no longer makes the whole share fail.

https://github.com/cs3org/reva/pull/6159
