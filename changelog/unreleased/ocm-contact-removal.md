Enhancement: remove OCM contacts without dropping shares

Contacts are removed locally first. With a provider and signing available,
the peer gets at most one best-effort notice on the last unlink.
A delayed notice can unlink a contact added again in the meantime.
Existing shares remain in place. A bad or ambiguous selector answers 400.

https://github.com/cs3org/reva/pull/6139
