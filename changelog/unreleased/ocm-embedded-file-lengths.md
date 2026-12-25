Bugfix: Copy embedded OCM files without a length, and empty ones

If a server didn't tell the size of a file, Reva read all of it into memory.
Such a file now goes through a temp file of up to 1 GiB. An empty file no longer
makes the whole share fail.

https://github.com/cs3org/reva/pull/6157
