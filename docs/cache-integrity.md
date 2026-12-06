# Persistent cache integrity

The daemon requires private SHA256 cache records by default:

```yaml
cache:
  integrity: sha256
```

A record binds the complete cached body, its byte size, request key, HTTP status,
response headers and the full-precision private generation timestamp. Cache
retrieval verifies the record and body before serving a hit. This catches
same-length body changes, header or status damage, truncation, appended bytes,
and mixed body/header generations left by interrupted publication. Only the
observed damaged key generation is discarded, then the normal handler refetches
it; a concurrently published newer replacement is preserved. Neighboring
objects are unaffected. HTTP Freshen keeps the original body checksum and
updates the private header generation. These checks work through the disk and
S3 cache backends and continue after restart.

Private digests live in a `HTTPCACHE/2` storage preamble, not response headers.
They never appear as client-visible HTTP fields. An upstream `Digest` header
cannot substitute for this record. This detects accidental storage corruption;
it does not establish package authenticity against an attacker who can rewrite
the cache and recompute digests. APT signature/package validation and by-hash
upstream validation remain separate checks.

Existing entries without private digest metadata are treated as misses and
refetched lazily. No bulk purge is required. This creates an expected temporary
increase in upstream traffic after upgrading a previously populated cache.
Verification reads the complete cached body before a hit, including HEAD hits,
and therefore increases local/S3 read I/O and first-byte latency. On S3 it can
require a full object transfer before responding. Operators accepting the
legacy performance tradeoff can explicitly opt out of required digests:

```yaml
cache:
  integrity: none
```

In that mode new cache writes use the legacy record format; existing verified
records remain verified when read. Unknown modes are rejected at startup.
The historical Content-Length/session isolation checks remain active. The
private cache namespace and real upstream request credentials are unaffected.

Enabling `shared_cache` requires SHA256 integrity and overrides the `none`
opt-out. Shared identities therefore cannot reuse unverified legacy records.

## Vary migration and resource cost

The released httpcache-kit v4.1.0 dependency uses a versioned Vary namespace.
Persisted variants from an older namespace safely become misses and are lazily
refetched; ordinary non-Vary base keys are unchanged by that library migration.
This is additional to the daemon's required-digest and private-isolation checks
above. No manual purge is required, but plan for temporary extra upstream
traffic. See the [v0.18.0 upgrade notes](releases/v0.18.0.md).

Native disk retrieval retains an open header descriptor until the corresponding
cache resource closes, allowing generation checks to distinguish a peer's
replacement even when timestamps and body digests match. Include this additional
descriptor per live retrieved resource when sizing process file-descriptor
limits. Integrity hashing uses streaming reads rather than a package-sized
in-memory buffer; it still adds complete-body I/O before a hit.


## Optional disk read optimizations

Both options default to false. They use the existing native disk cache format.

```yaml
cache:
  integrity: sha256
  verified_snapshots: true
  vary_metadata_lookup: true
```

With `verified_snapshots`, a full GET can send the bytes verified for that
request. The limit is 8 MiB per object and 32 MiB in total for active and
reusable buffers. An object that exceeds either limit follows the existing
verify-and-rewind path. Later hits verify the file again. HEAD and Range still
verify the complete selected representation.

With `vary_metadata_lookup`, the proxy checks the base entry's private
metadata and body size before selecting a variant. It verifies the entire
selected body before sending a response. A same-length change confined to the
unused base body can leave a sound variant eligible for reuse. Missing or
truncated base bodies still cause a miss. This option requires SHA-256 mode.
S3 uses its existing read path with either setting.


## Optional direct publication of cold downloads

`cache.direct_stage` defaults to `false`. On Linux and macOS, a single native
disk cache with SHA256 integrity can publish an eligible full GET 200 from its
temporary file. Fixed-length downloads still stream to the client. An ordinary
unknown-length response must reach EOF and close successfully before delivery.
A shared by-hash response must also match its URL's SHA256 digest. Both use
a separate reader on the verified file for delivery. The cache checks the
bytes delivered for the final response before committing the file.

The cache writes the entry header separately and uses its existing on-disk
format. S3, coordinated disk caches, multi-key Vary responses and separate
staging volumes retain the existing copy path. The public by-hash mapping
works with this option on a single instance. See [temporary storage
limits](resource-limits.md) for quota behavior.

`cache.defer_unknown_sha256` defaults to `false` and requires `cache.direct_stage`.
For an ordinary unknown-length response, the proxy records a BLAKE3-256
fingerprint while spooling the mirror body. Delivery still waits for a clean
EOF and successful close. During delivery the cache checks the sealed file
against the source fingerprint and compares its SHA-256 with the final
response bytes. A mismatch prevents publication. Bytes already sent to the
client cannot be recalled. The stored checksum remains SHA-256. Shared
by-hash requests always verify the URL's SHA-256 before sending any object
bytes, including when the mirror uses chunked framing.

`cache.defer_fixed_stage_close` defaults to `false` and requires
`cache.direct_stage`. For an ordinary HTTP/1.1 GET with a positive length
declared by the mirror, the proxy finishes writing and hashing the body
before handing the staged file to a background worker. A client can reach
EOF while the writable file is still closing. The `X-Cache-Staging: PENDING`
trailer identifies this handoff. Debian APT HTTP/1.x clients continue to
receive the body without the diagnostic trailer.

The worker publishes only after close succeeds and the pinned file still
matches the eligible generation. A late error leaves the current download
complete and prevents a new cache hit. The original disk reservation stays
charged during the handoff, close and publication or cleanup. Up to 32
tasks can be outstanding per handler. When all slots are occupied, the
next response seals its file synchronously. Unknown-length downloads and
shared by-hash verification use their existing paths.
