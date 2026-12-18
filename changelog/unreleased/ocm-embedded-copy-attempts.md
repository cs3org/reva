Bugfix: bind embedded copy completion to its start

An embedded copy completes only the attempt that started it. SQL keeps the
attempt in a nullable `transfer_attempt` column. A service that stops waits
for running copies.

https://github.com/cs3org/reva/pull/6141
