Bugfix: Show all OCM shares in the sharing panel

The sharing panel expected WebDAV access in every OCM share, and did not load
otherwise. A share now has the role of its WebDAV or web app access, and always
the list of allowed actions, so the panel can also show it without a role.

https://github.com/cs3org/reva/pull/6151
