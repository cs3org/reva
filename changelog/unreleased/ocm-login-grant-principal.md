Bugfix: read the OCM login recipient from the share

The OCM login takes the recipient from the stored grant. It no longer looks
up an accepted contact. A login with the shared secret and a token exchange are
refused when the share is expired.

https://github.com/cs3org/reva/pull/6093
