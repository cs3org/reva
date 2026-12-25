Bugfix: Keep the OCM launch page open for apps in a frame

Opening a shared file from a remote server replaced the launch page with the
URL of the app, which showed internal hosts in the address bar. The app now
opens in a frame on the launch page when the app provider asks for one and
the URL can be framed (HTTPS with a hostname or IPv4 address). Otherwise,
a GET app with a valid HTTP or HTTPS URL opens in the whole tab as before.

https://github.com/cs3org/reva/pull/6124
