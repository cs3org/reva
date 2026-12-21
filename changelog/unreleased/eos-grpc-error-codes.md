Bugfix: map remaining eos grpc errors

Fix mapping between EOS gRPC `EPERM`, `EACCES`, `ENOENT`
and reva errors, so they now return `PermissionDenied`,
`NotFound` instead of `InternalError`

https://github.com/cs3org/reva/pull/6122