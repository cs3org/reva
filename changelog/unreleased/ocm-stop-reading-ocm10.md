Change: Stop reading shares in the OCM 1.0 format

A share in the OCM 1.0 format, with the secret in `protocol.options` and no
address, is refused with 400 now. Nextcloud up to 35 and ownCloud 10 send this
format, so they can't share to Reva anymore. Nextcloud 36 sends the new one.

https://github.com/cs3org/reva/pull/6135
