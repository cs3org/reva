Bugfix: Keep secrets out of the OCM share, invite and transfer logs

A rejected OCM share is still logged with its payload and now also with the
cause, but the shared secrets and URL passwords are masked. The invite token,
the tokens of a data transfer and the database password are no longer logged.
Other messages about an OCM share only have its ID. Failed and slow database
queries of the OCM share and invite stores are printed without their values.

https://github.com/cs3org/reva/pull/6153
