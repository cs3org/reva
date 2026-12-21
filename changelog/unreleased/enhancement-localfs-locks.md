Enhancement: Implement locking in the localfs driver

The `local` and `localhome` drivers answered every lock call with `NotSupported`,
so a client could not protect the resource it was editing, and a second revad over
the same tree had no way to honour a lock anyway.

`localfs` now implements the lock API: one exclusive lock per resource, the lock
id and the holder checked on refresh and unlock, and an expired lock treated as no
lock. The store is selected with `lock_store`: `memory` (the default) keeps the
locks in the process, and `redis` shares them between the revad instances over the
same tree. In redis the lock also expires, so a revad that dies does not keep a
resource locked.

https://github.com/cs3org/reva/pull/6068
