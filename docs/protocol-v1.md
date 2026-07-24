# MIT HTTP Protocol v1

MIT v1 is an HTTP protocol for synchronizing immutable content-defined chunks,
snapshot manifests, and mutable branch references.

The server in the initial implementation hosts one MIT repository. A reverse
proxy may map different hostnames or URL prefixes to different server
processes.

## Conventions

- API prefix: `/mit/v1`
- JSON uses UTF-8 and `application/json`.
- Object IDs and snapshot IDs are lowercase hexadecimal hashes (64 hex
  chars). New repositories use BLAKE3; legacy repositories keep SHA-256.
  The server advertises its algorithm as `hash` in `/mit/v1/info`; clients
  must not mix algorithms across a remote.
- Object and snapshot uploads are idempotent.
- Errors are JSON:

```json
{
  "status": 409,
  "message": "non-fast-forward update rejected"
}
```

- Optional authentication (HTTP Basic with the token as the password — any
  username — is also accepted, so stock git clients can authenticate):

```http
Authorization: Bearer <token>
```

## Discovery

```http
GET /mit/v1/info
```

Response:

```json
{
  "version": 1,
  "default_branch": "main",
  "head": "012345...",
  "hash": "blake3"
}
```

`hash` is the repository's content-addressing algorithm (`blake3` or
`sha256`). Push and pull clients must reject a remote whose algorithm differs
from the local repository; clones adopt the server's algorithm.

Clients must reject unsupported protocol versions.

## Objects

### Find missing objects

```http
POST /mit/v1/objects/batch
Content-Type: application/json

{
  "objects": ["<sha256>", "<sha256>"]
}
```

Response:

```json
{
  "missing": ["<sha256>"]
}
```

Clients should use batches of at most 50,000 IDs. Servers accept at most
100,000 IDs per request.

### Upload an object

```http
PUT /mit/v1/objects/{sha256}
Content-Type: application/vnd.mit.object

<raw MITO record>
```

Responses:

- `201 Created`: newly stored
- `204 No Content`: already present
- `422 Unprocessable Entity`: header, length, decompression, or hash failed

The server must decode and hash the object before accepting it.

### Download an object

```http
GET /mit/v1/objects/{sha256}
```

Response:

```http
200 OK
Content-Type: application/vnd.mit.object
ETag: "<sha256>"

<raw MITO record>
```

### MITO object record

All integers are big-endian:

```text
offset  size  field
0       4     ASCII "MITO"
4       1     codec: 0=raw, 1=zstd
5       8     uncompressed length
13      N     stored payload
```

The URL ID is the content hash (BLAKE3 or SHA-256) of the uncompressed payload.

## Snapshots

```http
PUT /mit/v1/snapshots/{id}
GET /mit/v1/snapshots/{id}
Content-Type: application/vnd.mit.snapshot+json
```

A snapshot is the repository's canonical JSON manifest. Its `id` field and URL
ID must equal the content hash of the canonical manifest with the `id` field
cleared.

Two manifest versions exist:

- **Version 1 (legacy, read-compatible)**: the manifest inlines the complete
  `files` list and the checksum covers it.
- **Version 2**: the manifest carries a `tree` field with the root tree hash
  and no inline `files`; the checksum is computed without `files`. File data
  lives in content-addressed tree/blob objects (below).

Snapshots are immutable. Uploading an existing valid ID succeeds without
creating a second copy.

## Trees and blobs

Version 2 manifests reference a Merkle DAG of metadata objects:

```http
PUT /mit/v1/trees/{id}
GET /mit/v1/trees/{id}
Content-Type: application/vnd.mit.tree+json

PUT /mit/v1/blobs/{id}
GET /mit/v1/blobs/{id}
Content-Type: application/vnd.mit.blob+json
```

