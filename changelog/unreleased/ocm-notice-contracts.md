Enhancement: validate collection and mesh notices

Recognized collection and federation membership notices are checked before
they answer 501. A malformed notice answers 400, including a REQUEST_SHARE
without a collection. OCM_SERVER_LEFT is recognized.

https://github.com/cs3org/reva/pull/6136
