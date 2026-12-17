#!/bin/bash
# Per-version last editor check for reva localfs with versions_layout = "id".
#
#   BASE      WebDAV collection URL, e.g. https://cloud.home.lan/remote.php/dav/spaces/<id>
#   USER_A    writer of the archived content (default: einstein)
#   PASS_A    password of USER_A
#   USER_B    overwriter (default: marie)
#   PASS_B    password of USER_B
#   CURL      curl binary (default: curl)
set -u

BASE=${BASE:?set BASE to the WebDAV collection URL}
USER_A=${USER_A:-einstein}
PASS_A=${PASS_A:?set PASS_A to the password of USER_A}
USER_B=${USER_B:-marie}
PASS_B=${PASS_B:?set PASS_B to the password of USER_B}
CURL=${CURL:-curl}

ORIGIN=$(printf '%s' "$BASE" | sed -E 's#^(https?://[^/]+).*#\1#')
META="$ORIGIN/remote.php/dav/meta"

STAMP=$(date +%s)-$$
NAME="versions-last-editor-$STAMP.txt"
URL="${BASE%/}/$NAME"

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

pass=0
fail=0

check() { # check <want> <got> <what>
if [ "$1" = "$2" ]; then
printf 'PASS  %-46s %s\n' "$3" "$2"
pass=$((pass + 1))
else
printf 'FAIL  %-46s want %s, got %s\n' "$3" "$1" "$2"
fail=$((fail + 1))
fi
}

check_in() { # check_in "201 204" <got> <what>
case " $1 " in
*" $2 "*)
printf 'PASS  %-46s %s\n' "$3" "$2"
pass=$((pass + 1))
;;
*)
printf 'FAIL  %-46s want one of %s, got %s\n' "$3" "$1" "$2"
fail=$((fail + 1))
;;
esac
}

check_nonempty() { # check_nonempty <got> <what>
if [ -n "$1" ]; then
printf 'PASS  %-46s %s\n' "$2" "$1"
pass=$((pass + 1))
else
printf 'FAIL  %-46s empty\n' "$2"
fail=$((fail + 1))
fi
}

put() { # put <user> <pass> <url> <content>
$CURL -sk -u "$1:$2" -X PUT --data-binary "$4" -o /dev/null -w '%{http_code}' "$3"
}

propfind() { # propfind <user> <pass> <url> <depth> <body> <out>
$CURL -sk -u "$1:$2" -X PROPFIND -H "Depth: $4" \
-H 'Content-Type: application/xml' --data-binary @"$5" \
-o "$6" -w '%{http_code}' "$3"
}

fileid() { # fileid <user> <pass> <url> <out>
local code
code=$(propfind "$1" "$2" "$3" 0 "$TMP/fileid.xml" "$4")
if [ "$code" != 207 ]; then
echo ""
return
fi
sed -n 's|.*<oc:fileid>\([^<]*\)</oc:fileid>.*|\1|p' "$4" | head -1
}

cat >"$TMP/fileid.xml" <<'XML'
<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">
  <d:prop><oc:fileid/></d:prop>
</d:propfind>
XML

cat >"$TMP/author.xml" <<'XML'
<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">
  <d:prop><oc:last-modified-by/></d:prop>
</d:propfind>
XML

echo "URL: $URL"
echo

check_in "201 204" "$(put "$USER_A" "$PASS_A" "$URL" 'one')" "PUT one as $USER_A"
check_in "201 204" "$(put "$USER_B" "$PASS_B" "$URL" 'two')" "PUT two as $USER_B (creates a version)"

FILEID=$(fileid "$USER_A" "$PASS_A" "$URL" "$TMP/file.xml")
check_nonempty "$FILEID" "file id"
METAURL="$META/$FILEID/v"

code=$(propfind "$USER_A" "$PASS_A" "$METAURL" 1 "$TMP/author.xml" "$TMP/versions.xml")
check 207 "$code" "PROPFIND the versions"

AUTHOR=$(sed -n 's|.*<oc:last-modified-by>\([^<]*\)</oc:last-modified-by>.*|\1|p' "$TMP/versions.xml" | head -1)
check_nonempty "$AUTHOR" "oc:last-modified-by present"
check "$USER_A" "$AUTHOR" "revision author (writer, not overwriter)"

check 204 "$($CURL -sk -u "$USER_A:$PASS_A" -X DELETE -o /dev/null -w '%{http_code}' "$URL")" "DELETE the test file"

echo
echo "passed: $pass  failed: $fail"
[ "$fail" -eq 0 ]
