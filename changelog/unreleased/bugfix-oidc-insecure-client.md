Bugfix: Use the native HTTP client for OIDC discovery and JWKS requests

`getOAuthCtx` stored the `httpclient.Client` wrapper under `oauth2.HTTPClient`.
go-oidc only honours a `*http.Client` there and silently falls back to
`http.DefaultClient` otherwise, so the transport built from `insecure` was
never used and OIDC discovery against a provider with a self-signed
certificate failed with `x509: certificate signed by unknown authority`.

The wrapper's native client is stored instead, so `insecure = true` works.

https://github.com/cs3org/reva/pull/6077
