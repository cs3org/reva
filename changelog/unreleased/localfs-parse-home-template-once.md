Enhancement: Parse the home layout templates once

`templates.WithUser` parsed the layout template on every call, and `localfs`
reaches it several times per child of a directory listing through `GetHome`
and `getVirtualHome`. The layouts are static configuration, so the parsed
template is now kept and only executed again: ~52 us per expansion drops to
~3 us, without keeping anything per user.

https://github.com/cs3org/reva/pull/6033
