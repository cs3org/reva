Enhancement: Implement the WebDAV LOCK and UNLOCK methods

ocdav answered every LOCK with the same fixed opaquelocktoken and every UNLOCK
with 501, so a client believed it held a lock that nothing enforced: two clients
could lock the same file and both got a 200.

LOCK now takes a lock through the CS3 lock API, with the token the storage
reports back, and refreshes the lock the If header names. UNLOCK releases the
lock named by the Lock-Token header. PUT, DELETE, MOVE and PROPPATCH answer 423
Locked when the resource is locked and the request does not present the lock
token in its If header. A storage that does not implement the lock API answers
501, as before.

The lock covers the resource it was taken on: a lock on a collection does not
extend to its members, which the lockdiscovery reports as a depth of 0.

https://github.com/cs3org/reva/pull/6086
