Enhancement: Let the localfs store live in postgres or mysql

The `local` and `localhome` drivers kept the ACLs, the favorites, the metadata,
the share references and the recycle bin in a sqlite file next to the tree, so a
second revad over the same tree saw none of them.

`db_engine` and the `db_username`, `db_password`, `db_host`, `db_port` and
`db_name` options now select the store the way the other SQL stores of reva do:
`sqlite` (the default, and the behaviour when nothing is set) keeps the file next
to the tree, `postgres` and `mysql` keep the rows in a database the revad
instances share, and an empty engine follows `[shared]`. The statements stay
written for sqlite and are rewritten for postgres; the upserts use
`ON DUPLICATE KEY UPDATE` on mysql, so all three engines run the same code.

https://github.com/cs3org/reva/pull/6069
