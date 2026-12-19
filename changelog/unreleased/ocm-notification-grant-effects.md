Enhancement: apply signed OCM share changes

Apply signed WebDAV permission snapshots and withdrawals to matching
received shares in SQL. A withdrawal during a running embedded copy answers
409. The JSON share store does not support them.

https://github.com/cs3org/reva/pull/6058
