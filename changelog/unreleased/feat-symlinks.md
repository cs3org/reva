Enhancement: Expose navigable symlink and .lnk targets in PROPFIND

Symbolic links and Windows .lnk shortcuts can now be exposed via two new
`link-type` and `link-target` PROPFIND properties, when explicitly
requested and `enable_link_targets` is set in ocdav. The target href is returned
when the link's target is a relative path that stays within the space (or the
public link) where the link lives, or, for symlinks, when the target is an
absolute path that the gateway resolves for the user to a resource in any
space. Any other link remains an opaque file.
The EOS driver now reports symlinks as such.
A direct GET or HEAD on a navigable link (e.g. opening it from a browser's
address bar, rather than through a client that reads the PROPFIND
properties) is now redirected to its target.
As a stop-gap, the EOS driver now also recognizes when a single-path stat
was silently dereferenced by EOS for a symlink pointing at a directory, and
reports it as a symlink rather than as a directory at the wrong path. The
proper fix belongs in the EOS client layer.
When `ocdav`'s `signing_key_secret` is set to the same value as the
`signed_url` authentication strategy's, that redirect's target is itself a
short-lived signed URL: a direct GET/HEAD on a link may be authenticated
through a signed URL bound to the link's own address rather than a bearer
token or cookie, which would otherwise not carry over to the plain `Location`
the client's browser follows next.

https://github.com/cs3org/reva/pull/5868
