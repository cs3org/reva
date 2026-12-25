Bugfix: Read embedded OCM shares as in the spec

Reva looked for the content of an embedded share in `payload`, so nothing was
copied from a share in the spec format. It now reads both formats, and more of
the forms that RO-Crate allows, like a number as `contentSize`.

https://github.com/cs3org/reva/pull/6157
