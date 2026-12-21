Enhancement: list the shares and links of a space for its managers

The `sharedByMe` endpoint now accepts a `spaceId` parameter. With it, a space manager sees the shares and public links of all creators in that space. Other users get 403, and an invalid space id gives 404.

https://github.com/cs3org/reva/pull/6109
