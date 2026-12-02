Enhancement: No longer impersonate owner for GetQuota

As we no longer need to impersonate the owner in EOS to get 
the quota this is removed, and as a result external users
also need to be allowed to call GetQuota, and similiarly the
admin API needs to do this with a service user since it's
not included in the scope of the admin token.

https://github.com/cs3org/reva/pull/6087