Bugfix: Read permanent_deletion from its documented key

The `permanent_deletion` setting of the OCS capabilities was ignored, as
only the key `permanentdeletion` set it, so the web hid the delete action
in the trash bin. A config with `permanentdeletion` must now use
`permanent_deletion`.

https://github.com/cs3org/reva/pull/6092