#!/bin/sh
# Checks a running quickstart: one delivery, one login that must succeed and one that must fail.
set -eu
cd "$(dirname "$0")"

subject="Quickstart $$"

printf 'From: Bob <bob@example.net>\nTo: alice@example.org\nSubject: %s\n\nThis mail lives in RADOS.\n' "$subject" |
	docker compose exec -T shardpost shardpostctl deliver -d alice@example.org -f bob@example.net

uid=$(curl -sS -u alice:alice-secret 'imap://127.0.0.1:1143/INBOX' -X "UID SEARCH SUBJECT \"$subject\"" | tr -dc '0-9 ' | awk '{print $NF}')
[ -n "$uid" ] || { echo "the message did not arrive" >&2; exit 1; }
curl -sS -u alice:alice-secret "imap://127.0.0.1:1143/INBOX;UID=$uid" | grep -q "^Subject: $subject" ||
	{ echo "the message cannot be read over IMAP" >&2; exit 1; }

if curl -s -o /dev/null -u alice:wrong 'imap://127.0.0.1:1143/'; then
	echo "a wrong password was accepted" >&2
	exit 1
fi

curl -fsSL -o /dev/null -u alice:alice-secret http://127.0.0.1:8081/.well-known/jmap
echo "quickstart ok"
