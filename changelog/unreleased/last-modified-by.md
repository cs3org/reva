Enhancement: Record and expose the last editor of a resource

localfs now records the acting user of the last write in its metadata DB, DAV
exposes it as `oc:last-modified-by`, and the Graph API returns it as
`lastModifiedBy` on drives and drive items. A new
`GET /v1beta1/drives/{drive-id}/items/{item-id}` route reads a single item's
metadata, including its last editor, without a full PROPFIND.

https://github.com/cs3org/reva/pull/6080
