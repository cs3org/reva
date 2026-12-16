Bugfix: Keep the OCM launch page open for apps in a frame

Opening a shared file from a remote server replaced the launch page with the
URL of the app, which showed internal hosts in the address bar. The app now
opens in a frame on the launch page when the app provider asks for one.

https://github.com/cs3org/reva/pull/6124
