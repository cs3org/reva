Enhancement: Validate collection and federation notifications

Reva doesn't support notifications for collections and federations. It now
checks them first, so a malformed one gets 400 instead of 501. As in the spec,
OCM_SERVER_REMOVED is now OCM_SERVER_LEFT, and the URL of the server is gone.

https://github.com/cs3org/reva/pull/6058
https://github.com/cs3org/reva/issues/6108
