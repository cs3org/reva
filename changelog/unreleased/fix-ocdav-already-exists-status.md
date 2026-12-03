Bugfix: Answer 405/409 instead of 500 when a resource already exists

MKCOL checks that the collection does not exist yet and then creates it. When the
collection appears in between, for example because another instance created it first,
the storage answers ALREADY_EXISTS, which had no HTTP mapping and turned into a 500.
MKCOL now answers 405 like it does when the check itself finds the collection, and the
shared status handler maps ALREADY_EXISTS to 409 for the other requests.

https://github.com/cs3org/reva/pull/6083
