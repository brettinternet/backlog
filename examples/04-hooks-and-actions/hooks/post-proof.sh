#!/bin/sh
# Upsert a marked proof comment on pull request $1 for $BL_ITEM_ID.
set -eu
pr="$1"
id="$BL_ITEM_ID"
marker="<!-- bl-proof:$id -->"
body=$(printf '%s\n%s\n' "$marker" "$(bl proof "$id")")
comment_id=$(gh api --paginate "repos/{owner}/{repo}/issues/$pr/comments" \
  | python3 -c '
import json, sys
marker = sys.argv[1]
dec = json.JSONDecoder()
text = sys.stdin.read()
i = 0
found = ""
while i < len(text):
    while i < len(text) and text[i].isspace():
        i += 1
    if i >= len(text):
        break
    page, i = dec.raw_decode(text, i)
    for c in page:
        if marker in (c.get("body") or ""):
            found = str(c["id"])
print(found)
' "$marker")
if [ -n "$comment_id" ]; then
  printf '%s' "$body" | gh api --method PATCH "repos/{owner}/{repo}/issues/comments/$comment_id" -F body=@- >/dev/null
else
  printf '%s' "$body" | gh api --method POST "repos/{owner}/{repo}/issues/$pr/comments" -F body=@- >/dev/null
fi
