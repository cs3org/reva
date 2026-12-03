Enhancement: Support PostgreSQL in the gorm-backed managers

The managers that keep their state in a relational database through gorm
(preferences, labels, projects, OCM invites, share, public link, OCM share and
the rjobs store) only knew `mysql` and `sqlite`. Setting `[shared] db_engine =
"postgres"` fell through to the mysql driver, so the service failed to start
with `invalid connection` and a deployment on PostgreSQL had to run those
managers on sqlite, which a `CGO_ENABLED=0` build cannot do.

They now open `gorm.io/driver/postgres` for the `postgres` engine, and every
handle is bounded by `pkg/utils/dbutil.ConfigurePool` at 8 open and 2 idle
connections: PostgreSQL forks a backend per connection and `database/sql`
defaults to no limit at all.

`gorm.io/driver/postgres` is required at v1.6.0. v1.5.0 drops the bound argument
of `Migrator.ColumnTypes`' `SELECT * FROM "t" LIMIT $1` before it reaches pgx,
so `AutoMigrate` fails with `insufficient arguments` as soon as the tables
already exist, that is from the second start onwards.

https://github.com/cs3org/reva/pull/6075