A **blob** records one file's mode, size, whole-file content hash, and ordered CDC
chunk list. A **tree** records the named entries of one directory
(`{"name", "type": "blob"|"tree", "id"}`), sorted by name. The URL ID is
the content hash of the canonical JSON encoding. The server validates checksums, entry
names (no `/`, `\`, `.`, `..`), entry ordering, chunk references, and sizes;
the full closure (all subtrees, blobs, and chunks present) is verified when a
branch reference is updated.

Unchanged directories reuse the same tree hash across commits, so pushes and
pulls only transfer the tree/blob objects along the changed paths.

## Branch references

### Read

```http
GET /mit/v1/refs/heads/{branch}
```

```json
{"id": "<snapshot-id>"}
```

An absent branch returns `404`.

### Compare-and-swap update

```http
PUT /mit/v1/refs/heads/{branch}
Content-Type: application/json

{
  "old": "<expected-current-id-or-empty>",
  "new": "<new-id>",
  "force": false
}
```

Before accepting a non-forced update, the server verifies:

1. the current ID equals `old`;
2. `old` is an ancestor of `new`;
3. the complete new snapshot chain exists and is acyclic;
4. manifest paths, sizes, and chunk references are valid;
5. every referenced object exists.

Reference conflicts and non-fast-forward updates return `409`.

## Push

1. Read the remote branch.
2. Verify the remote commit is an ancestor of the local commit.
3. Walk local snapshots from the new commit back to the remote commit.
4. Collect referenced object IDs plus the tree/blob objects of version 2
   manifests.
5. Batch-query object IDs and upload only the `missing` set.
6. Upload tree/blob objects, then snapshots from oldest to newest.
7. CAS-update the branch using the ID read in step 1.

If the transfer stops before step 7, the remote branch is unchanged. Uploaded
immutable objects and snapshots make the next attempt resumable.

## Pull and clone

1. Read the remote branch.
2. Download missing snapshot manifests.
3. Download the missing tree/blob closure of each version 2 manifest.
4. Re-scan every fetched manifest, including manifests left by interrupted
   transfers.
5. Download only locally missing objects.
6. Verify fast-forward and untracked-file safety.
7. Transactionally update the working tree, index, and current branch.
8. Update `refs/remotes/{remote}/{branch}`.

Clone initializes an empty repository, registers `origin`, discovers the
default branch, and runs the same pull flow.

## Git LFS compatibility

The same server exposes Git LFS basic transfer:

```text
POST    /info/lfs/objects/batch
PUT/GET /info/lfs/objects/{oid}
POST    /info/lfs/objects/{oid}/verify

POST    /<repo>/info/lfs/objects/batch
PUT/GET /<repo>/info/lfs/objects/{oid}
POST    /<repo>/info/lfs/objects/{oid}/verify
```

The repository-prefixed form is the default endpoint derived by Git LFS from a
smart HTTP remote such as `https://host/repo`; action URLs preserve that
prefix.

The LFS `oid` is SHA-256 of the complete file. Uploads are streamed to a
temporary file while hashing, then content-defined-chunked into MIT objects.
The LFS record stores the ordered chunk list and participates in MIT GC
reachability.

When a native MIT snapshot contains expanded entities plus versioned
`.gitattributes` rules using `filter=lfs`, MIT synthesizes standard pointer
blobs for the Git tree. It creates LFS records that reference the entity's
existing CDC chunks, so this conversion does not duplicate file content.
Common root and nested attribute patterns, including `**`, and later
`filter` overrides are applied in repository order.

On receive-pack, a valid LFS pointer is resolved back to its uploaded LFS
record. The resulting MIT snapshot references the entity chunks rather than
the pointer bytes, so native MIT checkout and Git LFS checkout both restore
the complete file. A push referencing a missing LFS oid is rejected.

Git LFS basic transfer sends a complete file over the network. It benefits from
MIT block deduplication on the server, but network-level block incrementality is
available only through the native MIT protocol.

## Git smart HTTP (git wire) compatibility

The same server also speaks the Git smart HTTP protocol v0, so a stock git
client can clone, fetch, pull, and push directly:

```text
GET  <any-prefix>/info/refs?service=git-upload-pack
POST <any-prefix>/git-upload-pack
GET  <any-prefix>/info/refs?service=git-receive-pack
POST <any-prefix>/git-receive-pack
```

Routes are matched by path suffix, so the repository can be cloned from any URL
path (`http://host:port/repo`, or the server root). Only the smart protocol is
implemented; dumb `info/refs` requests without a `service` parameter are
rejected.

### Wire features

- pkt-line framing; `side-band` and `side-band-64k` multiplexing for pack data,
  progress, and errors.
- upload-pack: want/have negotiation with the baseline `NAK` response (no
  multi-ack), pack closure excludes trees/blobs reachable from the client's
  haves. Generated packs are self-contained and delta-free; blob content
  streams from the chunk store instead of being materialized in memory.
- receive-pack: `report-status` (the report is pkt-line framed and then
  wrapped in band-1 packets, matching `builtin/receive-pack.c`), `delete-refs`,
  `no-thin` (clients always send self-contained packs), flush-only probe
  requests, and per-ref stale-info checks. Non-fast-forward updates are
  rejected unless the client forces them, matching git server defaults.
- Received packfiles are fully verified (trailer SHA-1, inflated sizes) and
  parsed with OFS_DELTA/REF_DELTA resolution; objects larger than 8 MiB spool
  to disk rather than memory.

### Object id bridging

Three identifier spaces meet here and are kept separate:

- git object ids (SHA-1 over `<type> <size>\0<content>`) live only in the wire
  layer and the `.mit/git/` mapping store;
- MIT chunk ids (repository hash — BLAKE3 for new repositories, SHA-256 for
  legacy ones — over raw chunk content) keep doing global dedup; pushed file
  content is chunked with the same CDC parameters and shares storage with
  natively added content;
- MIT snapshot/tree/blob ids (repository hash over canonical JSON) address the
  history that git commits become. LFS oids remain whole-file SHA-256 per the
  LFS spec.

MIT → git is a deterministic synthesis: a snapshot becomes a git commit with
the fixed identity `mit <mit@localhost>` and the snapshot timestamp, so clones
are stable without coordination. The synthesized identity is part of the
addressing scheme; changing it forks the git-side ids of all synthesized
history. git → MIT cannot recompute original commit metadata, so pushed
commits and trees are stored byte-identically under `.mit/git/raw/` and every
id mapping (`snapmap`, `commitmap`, `treemap`, `blobmap`) is persisted; all
keys are content-addressed and immutable.

Changing a native snapshot from entity blobs to synthesized LFS pointers
changes its preferred Git tree and commit ids. Previously synthesized ids stay
readable as legacy objects so existing pushed commits and branches that name
those ids as parents remain connected.

Pushed git commits become ordinary v2 snapshots: the committer timestamp
becomes `created_at`, the message becomes the snapshot message, and additional
parents become `merge_parents`. They work with `mit checkout`, `log`, `merge`,
and `fsck`. Pushed branch and lightweight-tag updates move the corresponding
MIT refs.

### Git wire limitations

- Annotated tags (tag objects) are rejected: push lightweight tags instead.
- Symlinks and git submodules are rejected at push time.
- Shallow (`--depth`) and partial (`--filter`) clones are not offered; clients
  fall back to full clones.
- A snapshot that contains both a file `d` and a directory `d` in the same
  directory cannot be represented as a git tree; cloning it fails with a clear
  error (the native protocol is unaffected).
- Objects under `.mit/git/` are not part of `gc` reachability (the chunks they
  reference are, via snapshots).

## Limits in v1

- One repository per server process.
- Merge commits are transferred as DAGs; octopus merge creation is not yet
  implemented.
- Basic Bearer authentication; user/role authorization belongs in a reverse
  proxy for now.
- No server-side object encryption.
- No object range requests.
