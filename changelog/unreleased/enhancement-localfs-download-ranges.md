Enhancement: Serve byte ranges from the localfs driver

localfs refused every request with ranges (`Download with ranges is not
supported with this storage driver`), so the download handler answered 416
even though it advertises `Accept-Ranges: bytes`. Media players open and seek
files with `Range` requests, so playback of large files did not work.

The driver now serves the requested sections from the already open descriptor
with `io.SectionReader`: one range returns that slice, several ranges are
concatenated in the requested order as the multipart handler expects, and a
request without ranges returns the whole file as before.

https://github.com/cs3org/reva/pull/6076
