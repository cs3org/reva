Enhancement: MCP server for AI clients

A new `mcp` HTTP service serves the user's files to AI clients over the Model Context Protocol.
It rate-limits tool calls per user and logs each call.

https://github.com/cs3org/reva/pull/6091
