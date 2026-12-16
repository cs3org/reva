#!/usr/bin/env bash
#
# Verify the per-version last editor over WebDAV.
#
# Writes a file as USER_A, overwrites it as USER_B, then checks that the
# archived revision is attributed to USER_A (the writer of its content), not to
# USER_B (the overwriter).
#
# Usage:
#   REVA_BASE=https://cloud.home.lan \
#   USER_A=einstein PASS_A=admin USER_B=marie PASS_B=admin \
#   ./tests/versions-last-editor.sh
#
# Options (env):
#   REVA_BASE  base URL of the reva instance        (default: https://cloud.home.lan)
#   USER_A     writer of the archived content       (default: einstein)
#   PASS_A     password of USER_A                   (default: admin)
#   USER_B     overwriter                           (default: marie)
#   PASS_B     password of USER_B                   (default: admin)
#   FILE       path relative to the WebDAV root     (default: /versions-last-editor-<epoch>.txt)
#   CLEANUP    1 to delete the file at the end      (default: 0)
set -euo pipefail

BASE="${REVA_BASE:-https://cloud.home.lan}"
USER_A="${USER_A:-einstein}"
PASS_A="${PASS_A:-admin}"
USER_B="${USER_B:-marie}"
PASS_B="${PASS_B:-admin}"
FILE="${FILE:-/versions-last-editor-$(date +%s).txt}"
CLEANUP="${CLEANUP:-0}"

WEBDAV="${BASE}/remote.php/webdav${FILE}"
META="${BASE}/remote.php/dav/meta"

propfind() {
	local user="$1" pass="$2" url="$3" body="$4"
	curl -fsS -u "${user}:${pass}" -X PROPFIND -H 'Depth: 1' --data-binary "$body" "$url"
}

echo "base:  ${BASE}"
echo "file:  ${FILE}"

echo "1/4 writing as ${USER_A}"
printf 'one' | curl -fsS -u "${USER_A}:${PASS_A}" -T - "$WEBDAV"

echo "2/4 overwriting as ${USER_B}"
printf 'two' | curl -fsS -u "${USER_B}:${PASS_B}" -T - "$WEBDAV"

echo "3/4 reading the file id"
fileid=$(propfind "${USER_A}" "${PASS_A}" "$WEBDAV" \
	'<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns"><d:prop><oc:fileid/></d:prop></d:propfind>' \
	| sed -n 's:.*<oc:fileid>\([^<]*\)</oc:fileid>.*:\1:p' | head -1)
if [ -z "$fileid" ]; then
	echo "FAIL: no oc:fileid in the PROPFIND response" >&2
	exit 1
fi
echo "      fileid=${fileid}"

echo "4/4 checking the revision author"
response=$(propfind "${USER_A}" "${PASS_A}" "${META}/${fileid}/v" \
	'<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns"><d:prop><d:getcontentlength/><oc:last-modified-by/></d:prop></d:propfind>')

if printf '%s' "$response" | grep -q "<oc:last-modified-by>${USER_A}</oc:last-modified-by>"; then
	echo "PASS: the revision is attributed to ${USER_A}"
	result=0
elif printf '%s' "$response" | grep -q "<oc:last-modified-by>${USER_B}</oc:last-modified-by>"; then
	echo "FAIL: the revision is attributed to ${USER_B}, the overwriter" >&2
	result=1
else
	echo "FAIL: no oc:last-modified-by for ${USER_A} in the versions response" >&2
	printf '%s\n' "$response" >&2
	result=1
fi

if [ "$CLEANUP" = "1" ]; then
	echo "cleanup: deleting ${FILE}"
	curl -fsS -u "${USER_A}:${PASS_A}" -X DELETE "$WEBDAV" || true
fi

exit "$result"
