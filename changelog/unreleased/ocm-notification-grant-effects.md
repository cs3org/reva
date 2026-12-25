Enhancement: apply signed OCM share changes

When another server takes a share back or changes its rights, Reva now
applies the notification to the received share. It has to be signed, also if
`http_sig_mode` is permissive. The JSON share store does not support this and
answers 501, and so does a right that Reva cannot keep.

If the new rights are those of a Viewer or an Editor, the share gets that role.
A mounted OCM share now always shows its current rights, not the ones from when
the connection was opened. Expired shares are left alone.

A share that is taken back is removed even while its files are still being
copied. The copy still runs to its end and its files stay.

https://github.com/cs3org/reva/pull/6058
