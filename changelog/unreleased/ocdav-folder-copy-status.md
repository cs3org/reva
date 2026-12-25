Bugfix: Report a folder that could not be created during a copy

When a folder could not be created during a WebDAV COPY for another reason than
a missing right, the answer was still a success. It is now the error of the
storage. The other files and folders are still copied, as before.

https://github.com/cs3org/reva/pull/6151
