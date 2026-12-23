Enhancement: Validate collection and federation notifications

Collection notifications are now checked before Reva answers that it doesn't
support them, a malformed one gets 400 instead of 501. OCM_SERVER_ADDED no longer
needs a URL, its federationId is checked, and OCM_SERVER_LEFT is recognized.

https://github.com/cs3org/reva/pull/6136
