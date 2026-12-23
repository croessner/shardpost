# ShardPost quickstart

This directory starts ShardPost together with a tiny Ceph cluster on your own machine. You need
Docker with the Compose plugin and about 2 GB of free memory.

```bash
docker compose up -d --wait
```

Deliver a message to the demo user Alice, the way a local delivery agent would:

```bash
printf 'From: Bob <bob@example.net>\nTo: alice@example.org\nSubject: Hello from Ceph\n\nThis mail lives in RADOS.\n' \
  | docker compose exec -T shardpost shardpostctl deliver -d alice@example.org -f bob@example.net
```

Read it back over IMAP:

```bash
curl -u alice:alice-secret 'imap://127.0.0.1:1143/INBOX;MAILINDEX=1'
```

Look at the object that holds it in Ceph:

```bash
docker compose exec ceph rados -c /tmp/quickstart-ceph/ceph.conf -p shardpost-data ls --all
```

`./smoke-test.sh` runs a delivery, a login that must succeed and one that must fail.
`docker compose down` stops the demo and deletes the mail with it.

## What is in here

| File | Purpose |
|---|---|
| `docker-compose.yml` | ShardPost and Ceph. IMAP listens on `127.0.0.1:1143` and JMAP on `127.0.0.1:8081` only. |
| `shardpost.yaml` | The ShardPost configuration: listeners, one static user, the two pools. |
| `start-ceph.sh` | One Ceph monitor and one OSD that keeps its objects in memory, without authentication. |
| `smoke-test.sh` | The check described above. |

Every password in these files is public, nothing is encrypted and nothing is kept. Use this setup
to try ShardPost, not as a template for a server that holds real mail.

The release image is built for `linux/amd64`. On a machine with an ARM processor, Docker needs its
x86 emulation; "exec format error" means it is missing. With an ARM image of your own, set
`SHARDPOST_IMAGE` to its name and `SHARDPOST_PLATFORM=linux/arm64`.

## Next steps

- Get started with your own Ceph cluster: https://shardpost.de/get-started/
- How the pieces fit together: https://shardpost.de/how-it-works/
- Configuration reference: https://shardpost.de/docs/configuration/
