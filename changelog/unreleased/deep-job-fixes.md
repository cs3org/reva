Bugfix: fixes for deep shares reconciliation job

- include stderr of eos-ns-inspect in the error when the dump fails
- log "run aborted" with the error when a run fails, instead of "run finished"
- only count a space as done once it was compared, so a failed space no longer shows 1/1
- report progress within a space (shares, dump, compare, apply), with the counts in the details
- files only need the ACLs of a share on the file itself; the ACLs of the parent folder are allowed but not required
- version folders in projects don't need the role ACLs, and must not hold the mandatory ACLs of path rules (e.g. wwweos)
- rename ExpectedACLPath to VersionOf

https://github.com/cs3org/reva/pull/6073